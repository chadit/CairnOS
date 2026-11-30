package releaseage_test

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"testing/synctest"
	"time"

	"golang.org/x/mod/module"

	"github.com/chadit/CairnOS/internal/nettest"
	"github.com/chadit/CairnOS/internal/releaseage"
)

// The hosts the fixture answers as. Each source gets its own, so a request
// sent to the wrong source finds nothing there.
const (
	proxyHost    = "proxy.test"
	indexHost    = "index.test"
	registryHost = "registry.test"
)

// The modules and the go line most cases read.
const (
	tagged   = "example.com/tagged"
	untagged = "example.com/untagged"
	raised   = "example.com/raised"
	mainPath = "example.com/main"
	goLine   = "1.27.2"
)

// The versions several cases share, named by value because each case gives
// them its own role.
const (
	tagV100    = "v1.0.0"
	tagV110    = "v1.1.0"
	tagV120    = "v1.2.0"
	tagRC1     = "v1.1.0-rc.1"
	tagRC2     = "v1.1.0-rc.2"
	release100 = "1.0.0"
	release110 = "1.1.0"
	release120 = "1.2.0"
	release200 = "2.0.0"
	release210 = "2.1.0"
)

// The packages the npm cases pin, one plain and one scoped, because a scoped
// name is the one the registry URL has to escape.
const (
	leftPackage  = "left"
	rightPackage = "@scope/right"
)

// versionKey is the field a registry version entry names itself under.
const versionKey = "version"

// notJSON is a body no JSON decoder reads past its second byte.
const notJSON = "{]"

// toolchainModule is the module a Go release is published as, and the
// constants after it the linux-amd64 builds the toolchain cases list.
const (
	toolchainModule = "golang.org/toolchain"
	toolchainList   = "/" + toolchainModule + "/@v/list"
	go1273          = "v0.0.1-go1.27.3.linux-amd64"
	go1274          = "v0.0.1-go1.27.4.linux-amd64"
	go128rc1        = "v0.0.1-go1.28rc1.linux-amd64"
)

// indexPageSize is the most entries index.golang.org returns in one page,
// whatever limit a request asks for. The fixture caps its pages there too, so
// a package that took a page as full only past this size would read a full
// page as the feed's end and fail the paging case.
const indexPageSize = 2000

// responseCap is the most bytes the package reads of one response, spelled
// out here so the size case fails if the cap is raised.
const responseCap = 128 << 20

// cutoff is the latest release time every case allows.
func cutoff() time.Time {
	return time.Date(2026, time.November, 20, 0, 0, 0, 0, time.UTC)
}

// oldTime is ten days before the cutoff, and youngTime a day after it.
func oldTime() time.Time   { return cutoff().Add(-10 * 24 * time.Hour) }
func youngTime() time.Time { return cutoff().Add(24 * time.Hour) }

// TestCutoffIsThreeDaysBeforeNow pins the rule's window, and the truncation
// that makes the time update-deps.sh prints the time every step compares.
func TestCutoffIsThreeDaysBeforeNow(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, time.November, 23, 12, 30, 45, 999, time.FixedZone("EST", -5*60*60))

	want := time.Date(2026, time.November, 20, 17, 30, 45, 0, time.UTC)
	if got := releaseage.Cutoff(now); !got.Equal(want) || got.Location() != time.UTC {
		t.Fatalf("Cutoff(%s) = %s, want %s in UTC", now, got, want)
	}
}

// TestUpdateRendersTheReportLine pins the line format the scheduled check
// reads: tab-separated fields, the date in UTC to the second.
func TestUpdateRendersTheReportLine(t *testing.T) {
	t.Parallel()

	update := releaseage.Update{
		Name: tagged, Current: tagV100, Next: tagV110,
		Released: time.Date(2026, time.November, 10, 8, 4, 5, 123, time.FixedZone("CET", 60*60)),
	}

	if got, want := update.String(), tagged+"\tv1.0.0\tv1.1.0\t2026-11-10T07:04:05Z"; got != want {
		t.Fatalf("line = %q, want %q", got, want)
	}
}

// TestPlanSkipsAVersionCommittedAfterTheCutoff is the rule at its plainest: the
// newest tag is a day too young, so the one before it is taken, and the skip
// is reported under the module and version it passed over.
func TestPlanSkipsAVersionCommittedAfterTheCutoff(t *testing.T) {
	t.Parallel()

	source := newSource()
	source.info(tagged, tagV120, youngTime())
	source.info(tagged, tagV110, oldTime())

	updates := plan(t, source, listed{
		Path: tagged, Version: tagV100,
		Versions: []string{tagV100, tagV110, tagV120}, Update: &upgrade{Version: tagV120},
	})

	want := []releaseage.Update{{Name: tagged, Current: tagV100, Next: tagV110, Released: oldTime()}}
	if !slices.Equal(updates, want) {
		t.Fatalf("plan = %v, want %v", updates, want)
	}

	if !source.reported(t, slog.LevelInfo, tagged, tagV120) {
		t.Fatalf("no log line names the skipped %s@%s:\n%s", tagged, tagV120, source.logs.String())
	}
}

// TestPlanSkipsAVersionTheProxyFirstSawAfterTheCutoff covers a backdated
// commit: the .info time is old, but the proxy first cached the version a day
// after the cutoff, so the index decides, the older tag is taken, and the skip
// is reported.
func TestPlanSkipsAVersionTheProxyFirstSawAfterTheCutoff(t *testing.T) {
	t.Parallel()

	source := newSource()
	source.info(tagged, tagV120, oldTime())
	source.info(tagged, tagV110, oldTime())
	source.firstSeen(tagged, tagV120, youngTime())

	updates := plan(t, source, listed{
		Path: tagged, Version: tagV100,
		Versions: []string{tagV100, tagV110, tagV120}, Update: &upgrade{Version: tagV120},
	})

	if len(updates) != 1 || updates[0].Next != tagV110 {
		t.Fatalf("plan = %v, want one move to v1.1.0", updates)
	}

	if !source.reported(t, slog.LevelInfo, tagged, tagV120) {
		t.Fatalf("no log line names the skipped %s@%s:\n%s", tagged, tagV120, source.logs.String())
	}
}

// TestPlanHoldsAVersionWithNoReleaseDate covers each way the proxy can give a
// version no date: no .info, an .info it answers 410 for, and an .info with no
// time in it. The version is never taken, nothing older is there to fall back
// to, so the module stays where it is, and the hold is reported as a warning.
func TestPlanHoldsAVersionWithNoReleaseDate(t *testing.T) {
	t.Parallel()

	for _, undated := range []struct {
		answer answer
		name   string
	}{
		{name: "no .info at all"},
		{name: "an .info the proxy answers 410 for", answer: answerBody(http.StatusGone, "")},
		{name: "an .info that carries no time", answer: answerBody(http.StatusOK, `{"Version":"v1.1.0"}`)},
	} {
		t.Run(undated.name, func(t *testing.T) {
			t.Parallel()

			source := newSource()
			cfg := source.config(t)

			if undated.answer != nil {
				intercept(cfg, to(proxyHost, infoPath(tagged, tagV110)), undated.answer)
			}

			updates, err := releaseage.Plan(t.Context(), cfg, strings.NewReader(stream(t, listed{
				Path: tagged, Version: tagV100,
				Versions: []string{tagV100, tagV110}, Update: &upgrade{Version: tagV110},
			})), goLine)
			if err != nil {
				t.Fatalf("plan: %v", err)
			}

			if len(updates) != 0 {
				t.Fatalf("plan = %v, want no move for an undated version", updates)
			}

			if !source.reported(t, slog.LevelWarn, tagged, tagV110) {
				t.Fatalf("no log line names the held %s@%s:\n%s", tagged, tagV110, source.logs.String())
			}
		})
	}
}

// TestPlanTakesTheNewestCommitOfAnUntaggedModule covers a module with no tags,
// where the upgrade go list offers is a pseudo-version it does not list.
func TestPlanTakesTheNewestCommitOfAnUntaggedModule(t *testing.T) {
	t.Parallel()

	const pseudo = "v0.0.0-20261101000000-abcdefabcdef"

	source := newSource()
	source.info(untagged, pseudo, oldTime())

	updates := plan(t, source, listed{
		Path: untagged, Version: "v0.0.0-20261001000000-012345678901", Update: &upgrade{Version: pseudo},
	})

	if len(updates) != 1 || updates[0].Next != pseudo {
		t.Fatalf("plan = %v, want one move to %s", updates, pseudo)
	}
}

// TestPlanLeavesOutPreReleasesWhenTheUpgradeIsARelease is the preference
// `go get -u` applies: the release is too young, and its release candidate is
// not taken in its place.
func TestPlanLeavesOutPreReleasesWhenTheUpgradeIsARelease(t *testing.T) {
	t.Parallel()

	source := newSource()
	source.info(tagged, tagV110, youngTime())
	source.info(tagged, tagRC1, oldTime())

	updates := plan(t, source, listed{
		Path: tagged, Version: tagV100,
		Versions: []string{tagV100, tagRC1, tagV110}, Update: &upgrade{Version: tagV110},
	})

	if len(updates) != 0 {
		t.Fatalf("plan = %v, want no move", updates)
	}
}

// TestPlanTakesAnOlderPreReleaseWhenTheUpgradeIsOne is the other half of that
// preference: when go list offers a release candidate, the candidates before
// it are in play, so the older one that is old enough is taken.
func TestPlanTakesAnOlderPreReleaseWhenTheUpgradeIsOne(t *testing.T) {
	t.Parallel()

	source := newSource()
	source.info(tagged, tagRC2, youngTime())
	source.info(tagged, tagRC1, oldTime())

	updates := plan(t, source, listed{
		Path: tagged, Version: tagV100,
		Versions: []string{tagV100, tagRC1, tagRC2}, Update: &upgrade{Version: tagRC2},
	})

	want := []releaseage.Update{{Name: tagged, Current: tagV100, Next: tagRC1, Released: oldTime()}}
	if !slices.Equal(updates, want) {
		t.Fatalf("plan = %v, want %v", updates, want)
	}
}

// TestPlanMovesTheGoLineToTheNewestReleaseBeforeTheCutoff covers the toolchain:
// the newest patch is too young, a release candidate and other platforms are
// not candidates, and the move is reported in go.mod's spelling.
func TestPlanMovesTheGoLineToTheNewestReleaseBeforeTheCutoff(t *testing.T) {
	t.Parallel()

	source := newSource()
	source.toolchains = []string{
		"v0.0.1-go1.27.2.linux-amd64", go1273, go1274, go128rc1, "v0.0.1-go1.27.4.darwin-arm64",
	}
	source.info(toolchainModule, go1274, oldTime())
	source.info(toolchainModule, go1273, oldTime())
	source.info(toolchainModule, go128rc1, oldTime())
	source.firstSeen(toolchainModule, go1274, youngTime())

	updates := plan(t, source)

	want := []releaseage.Update{{Name: "go", Current: goLine, Next: "1.27.3", Released: oldTime()}}
	if !slices.Equal(updates, want) {
		t.Fatalf("plan = %v, want %v", updates, want)
	}
}

// TestPlanReadsTheIndexPastItsFirstPage covers paging: the entry that makes a
// version young sits after a full page of other modules' entries.
func TestPlanReadsTheIndexPastItsFirstPage(t *testing.T) {
	t.Parallel()

	source := newSource()
	source.info(tagged, tagV110, oldTime())

	for entry := range indexPageSize + 1 {
		source.firstSeen("example.com/filler", "v1.0."+strconv.Itoa(entry), cutoff().Add(time.Duration(entry)*time.Millisecond))
	}

	source.firstSeen(tagged, tagV110, youngTime())

	updates := plan(t, source, listed{
		Path: tagged, Version: tagV100,
		Versions: []string{tagV100, tagV110}, Update: &upgrade{Version: tagV110},
	})

	if len(updates) != 0 {
		t.Fatalf("plan = %v, want no move: the second index page shows v1.1.0 young", updates)
	}
}

// TestPlanStopsOnAnIndexThatDoesNotAdvance covers a full page whose entries all
// carry the time it was asked for, which would otherwise be read forever.
func TestPlanStopsOnAnIndexThatDoesNotAdvance(t *testing.T) {
	t.Parallel()

	source := newSource()

	for entry := range indexPageSize {
		source.firstSeen("example.com/filler", "v1.0."+strconv.Itoa(entry), cutoff())
	}

	_, err := releaseage.Plan(t.Context(), source.config(t), strings.NewReader(""), goLine)
	if !errors.Is(err, releaseage.ErrIndexStuck) {
		t.Fatalf("plan over a stuck index: %v, want ErrIndexStuck", err)
	}
}

// TestPlanTreatsACommitAtTheCutoffAsYoung pins the boundary: the cutoff is the
// first instant that is too young, not the last one that is old enough.
func TestPlanTreatsACommitAtTheCutoffAsYoung(t *testing.T) {
	t.Parallel()

	source := newSource()
	source.info(tagged, tagV110, cutoff())

	updates := plan(t, source, listed{
		Path: tagged, Version: tagV100,
		Versions: []string{tagV100, tagV110}, Update: &upgrade{Version: tagV110},
	})

	if len(updates) != 0 {
		t.Fatalf("plan = %v, want no move for a version committed at the cutoff", updates)
	}
}

// TestPlanTreatsAFirstSeenAtTheCutoffAsYoung is the same boundary for the
// index: a version the proxy first cached at the cutoff is too young.
func TestPlanTreatsAFirstSeenAtTheCutoffAsYoung(t *testing.T) {
	t.Parallel()

	source := newSource()
	source.info(tagged, tagV110, oldTime())
	source.firstSeen(tagged, tagV110, cutoff())

	updates := plan(t, source, listed{
		Path: tagged, Version: tagV100,
		Versions: []string{tagV100, tagV110}, Update: &upgrade{Version: tagV110},
	})

	if len(updates) != 0 {
		t.Fatalf("plan = %v, want no move for a version first seen at the cutoff", updates)
	}
}

// TestPlanFailsOnAnEmptyIndex covers an index that answers 200 with nothing in
// it. Nothing missing from it can be called old, so the plan fails rather than
// falling back on the commit time the publisher sets.
func TestPlanFailsOnAnEmptyIndex(t *testing.T) {
	t.Parallel()

	source := newSource()
	source.behind.Store(neverCurrent)
	source.info(tagged, tagV110, oldTime())

	_, err := releaseage.Plan(t.Context(), source.config(t), strings.NewReader(stream(t, listed{
		Path: tagged, Version: tagV100,
		Versions: []string{tagV100, tagV110}, Update: &upgrade{Version: tagV110},
	})), goLine)
	if !errors.Is(err, releaseage.ErrIndexBehind) {
		t.Fatalf("plan over an empty index: %v, want ErrIndexBehind", err)
	}
}

// TestPlanFailsOnAnIndexThatEndsBeforeTheFetches covers a short page whose last
// entry is older than the candidates' fetches, as a truncated answer or a
// stalled feed would give.
func TestPlanFailsOnAnIndexThatEndsBeforeTheFetches(t *testing.T) {
	t.Parallel()

	source := newSource()
	source.behind.Store(neverCurrent)
	source.info(tagged, tagV110, oldTime())
	source.firstSeen("example.com/filler", tagV100, youngTime())

	_, err := releaseage.Plan(t.Context(), source.config(t), strings.NewReader(stream(t, listed{
		Path: tagged, Version: tagV100,
		Versions: []string{tagV100, tagV110}, Update: &upgrade{Version: tagV110},
	})), goLine)
	if !errors.Is(err, releaseage.ErrIndexBehind) {
		t.Fatalf("plan over an index that ends early: %v, want ErrIndexBehind", err)
	}
}

// TestPlanFailsWhenTheIndexEndsBeforeTheLastFetch covers a version fetched
// late in the round: the index has entries after the round began, but none as
// late as the proxy's answer to that last fetch, so the version could still be
// missing from it and the plan fails rather than call it old.
func TestPlanFailsWhenTheIndexEndsBeforeTheLastFetch(t *testing.T) {
	t.Parallel()

	source := newSource()
	source.info(tagged, tagV110, oldTime())
	source.info(raised, tagV110, oldTime())
	source.answerAt(raised, tagV110, time.Now().Add(time.Hour))

	_, err := releaseage.Plan(t.Context(), source.config(t), strings.NewReader(stream(t,
		listed{Path: tagged, Version: tagV100, Versions: []string{tagV100, tagV110}, Update: &upgrade{Version: tagV110}},
		listed{Path: raised, Version: tagV100, Versions: []string{tagV100, tagV110}, Update: &upgrade{Version: tagV110}},
	)), goLine)
	if !errors.Is(err, releaseage.ErrIndexBehind) {
		t.Fatalf("plan over an index that ends before the last fetch: %v, want ErrIndexBehind", err)
	}
}

// TestPlanWaitsForTheIndexToCatchUp covers the normal lag: the first read ends
// before the fetches, the next one reaches them, and the plan goes on.
func TestPlanWaitsForTheIndexToCatchUp(t *testing.T) {
	t.Parallel()

	source := newSource()
	source.behind.Store(1)
	source.info(tagged, tagV110, oldTime())

	cfg := source.config(t)
	cfg.IndexWait = indexWait

	updates, err := releaseage.Plan(t.Context(), cfg, strings.NewReader(stream(t, listed{
		Path: tagged, Version: tagV100,
		Versions: []string{tagV100, tagV110}, Update: &upgrade{Version: tagV110},
	})), goLine)
	if err != nil {
		t.Fatalf("plan: %v", err)
	}

	if len(updates) != 1 || updates[0].Next != tagV110 {
		t.Fatalf("plan = %v, want one move to %s once the index caught up", updates, tagV110)
	}
}

// TestPlanWaitsAfterAFirstReadSlowerThanTheWait covers a first index read that
// outlasts IndexWait, as a long backlog does. The wait bounds re-reads, so the
// plan still reads again and goes on. The bubble's clock lets the read take
// longer than the wait without the suite waiting for it.
func TestPlanWaitsAfterAFirstReadSlowerThanTheWait(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		source := newSource()
		source.behind.Store(1)

		cfg := source.config(t)
		cfg.IndexWait = indexWait
		// The fake stamps its live index entry with the bubble's clock, which
		// starts in 2000, so the cutoff and commit time follow that clock.
		cfg.Cutoff = time.Now().Add(-24 * time.Hour)
		source.info(tagged, tagV110, cfg.Cutoff.Add(-10*24*time.Hour))

		feed := cfg.Client.Transport
		intercept(cfg, toIndex, func(request *http.Request) (*http.Response, error) {
			time.Sleep(2 * indexWait)

			return feed.RoundTrip(request)
		})

		updates, err := releaseage.Plan(t.Context(), cfg, strings.NewReader(stream(t, listed{
			Path: tagged, Version: tagV100,
			Versions: []string{tagV100, tagV110}, Update: &upgrade{Version: tagV110},
		})), goLine)
		if err != nil {
			t.Fatalf("plan: %v", err)
		}

		if len(updates) != 1 || updates[0].Next != tagV110 {
			t.Fatalf("plan = %v, want one move to %s once the index caught up", updates, tagV110)
		}
	})
}

// TestPlanReadsNoFurtherThanTheResponseCap covers a hostile or broken proxy
// that keeps sending. The toolchain list names an old release only past the
// response cap, so the plan never reads that far and offers no move. The list
// is built as it is read, one shared line at a time, so the case stays cheap.
func TestPlanReadsNoFurtherThanTheResponseCap(t *testing.T) {
	t.Parallel()

	source := newSource()
	source.info(toolchainModule, go1273, oldTime())

	filler := []byte(strings.Repeat("x", 60_000) + "\n")
	parts := make([]io.Reader, 0, responseCap/len(filler)+2)

	for range responseCap/len(filler) + 1 {
		parts = append(parts, bytes.NewReader(filler))
	}

	parts = append(parts, strings.NewReader(go1273+"\n"))

	cfg := source.config(t)
	intercept(cfg, to(proxyHost, toolchainList), func(request *http.Request) (*http.Response, error) {
		return &http.Response{
			StatusCode: http.StatusOK, Header: http.Header{}, Body: io.NopCloser(io.MultiReader(parts...)), Request: request,
		}, nil
	})

	updates, err := releaseage.Plan(t.Context(), cfg, strings.NewReader(""), goLine)
	if err != nil {
		t.Fatalf("plan: %v", err)
	}

	if len(updates) != 0 {
		t.Fatalf("plan = %v, want no move: the only newer release sits past the response cap", updates)
	}
}

// TestPlanFailsRatherThanReportNoMove covers each failure Plan's code names: a
// listing or an .info that does not parse, a go line that is not a release, a
// module the proxy cannot be asked about, and a proxy that answers with an
// error or not at all. A plan with no move instead would hold every module
// back unseen.
func TestPlanFailsRatherThanReportNoMove(t *testing.T) {
	t.Parallel()

	records := stream(t, listed{
		Path: tagged, Version: tagV100, Versions: []string{tagV100, tagV110}, Update: &upgrade{Version: tagV110},
	})
	taggedInfo := to(proxyHost, infoPath(tagged, tagV110))

	for _, failing := range []struct {
		failsWith func(error) bool
		picked    func(*http.Request) bool
		answer    answer
		name      string
		listing   string
		goLine    string
	}{
		{name: "a go line with no patch number", goLine: "1.27", failsWith: is(releaseage.ErrNotRelease)},
		{name: "a release candidate go line", goLine: "1.28rc1", failsWith: is(releaseage.ErrNotRelease)},
		{name: "an empty go line", failsWith: is(releaseage.ErrNotRelease)},
		{name: "a listing that does not parse", listing: notJSON, goLine: goLine, failsWith: syntaxError},
		{
			name: "a toolchain list the proxy answers 404 for", goLine: goLine,
			picked: to(proxyHost, toolchainList), answer: answerBody(http.StatusNotFound, ""), failsWith: failed,
		},
		{
			name: "a toolchain list the proxy answers 503 for", goLine: goLine,
			picked: to(proxyHost, toolchainList), answer: answerBody(http.StatusServiceUnavailable, ""),
			failsWith: is(releaseage.ErrBadStatus),
		},
		{
			name: "an .info the proxy answers 503 for", listing: records, goLine: goLine,
			picked: taggedInfo, answer: answerBody(http.StatusServiceUnavailable, ""), failsWith: is(releaseage.ErrBadStatus),
		},
		{
			name: "an .info the proxy answers 500 for", listing: records, goLine: goLine,
			picked: taggedInfo, answer: answerBody(http.StatusInternalServerError, ""), failsWith: is(releaseage.ErrBadStatus),
		},
		{
			name: "an .info the proxy answers 403 for", listing: records, goLine: goLine,
			picked: taggedInfo, answer: answerBody(http.StatusForbidden, ""), failsWith: is(releaseage.ErrBadStatus),
		},
		{
			name: "an .info the proxy answers 429 for", listing: records, goLine: goLine,
			picked: taggedInfo, answer: answerBody(http.StatusTooManyRequests, ""), failsWith: is(releaseage.ErrBadStatus),
		},
		{
			name: "an .info that does not parse", listing: records, goLine: goLine,
			picked: taggedInfo, answer: answerBody(http.StatusOK, notJSON), failsWith: syntaxError,
		},
		{
			name: "an .info request that never reaches the proxy", listing: records, goLine: goLine,
			picked: taggedInfo, answer: dropped, failsWith: is(syscall.ECONNRESET),
		},
		{
			name: "a module path the proxy cannot be asked about", goLine: goLine,
			listing:   stream(t, listed{Path: "example.com/has space", Version: tagV100, Update: &upgrade{Version: tagV110}}),
			failsWith: invalidPath,
		},
		{
			name: "a version the proxy cannot be asked about", goLine: goLine,
			listing:   stream(t, listed{Path: untagged, Version: tagV100, Update: &upgrade{Version: "v1.1.0!"}}),
			failsWith: invalidVersion,
		},
	} {
		t.Run(failing.name, func(t *testing.T) {
			t.Parallel()

			source := newSource()
			source.info(tagged, tagV110, oldTime())

			cfg := source.config(t)
			if failing.answer != nil {
				intercept(cfg, failing.picked, failing.answer)
			}

			updates, err := releaseage.Plan(t.Context(), cfg, strings.NewReader(failing.listing), failing.goLine)
			if !failing.failsWith(err) {
				t.Fatalf("plan = %v, %v, want the failure %s names", updates, err, failing.name)
			}

			if updates != nil {
				t.Fatalf("a failed plan returned moves: %v", updates)
			}
		})
	}
}

// TestCheckRefusesAVersionTheRuleDoesNotAllow is the post-check: the plan moved
// tagged to an old version, and module resolution brought in a version the
// rule refuses, whether by raising a module, adding one the before graph did
// not have, or raising the go line. The run names the refused version and
// leaves tagged unnamed.
func TestCheckRefusesAVersionTheRuleDoesNotAllow(t *testing.T) {
	t.Parallel()

	const tagV130 = "v1.3.0"

	for _, refusal := range []struct {
		stage   func(*source)
		name    string
		before  string
		after   string
		module  string
		version string
	}{
		{
			name:   "a version module resolution raised, first seen after the cutoff",
			before: graph(t, mainModule(goLine), required(tagged, tagV100), required(raised, tagV120)),
			after:  graph(t, mainModule(goLine), required(tagged, tagV110), required(raised, tagV130)),
			stage: func(source *source) {
				source.info(raised, tagV130, oldTime())
				source.firstSeen(raised, tagV130, youngTime())
			},
			module: raised, version: tagV130,
		},
		{
			name:   "a module new to the graph, first seen after the cutoff",
			before: graph(t, mainModule(goLine), required(tagged, tagV100)),
			after:  graph(t, mainModule(goLine), required(tagged, tagV110), required(raised, tagV130)),
			stage: func(source *source) {
				source.info(raised, tagV130, oldTime())
				source.firstSeen(raised, tagV130, youngTime())
			},
			module: raised, version: tagV130,
		},
		{
			name:   "a module new to the graph, committed after the cutoff",
			before: graph(t, mainModule(goLine), required(tagged, tagV100)),
			after:  graph(t, mainModule(goLine), required(tagged, tagV110), required(raised, tagV130)),
			stage:  func(source *source) { source.info(raised, tagV130, youngTime()) },
			module: raised, version: tagV130,
		},
		{
			name:   "a module new to the graph with no release date",
			before: graph(t, mainModule(goLine), required(tagged, tagV100)),
			after:  graph(t, mainModule(goLine), required(tagged, tagV110), required(raised, tagV130)),
			stage:  func(*source) {},
			module: raised, version: tagV130,
		},
		{
			name:   "a go line raised to a release committed after the cutoff",
			before: graph(t, mainModule(goLine), required(tagged, tagV100)),
			after:  graph(t, mainModule("1.27.4"), required(tagged, tagV110)),
			stage:  func(source *source) { source.info(toolchainModule, go1274, youngTime()) },
			module: toolchainModule, version: go1274,
		},
	} {
		t.Run(refusal.name, func(t *testing.T) {
			t.Parallel()

			source := newSource()
			source.info(tagged, tagV110, oldTime())
			refusal.stage(source)

			err := releaseage.Check(t.Context(), source.config(t),
				strings.NewReader(refusal.before), strings.NewReader(refusal.after))
			if !errors.Is(err, releaseage.ErrTooYoung) {
				t.Fatalf("check = %v, want ErrTooYoung for %s@%s", err, refusal.module, refusal.version)
			}

			if !source.reported(t, slog.LevelInfo, refusal.module, refusal.version) {
				t.Fatalf("no log line names the refused %s@%s:\n%s", refusal.module, refusal.version, source.logs.String())
			}

			if source.reported(t, slog.LevelInfo, tagged) {
				t.Fatalf("a log line names %s, which moved to an old version:\n%s", tagged, source.logs.String())
			}
		})
	}
}

// TestCheckPassesAGraphTheRuleAllows covers the runs that went to plan: a new
// module and a moved one, both old enough, a go line raised to an old release,
// a dropped module, and an unchanged graph. A version looked up without cause
// would find no .info and fail the check, so a pass shows that unchanged and
// dropped modules are left alone.
func TestCheckPassesAGraphTheRuleAllows(t *testing.T) {
	t.Parallel()

	const untaggedVersion = "v0.1.0"

	unchanged := graph(t, mainModule(goLine), required(tagged, tagV100), required(untagged, untaggedVersion))

	for _, allowed := range []struct {
		name   string
		before string
		after  string
	}{
		{
			name:   "a moved module and a new one, both old enough, beside an unchanged one",
			before: unchanged,
			after: graph(t, mainModule(goLine),
				required(tagged, tagV110), required(untagged, untaggedVersion), required(raised, tagV100)),
		},
		{
			name:   "a go line raised to a release older than the cutoff",
			before: unchanged,
			after:  graph(t, mainModule("1.27.3"), required(tagged, tagV100), required(untagged, untaggedVersion)),
		},
		{
			name:   "a module dropped from the graph",
			before: unchanged,
			after:  graph(t, mainModule(goLine), required(tagged, tagV100)),
		},
		{name: "a graph that did not change", before: unchanged, after: unchanged},
	} {
		t.Run(allowed.name, func(t *testing.T) {
			t.Parallel()

			source := newSource()
			source.info(tagged, tagV110, oldTime())
			source.info(raised, tagV100, oldTime())
			source.info(toolchainModule, go1273, oldTime())

			err := releaseage.Check(t.Context(), source.config(t),
				strings.NewReader(allowed.before), strings.NewReader(allowed.after))
			if err != nil {
				t.Fatalf("check: %v", err)
			}
		})
	}
}

// TestCheckFailsApartFromATooYoungVersion covers the failures that are not the
// rule's: a graph that does not parse, and a proxy that answers with an error
// or not at all. None of them may come back as ErrTooYoung, because
// update-deps.sh reads that one as a version to hold back rather than a check
// that could not finish.
func TestCheckFailsApartFromATooYoungVersion(t *testing.T) {
	t.Parallel()

	before := graph(t, mainModule(goLine), required(tagged, tagV100))
	after := graph(t, mainModule(goLine), required(tagged, tagV110))
	taggedInfo := to(proxyHost, infoPath(tagged, tagV110))

	for _, failing := range []struct {
		failsWith func(error) bool
		answer    answer
		name      string
		before    string
		after     string
	}{
		{name: "a before graph that does not parse", before: notJSON, after: after, failsWith: syntaxError},
		{name: "an after graph that does not parse", before: before, after: notJSON, failsWith: syntaxError},
		{
			name: "a changed version whose .info answers 503", before: before, after: after,
			answer: answerBody(http.StatusServiceUnavailable, ""), failsWith: is(releaseage.ErrBadStatus),
		},
		{
			name: "a changed version whose .info answers 403", before: before, after: after,
			answer: answerBody(http.StatusForbidden, ""), failsWith: is(releaseage.ErrBadStatus),
		},
		{
			name: "a changed version whose .info request never arrives", before: before, after: after,
			answer: dropped, failsWith: is(syscall.ECONNRESET),
		},
	} {
		t.Run(failing.name, func(t *testing.T) {
			t.Parallel()

			source := newSource()
			source.info(tagged, tagV110, oldTime())

			cfg := source.config(t)
			if failing.answer != nil {
				intercept(cfg, taggedInfo, failing.answer)
			}

			err := releaseage.Check(t.Context(), cfg, strings.NewReader(failing.before), strings.NewReader(failing.after))
			if !failing.failsWith(err) || errors.Is(err, releaseage.ErrTooYoung) {
				t.Fatalf("check = %v, want the failure %s names and not ErrTooYoung", err, failing.name)
			}
		})
	}
}

// TestNPMSkipsAReleasePublishedAfterTheCutoff covers a package whose latest
// release is a day too young: the release before it is taken, a version past
// the latest dist-tag is never a candidate, and the skip is reported.
func TestNPMSkipsAReleasePublishedAfterTheCutoff(t *testing.T) {
	t.Parallel()

	source := newSource()
	source.packages[leftPackage] = packageDocument(t, release120, map[string]time.Time{
		release100: oldTime(), release110: oldTime(), release120: youngTime(), "3.0.0": oldTime(),
	})
	source.packages[rightPackage] = packageDocument(t, release200, map[string]time.Time{release200: oldTime()})

	updates := npm(t, source, `{"dependencies": {"left": "1.0.0"}, "devDependencies": {"@scope/right": "2.0.0"}}`)

	want := []releaseage.Update{{Name: leftPackage, Current: release100, Next: release110, Released: oldTime()}}
	if !slices.Equal(updates, want) {
		t.Fatalf("npm = %v, want %v", updates, want)
	}

	if !source.reported(t, slog.LevelInfo, leftPackage, release120) {
		t.Fatalf("no log line names the skipped %s@%s:\n%s", leftPackage, release120, source.logs.String())
	}
}

// TestNPMMovesDevDependenciesAlongsideDependencies covers the two lists
// package.json keeps: a devDependency with a newer release moves the same as a
// dependency does, and the moves come back sorted by name.
func TestNPMMovesDevDependenciesAlongsideDependencies(t *testing.T) {
	t.Parallel()

	source := newSource()
	source.packages[leftPackage] = packageDocument(t, release110, map[string]time.Time{release100: oldTime(), release110: oldTime()})
	source.packages[rightPackage] = packageDocument(t, release210, map[string]time.Time{release200: oldTime(), release210: oldTime()})

	updates := npm(t, source, `{"dependencies": {"left": "1.0.0"}, "devDependencies": {"@scope/right": "2.0.0"}}`)

	want := []releaseage.Update{
		{Name: rightPackage, Current: release200, Next: release210, Released: oldTime()},
		{Name: leftPackage, Current: release100, Next: release110, Released: oldTime()},
	}
	if !slices.Equal(updates, want) {
		t.Fatalf("npm = %v, want %v", updates, want)
	}
}

// TestNPMNeverOffersAnUnpublishedVersion covers a version the registry still
// dates in its time map after it was unpublished. The newer release is too
// young, and the unpublished one between it and the pin is never taken in its
// place, because npm could not install it.
func TestNPMNeverOffersAnUnpublishedVersion(t *testing.T) {
	t.Parallel()

	source := newSource()
	source.packages[leftPackage] = registryDocument(t, release120,
		map[string]time.Time{release100: oldTime(), release110: oldTime(), release120: youngTime()},
		[]string{release100, release120})

	if updates := npm(t, source, `{"dependencies": {"left": "1.0.0"}}`); len(updates) != 0 {
		t.Fatalf("npm = %v, want no move: 1.1.0 is unpublished and 1.2.0 too young", updates)
	}
}

// TestNPMLeavesOutPreReleases covers the target npm-check-updates moves toward:
// the release is too young, and its release candidate is not taken in its
// place even though it is old enough.
func TestNPMLeavesOutPreReleases(t *testing.T) {
	t.Parallel()

	const candidate = "1.1.0-rc.1"

	source := newSource()
	source.packages[leftPackage] = packageDocument(t, release110,
		map[string]time.Time{release100: oldTime(), candidate: oldTime(), release110: youngTime()})

	if updates := npm(t, source, `{"dependencies": {"left": "1.0.0"}}`); len(updates) != 0 {
		t.Fatalf("npm = %v, want no move to a release candidate", updates)
	}
}

// TestNPMTreatsAPublishTimeAtTheCutoffAsYoung is the cutoff boundary for npm.
func TestNPMTreatsAPublishTimeAtTheCutoffAsYoung(t *testing.T) {
	t.Parallel()

	source := newSource()
	source.packages[leftPackage] = packageDocument(t, release110, map[string]time.Time{release100: oldTime(), release110: cutoff()})

	if updates := npm(t, source, `{"dependencies": {"left": "1.0.0"}}`); len(updates) != 0 {
		t.Fatalf("npm = %v, want no move for a release published at the cutoff", updates)
	}
}

// TestNPMHoldsAReleaseWithNoPublishTime covers a published version the
// registry's time map does not date. It is never taken, and the hold is
// reported as a warning.
func TestNPMHoldsAReleaseWithNoPublishTime(t *testing.T) {
	t.Parallel()

	source := newSource()
	source.packages[leftPackage] = packageDocument(t, release110, map[string]time.Time{release100: oldTime()}, release110)

	if updates := npm(t, source, `{"dependencies": {"left": "1.0.0"}}`); len(updates) != 0 {
		t.Fatalf("npm = %v, want no move for an undated release", updates)
	}

	if !source.reported(t, slog.LevelWarn, leftPackage, release110) {
		t.Fatalf("no log line names the held %s@%s:\n%s", leftPackage, release110, source.logs.String())
	}
}

// TestNPMFailsRatherThanReportNoMove covers each failure NPM names: a
// package.json that does not parse, an entry in either list that is not an
// exact version, and a registry that answers with an error or does not have
// the package. The last one carries no error the package exports, so that
// case can only check that the run failed.
func TestNPMFailsRatherThanReportNoMove(t *testing.T) {
	t.Parallel()

	const pinned = `{"dependencies": {"left": "1.0.0"}}`

	for _, failing := range []struct {
		failsWith func(error) bool
		answer    answer
		name      string
		manifest  string
	}{
		{name: "a package.json that does not parse", manifest: notJSON, failsWith: syntaxError},
		{name: "a dependency pinned to a range", manifest: `{"dependencies": {"left": "^1.0.0"}}`, failsWith: is(releaseage.ErrNotRelease)},
		{name: "a devDependency pinned to a range", manifest: `{"devDependencies": {"left": "~1.0.0"}}`, failsWith: is(releaseage.ErrNotRelease)},
		{
			name: "a registry that answers 503", manifest: pinned,
			answer: answerBody(http.StatusServiceUnavailable, ""), failsWith: is(releaseage.ErrBadStatus),
		},
		{name: "a registry that does not have the package", manifest: pinned, answer: answerBody(http.StatusNotFound, ""), failsWith: failed},
	} {
		t.Run(failing.name, func(t *testing.T) {
			t.Parallel()

			source := newSource()
			source.packages[leftPackage] = packageDocument(t, release110, map[string]time.Time{release100: oldTime(), release110: oldTime()})

			cfg := source.config(t)
			if failing.answer != nil {
				intercept(cfg, to(registryHost, "/"+leftPackage), failing.answer)
			}

			updates, err := releaseage.NPM(t.Context(), cfg, strings.NewReader(failing.manifest))
			if !failing.failsWith(err) {
				t.Fatalf("npm = %v, %v, want the failure %s names", updates, err, failing.name)
			}

			if updates != nil {
				t.Fatalf("a failed npm plan returned moves: %v", updates)
			}
		})
	}
}

// listed is one go list record in the wire shape the plan reads, spelled out
// here rather than taken from the package so a case serves what go list
// prints.
type listed struct {
	Update   *upgrade `json:"Update,omitempty"`   //nolint:tagliatelle // go list and the module index name their fields in Go style
	Path     string   `json:"Path"`               //nolint:tagliatelle // go list and the module index name their fields in Go style
	Version  string   `json:"Version"`            //nolint:tagliatelle // go list and the module index name their fields in Go style
	Versions []string `json:"Versions,omitempty"` //nolint:tagliatelle // go list and the module index name their fields in Go style
}

// upgrade is the Update half of a go list record.
type upgrade struct {
	Version string `json:"Version"` //nolint:tagliatelle // go list and the module index name their fields in Go style
}

// graphEntry is one `go list -m -json all` record.
type graphEntry struct {
	Path      string `json:"Path"`                //nolint:tagliatelle // go list and the module index name their fields in Go style
	Version   string `json:"Version,omitempty"`   //nolint:tagliatelle // go list and the module index name their fields in Go style
	GoVersion string `json:"GoVersion,omitempty"` //nolint:tagliatelle // go list and the module index name their fields in Go style
	Main      bool   `json:"Main,omitempty"`      //nolint:tagliatelle // go list and the module index name their fields in Go style
}

// indexLine is one entry of the index feed.
type indexLine struct {
	Timestamp time.Time `json:"Timestamp"` //nolint:tagliatelle // go list and the module index name their fields in Go style
	Path      string    `json:"Path"`      //nolint:tagliatelle // go list and the module index name their fields in Go style
	Version   string    `json:"Version"`   //nolint:tagliatelle // go list and the module index name their fields in Go style
}

// source stands the proxy, its index, and the npm registry up behind one
// handler. A version with no info entry answers 404, as the proxy does. The
// index ends each page with an entry stamped as it answers, the way the live
// feed is current to the second, except on the first behind reads. logs holds
// the run's log lines.
type source struct {
	infos      map[string]time.Time
	answered   map[string]time.Time
	packages   map[string]string
	index      []indexLine
	toolchains []string
	logs       bytes.Buffer
	behind     atomic.Int64
}

// neverCurrent is a count of behind reads no case gets through, and indexWait
// the wait the catch-up case allows: long enough for one more read, short
// enough to keep the suite fast.
const (
	neverCurrent = 1 << 20
	indexWait    = 200 * time.Millisecond
)

// newSource returns a source with nothing in it.
func newSource() *source {
	return &source{infos: map[string]time.Time{}, answered: map[string]time.Time{}, packages: map[string]string{}}
}

// answerAt makes the proxy's .info answer for a version carry a Date header
// with the given time, the way the real proxy states its own clock.
func (s *source) answerAt(path, version string, answered time.Time) {
	s.answered[path+"@"+version] = answered
}

// info records the commit time a version's .info carries.
func (s *source) info(path, version string, committed time.Time) {
	s.infos[path+"@"+version] = committed
}

// firstSeen records an index entry. Entries are kept in time order, which is
// the order the feed returns them in.
func (s *source) firstSeen(path, version string, cached time.Time) {
	s.index = append(s.index, indexLine{Path: path, Version: version, Timestamp: cached})
	slices.SortStableFunc(s.index, func(left, right indexLine) int { return left.Timestamp.Compare(right.Timestamp) })
}

// config returns a Config whose client answers from this source in-process.
// The logger keeps Info and above, the lines the command shows on stderr.
func (s *source) config(t *testing.T) *releaseage.Config {
	t.Helper()

	return &releaseage.Config{
		Cutoff:   cutoff(),
		Client:   nettest.Client(s.handler(t)),
		Logger:   slog.New(slog.NewJSONHandler(&s.logs, nil)),
		Proxy:    "https://" + proxyHost,
		Index:    "https://" + indexHost,
		Registry: "https://" + registryHost,
	}
}

// reported reports whether a line the run logged at least at level carries
// every one of values as an attribute, which is how a case tells that a hold
// or a skip was shown, and what it named, without matching the sentence.
func (s *source) reported(t *testing.T, least slog.Level, values ...string) bool {
	t.Helper()

	for line := range strings.Lines(s.logs.String()) {
		var record map[string]any
		if err := json.Unmarshal([]byte(line), &record); err != nil {
			t.Fatalf("parse the log line %q: %v", line, err)
		}

		var level slog.Level
		if err := level.UnmarshalText(fmt.Append(nil, record[slog.LevelKey])); err != nil {
			t.Fatalf("read the level of the log line %q: %v", line, err)
		}

		if level >= least && carries(record, values) {
			return true
		}
	}

	return false
}

// carries reports whether a log record holds each value as one of its
// attributes, leaving out the time, level, and message every record has.
func carries(record map[string]any, values []string) bool {
	attributes := make(map[string]bool, len(record))

	for key, value := range record {
		if text, isText := value.(string); isText && key != slog.TimeKey && key != slog.LevelKey && key != slog.MessageKey {
			attributes[text] = true
		}
	}

	for _, want := range values {
		if !attributes[want] {
			return false
		}
	}

	return true
}

// handler routes each request to the source its host names.
func (s *source) handler(t *testing.T) http.Handler {
	t.Helper()

	return http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		var (
			body  string
			found bool
		)

		switch request.URL.Host {
		case proxyHost:
			body, found = s.proxy(t, request.URL.Path)
			s.stampDate(writer, request.URL.Path)
		case indexHost:
			body, found = s.indexPage(t, request.URL.Query()), true
		case registryHost:
			body, found = s.packages[strings.TrimPrefix(request.URL.Path, "/")]
		}

		if !found {
			http.NotFound(writer, request)

			return
		}

		if _, err := writer.Write([]byte(body)); err != nil {
			t.Errorf("source: write %s: %v", request.URL, err)
		}
	})
}

// proxy answers the toolchain list and each version's .info.
func (s *source) proxy(t *testing.T, path string) (string, bool) {
	t.Helper()

	if path == toolchainList {
		return strings.Join(s.toolchains, "\n") + "\n", true
	}

	modulePath, version, cut := strings.Cut(strings.TrimSuffix(strings.TrimPrefix(path, "/"), ".info"), "/@v/")
	if !cut {
		return "", false
	}

	committed, recorded := s.infos[modulePath+"@"+version]
	if !recorded {
		return "", false
	}

	return encode(t, map[string]any{"Version": version, "Time": committed}), true
}

// stampDate sets the Date header a case gave a version's .info answer.
func (s *source) stampDate(writer http.ResponseWriter, path string) {
	modulePath, version, _ := strings.Cut(strings.TrimSuffix(strings.TrimPrefix(path, "/"), ".info"), "/@v/")
	if answered, stamped := s.answered[modulePath+"@"+version]; stamped {
		writer.Header().Set("Date", answered.UTC().Format(http.TimeFormat))
	}
}

// indexPage answers one page of the feed the way index.golang.org does: entries
// at or after since, oldest first, at most limit of them and never more than
// a full page, whatever limit asks for.
func (s *source) indexPage(t *testing.T, query url.Values) string {
	t.Helper()

	since, err := time.Parse(time.RFC3339Nano, query.Get("since"))
	if err != nil {
		t.Errorf("index: since %q: %v", query.Get("since"), err)
	}

	limit, err := strconv.Atoi(query.Get("limit"))
	if err != nil {
		t.Errorf("index: limit %q: %v", query.Get("limit"), err)
	}

	limit = min(limit, indexPageSize)

	var page []any

	for _, entry := range s.index {
		if !entry.Timestamp.Before(since) && len(page) < limit {
			page = append(page, entry)
		}
	}

	if s.behind.Add(-1) < 0 && len(page) < limit {
		page = append(page, indexLine{Path: "example.com/live", Version: tagV100, Timestamp: time.Now().UTC()})
	}

	return stream(t, page...)
}

// infoPath is the proxy path of one version's .info. Every module these cases
// name is lower case, so its escaped path is its own.
func infoPath(modulePath, version string) string {
	return "/" + modulePath + "/@v/" + version + ".info"
}

// plan runs Plan over the records at goLine, failing the case on an error.
func plan(t *testing.T, from *source, records ...listed) []releaseage.Update {
	t.Helper()

	values := make([]any, 0, len(records))
	for _, record := range records {
		values = append(values, record)
	}

	updates, err := releaseage.Plan(t.Context(), from.config(t), strings.NewReader(stream(t, values...)), goLine)
	if err != nil {
		t.Fatalf("plan: %v", err)
	}

	return updates
}

// npm runs NPM over a package.json body, failing the case on an error.
func npm(t *testing.T, from *source, packageJSON string) []releaseage.Update {
	t.Helper()

	updates, err := releaseage.NPM(t.Context(), from.config(t), strings.NewReader(packageJSON))
	if err != nil {
		t.Fatalf("npm: %v", err)
	}

	return updates
}

// packageDocument renders a registry package document in which every dated
// version, and each undated one, is still published.
func packageDocument(t *testing.T, latest string, published map[string]time.Time, undated ...string) string {
	t.Helper()

	return registryDocument(t, latest, published, append(slices.Collect(maps.Keys(published)), undated...))
}

// registryDocument renders a registry package document: the latest dist-tag,
// a publish time for each dated version, and the versions still published,
// which an unpublished version is missing from while its time stays.
func registryDocument(t *testing.T, latest string, published map[string]time.Time, versions []string) string {
	t.Helper()

	entries := make(map[string]any, len(versions))
	for _, version := range versions {
		entries[version] = map[string]string{versionKey: version}
	}

	return encode(t, map[string]any{"dist-tags": map[string]string{"latest": latest}, "time": published, "versions": entries})
}

// graph renders a `go list -m -json all` stream.
func graph(t *testing.T, entries ...graphEntry) string {
	t.Helper()

	values := make([]any, 0, len(entries))
	for _, entry := range entries {
		values = append(values, entry)
	}

	return stream(t, values...)
}

// mainModule is the main module's graph record at a go line.
func mainModule(line string) graphEntry {
	return graphEntry{Path: mainPath, Main: true, GoVersion: line}
}

// required is one requirement's graph record.
func required(path, version string) graphEntry {
	return graphEntry{Path: path, Version: version}
}

// failed matches any failure, for a case whose failure wraps no error the
// package exports, such as a 404 for a record the run cannot do without.
func failed(err error) bool {
	return err != nil
}

// is matches a failure that wraps target.
func is(target error) func(error) bool {
	return func(err error) bool { return errors.Is(err, target) }
}

// syntaxError matches a failure that wraps a JSON syntax error.
func syntaxError(err error) bool {
	_, found := errors.AsType[*json.SyntaxError](err)

	return found
}

// invalidPath matches a failure that wraps a module path the proxy protocol
// cannot carry.
func invalidPath(err error) bool {
	_, found := errors.AsType[*module.InvalidPathError](err)

	return found
}

// invalidVersion matches a failure that wraps a version the proxy protocol
// cannot carry.
func invalidVersion(err error) bool {
	_, found := errors.AsType[*module.InvalidVersionError](err)

	return found
}

// stream renders values as a stream of JSON documents, one per line, the shape
// go list and the index feed both print. A value that will not encode fails
// the case, since an empty stream would read as a feed with nothing in it.
func stream(t *testing.T, values ...any) string {
	t.Helper()

	var rendered strings.Builder

	encoder := json.NewEncoder(&rendered)
	for _, value := range values {
		if err := encoder.Encode(value); err != nil {
			t.Fatalf("encode a fixture stream: %v", err)
		}
	}

	return rendered.String()
}

// encode renders a fixture through encoding/json rather than by concatenation,
// and fails the case on a value that will not encode.
func encode(t *testing.T, value any) string {
	t.Helper()

	raw, err := json.Marshal(value)
	if err != nil {
		t.Fatalf("encode a fixture: %v", err)
	}

	return string(raw)
}
