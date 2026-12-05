package bwpin_test

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"io"
	"io/fs"
	"log/slog"
	"maps"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/chadit/CairnOS/internal/bwpin"
	"github.com/chadit/CairnOS/internal/nettest"
	"github.com/chadit/CairnOS/internal/rootfile"
	"github.com/chadit/CairnOS/internal/symlinktest"
)

// The version already pinned in the fixture file, the one the fake feed is
// newest at, the body the fixture archive carries, and a newer release tag
// from another product that the CLI tag pattern must skip.
const (
	pinnedVersion = "2026.8.0"
	newerVersion  = "2026.10.0"
	binaryBody    = "#!/bin/sh\necho 2026.10.0\n"
	webReleaseTag = "web-v2027.1.0"
)

// newerTag is the release tag of newerVersion, and youngerTag a CLI release
// newer still that the cases make too young or unfinished.
const (
	newerTag   = "cli-v" + newerVersion
	youngerTag = "cli-v2026.11.0"
)

// entryName is the one file a release archive holds, spelled out here rather
// than read from the package, so a case fails if that name ever changes.
const entryName = "bw"

// downloadPrefix is the path the fake release host serves archives under,
// releasesPath the path of the release listing, and emptyPage the body the
// API answers a page past the end with.
const (
	downloadPrefix = "/download/"
	releasesPath   = "/repos/bitwarden/clients/releases"
	emptyPage      = "[]"
)

// releasesPerPage is the most releases the API returns in one page, spelled
// out here so the paging cases fail if the package's number drifts.
const releasesPerPage = 100

// assetCap is the most bytes the package takes for one archive, spelled out
// here so the size case fails if the cap is raised.
const assetCap = 256 << 20

// plainBase is an API base an operator typed as http.
const plainBase = "http://bwpin.test"

// plaintextAsset is where the downgrade case redirects an asset request. The
// guard refuses the hop on its scheme, so nothing ever has to serve this.
const plaintextAsset = "http://bwpin.test/download/plaintext.zip"

// apiToken is the token the token case configures, and the header value the
// release listing has to carry.
const (
	apiToken     = "fixture-token"
	bearerHeader = "Bearer " + apiToken
)

// olderVersion is a CLI release between the pinned one and newerVersion.
const olderVersion = "2026.9.0"

// generatedPerm is the mode checked-in source carries, which the rewritten
// pin has to carry too.
const generatedPerm = 0o644

// cutoff is the latest publish time every case allows.
func cutoff() time.Time {
	return time.Date(2026, time.November, 20, 0, 0, 0, 0, time.UTC)
}

// oldRelease is ten days before the cutoff, when a feed entry with no date of
// its own is published, and youngRelease a day after it.
func oldRelease() time.Time   { return cutoff().Add(-10 * 24 * time.Hour) }
func youngRelease() time.Time { return cutoff().Add(24 * time.Hour) }

// TestRunRewritesThePinForANewerRelease is the whole point of the tool: the
// feed has moved past the file, so both archives are hashed, the four
// digests land in the generated file, and the file keeps the mode checked-in
// source carries whatever mode it arrived with.
func TestRunRewritesThePinForANewerRelease(t *testing.T) {
	t.Parallel()

	archive, archiveSum := buildZip(t)
	out := stagePinFile(t)

	cfg := serveRelease(t, feed(
		feedEntry{TagName: webReleaseTag},
		feedEntry{TagName: newerTag},
		feedEntry{TagName: "cli-v" + pinnedVersion},
	), archive)
	cfg.Out = out

	if err := bwpin.Run(t.Context(), &cfg); err != nil {
		t.Fatalf("run: %v", err)
	}

	rendered := readFile(t, out)

	for _, want := range []string{newerVersion, archiveSum, digestOf(binaryBody)} {
		if !strings.Contains(rendered, want) {
			t.Fatalf("the rewritten pin does not carry %q:\n%s", want, rendered)
		}
	}

	if version := versionIn(t, out); version != newerVersion {
		t.Fatalf("rewritten version = %q, want %q", version, newerVersion)
	}

	if mode := modeOf(t, out); mode != generatedPerm {
		t.Fatalf("the rewritten pin has mode %v, want %v", mode, fs.FileMode(generatedPerm))
	}
}

// TestRunRecordsEachPlatformsOwnDigests covers the pairing of digest to
// platform. The two archives differ, so each of the seven constants has one
// right value, and a pin that put the linux digest on the macOS line would
// fail every macOS install.
func TestRunRecordsEachPlatformsOwnDigests(t *testing.T) {
	t.Parallel()

	const (
		linuxBody = "#!/bin/sh\necho linux\n"
		macosBody = "#!/bin/sh\necho macos\n"
	)

	linuxArchive, linuxSum := zipOf(t, zipEntry{name: entryName, body: linuxBody})
	macosArchive, macosSum := zipOf(t, zipEntry{name: entryName, body: macosBody})
	out := stagePinFile(t)

	linuxName, macosName := "bw-linux-"+newerVersion+".zip", "bw-macos-"+newerVersion+".zip"
	inner := releaseHandler(t, feed(feedEntry{TagName: newerTag}), linuxArchive)

	cfg := pointAt(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		if request.URL.Path != downloadPrefix+newerTag+"/"+macosName {
			inner.ServeHTTP(writer, request)

			return
		}

		if _, err := writer.Write(macosArchive); err != nil {
			t.Errorf("macos handler: write archive: %v", err)
		}
	}))
	cfg.Out = out

	if err := bwpin.Run(t.Context(), &cfg); err != nil {
		t.Fatalf("run: %v", err)
	}

	want := map[string]string{
		"bwVersion":            newerVersion,
		"bwLinuxArchive":       linuxName,
		"bwLinuxArchiveSHA256": linuxSum,
		"bwLinuxBinarySHA256":  digestOf(linuxBody),
		"bwMacOSArchive":       macosName,
		"bwMacOSArchiveSHA256": macosSum,
		"bwMacOSBinarySHA256":  digestOf(macosBody),
	}
	if got := pinnedConstants(t, out); !maps.Equal(got, want) {
		t.Fatalf("the pin records %v, want %v", got, want)
	}
}

// TestRunWritesAPinFileThatIsNotThereYet covers the first run in a tree with
// no generated file: that is not a failure, and the run writes it.
func TestRunWritesAPinFileThatIsNotThereYet(t *testing.T) {
	t.Parallel()

	archive, _ := buildZip(t)
	out := filepath.Join(t.TempDir(), "bwpin_gen.go")

	cfg := serveRelease(t, feed(feedEntry{TagName: newerTag}), archive)
	cfg.Out = out

	if err := bwpin.Run(t.Context(), &cfg); err != nil {
		t.Fatalf("run: %v", err)
	}

	if version := versionIn(t, out); version != newerVersion {
		t.Fatalf("the new pin file pins %q, want %q", version, newerVersion)
	}

	if mode := modeOf(t, out); mode != generatedPerm {
		t.Fatalf("the new pin file has mode %v, want %v", mode, fs.FileMode(generatedPerm))
	}
}

// TestRunKeepsThePinWhenItsDirectoryCannotBeWritten covers a bump whose
// downloads and hashes all succeed but whose output directory is read-only.
// The run fails with the permission error, the previous pin keeps its bytes,
// and the directory holds nothing but that pin.
func TestRunKeepsThePinWhenItsDirectoryCannotBeWritten(t *testing.T) {
	t.Parallel()

	if os.Geteuid() == 0 {
		t.Skip("root writes into a read-only directory, so the failure cannot be staged")
	}

	archive, _ := buildZip(t)
	out := stagePinFile(t)
	before := readFile(t, out)
	dir := filepath.Dir(out)

	if err := os.Chmod(dir, 0o500); err != nil {
		t.Fatalf("make the output directory read-only: %v", err)
	}

	t.Cleanup(func() {
		if err := os.Chmod(dir, 0o700); err != nil {
			t.Errorf("make the output directory writable again: %v", err)
		}
	})

	cfg := serveRelease(t, feed(feedEntry{TagName: newerTag}), archive)
	cfg.Out = out

	if err := bwpin.Run(t.Context(), &cfg); !errors.Is(err, fs.ErrPermission) {
		t.Fatalf("run = %v, want a permission error", err)
	}

	if after := readFile(t, out); after != before {
		t.Fatalf("a failed write changed the pin:\n%s", after)
	}

	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("list the output directory: %v", err)
	}

	if len(entries) != 1 || entries[0].Name() != filepath.Base(out) {
		t.Fatalf("the output directory holds %v, want only %s", entries, filepath.Base(out))
	}
}

// TestRunPrefersTheHighestVersionNotTheNewestEntry covers the calendar-shaped
// numbering. A string compare puts 2026.10.0 below 2026.9.0, and the feed is
// not guaranteed to list the CLI releases in any particular order.
func TestRunPrefersTheHighestVersionNotTheNewestEntry(t *testing.T) {
	t.Parallel()

	archive, _ := buildZip(t)
	out := stagePinFile(t)

	cfg := serveRelease(t, feed(
		feedEntry{TagName: "cli-v" + olderVersion},
		feedEntry{TagName: newerTag},
		feedEntry{TagName: "cli-v2027.1.0", Draft: true},
		feedEntry{TagName: "cli-v2027.2.0", Prerelease: true},
	), archive)
	cfg.Out = out

	if err := bwpin.Run(t.Context(), &cfg); err != nil {
		t.Fatalf("run: %v", err)
	}

	if version := versionIn(t, out); version != newerVersion {
		t.Fatalf("picked %q, want the highest finished release %q", version, newerVersion)
	}
}

// TestRunLeavesACurrentPinAlone is what an operator sees most runs. Nothing is
// downloaded and the file keeps its bytes, so a bump that had nothing to do
// leaves no diff to review.
func TestRunLeavesACurrentPinAlone(t *testing.T) {
	t.Parallel()

	archive, _ := buildZip(t)
	out := stagePinFile(t)
	before := readFile(t, out)

	var downloads atomic.Int64

	cfg := serveRelease(t, feed(feedEntry{TagName: "cli-v" + pinnedVersion}), archive)
	cfg.Out = out
	cfg.Client = countingClient(cfg.Client, &downloads)

	if err := bwpin.Run(t.Context(), &cfg); err != nil {
		t.Fatalf("run: %v", err)
	}

	if after := readFile(t, out); after != before {
		t.Fatalf("a current pin was rewritten:\n%s", after)
	}

	if hits := downloads.Load(); hits != 0 {
		t.Fatalf("a current pin fetched %d assets, want none", hits)
	}
}

// TestRunRefusesAnArchiveThatIsNotOneBwFile covers a release layout change: an
// archive holding another name, a second entry beside bw, nothing, a bw that
// is not a regular file, or bytes that are not a zip at all. A digest taken
// from any of them would describe a file the installer never unpacks, and
// every host would then refuse the download it just verified.
func TestRunRefusesAnArchiveThatIsNotOneBwFile(t *testing.T) {
	t.Parallel()

	for _, layout := range []struct {
		want    error
		name    string
		entries []zipEntry
		notZip  bool
	}{
		{name: "one entry with another name", entries: []zipEntry{{name: "bw-oss", body: binaryBody}}, want: bwpin.ErrArchiveLayout},
		{
			name:    "bw and a second entry",
			entries: []zipEntry{{name: entryName, body: binaryBody}, {name: "README.md", body: "notes"}},
			want:    bwpin.ErrArchiveLayout,
		},
		{name: "no entries", want: bwpin.ErrArchiveLayout},
		{
			name:    "a symlink named bw",
			entries: []zipEntry{{name: entryName, body: "/bin/sh", mode: fs.ModeSymlink | 0o777}},
			want:    bwpin.ErrArchiveLayout,
		},
		{name: "bytes that are not a zip", notZip: true, want: zip.ErrFormat},
	} {
		t.Run(layout.name, func(t *testing.T) {
			t.Parallel()

			archive, _ := zipOf(t, layout.entries...)
			if layout.notZip {
				archive = []byte(binaryBody)
			}

			out := stagePinFile(t)
			before := readFile(t, out)

			cfg := serveRelease(t, feed(feedEntry{TagName: newerTag}), archive)
			cfg.Out = out

			if err := bwpin.Run(t.Context(), &cfg); !errors.Is(err, layout.want) {
				t.Fatalf("run = %v, want %v", err, layout.want)
			}

			if after := readFile(t, out); after != before {
				t.Fatalf("a refused archive rewrote the pin:\n%s", after)
			}
		})
	}
}

// TestRunRefusesAnArchivePastTheSizeCap covers an asset host that keeps
// sending. The run stops one byte past the cap rather than write until the
// disk fills, and leaves the pin alone.
func TestRunRefusesAnArchivePastTheSizeCap(t *testing.T) {
	t.Parallel()

	out := stagePinFile(t)
	before := readFile(t, out)

	cfg := serveRelease(t, feed(feedEntry{TagName: newerTag}), nil)
	inner := cfg.Client.Transport
	cfg.Client = &http.Client{Transport: roundTripFunc(func(request *http.Request) (*http.Response, error) {
		if !strings.HasPrefix(request.URL.Path, downloadPrefix) {
			return inner.RoundTrip(request)
		}

		zeros, err := os.Open("/dev/zero")
		if err != nil {
			return nil, err
		}

		return &http.Response{
			StatusCode: http.StatusOK, Header: http.Header{}, Request: request,
			Body: struct {
				io.Reader
				io.Closer
			}{io.LimitReader(zeros, assetCap+1), zeros},
		}, nil
	})}
	cfg.Out = out

	if err := bwpin.Run(t.Context(), &cfg); !errors.Is(err, bwpin.ErrTooLarge) {
		t.Fatalf("run = %v, want ErrTooLarge", err)
	}

	if after := readFile(t, out); after != before {
		t.Fatalf("an oversized archive rewrote the pin:\n%s", after)
	}
}

// TestRunRefusesARedirectOffHTTPS is what the scheme check on the built URL
// cannot cover. These bytes become the digests every host installs without
// asking, so a hop into plaintext has to stop the bump rather than be hashed.
func TestRunRefusesARedirectOffHTTPS(t *testing.T) {
	t.Parallel()

	out := stagePinFile(t)

	cfg := serveDowngrade(t, feed(feedEntry{TagName: newerTag}))
	cfg.Out = out

	if err := bwpin.Run(t.Context(), &cfg); !errors.Is(err, bwpin.ErrNotHTTPS) {
		t.Fatalf("run followed a redirect out of https: %v", err)
	}

	if version := versionIn(t, out); version != pinnedVersion {
		t.Fatalf("a refused bump left the file at %q, want the previous pin %q", version, pinnedVersion)
	}
}

// hopSuffix is what each redirect in the hop-limit case adds to the archive
// path, so the path counts the hops taken so far.
const hopSuffix = "/again"

// TestRunFollowsAtMostNineRedirects covers the hop limit a redirect guard of
// its own would otherwise drop. Nine hops, the most the standard library
// allows, still pin the release; a tenth stops the bump.
func TestRunFollowsAtMostNineRedirects(t *testing.T) {
	t.Parallel()

	for _, chain := range []struct {
		want error
		name string
		hops int
	}{
		{name: "nine redirects", hops: 9},
		{name: "ten redirects", hops: 10, want: bwpin.ErrBadStatus},
	} {
		t.Run(chain.name, func(t *testing.T) {
			t.Parallel()

			archive, _ := buildZip(t)
			out := stagePinFile(t)
			inner := releaseHandler(t, feed(feedEntry{TagName: newerTag}), archive)

			cfg := pointAt(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
				hops := strings.Count(request.URL.Path, hopSuffix)
				if !strings.HasPrefix(request.URL.Path, downloadPrefix) || hops >= chain.hops {
					inner.ServeHTTP(writer, request)

					return
				}

				http.Redirect(writer, request, request.URL.Path+hopSuffix, http.StatusFound)
			}))
			cfg.Out = out

			if err := bwpin.Run(t.Context(), &cfg); !errors.Is(err, chain.want) {
				t.Fatalf("run after %d redirects = %v, want %v", chain.hops, err, chain.want)
			}

			want := newerVersion
			if chain.want != nil {
				want = pinnedVersion
			}

			if version := versionIn(t, out); version != want {
				t.Fatalf("after %d redirects the pin is %q, want %q", chain.hops, version, want)
			}
		})
	}
}

// TestRunRefusesAPlainHTTPBase covers a base URL an operator typed as http.
// Nothing authenticates where those bytes come from, so the run stops before
// it sends anything there, whether the base is the API's or the downloads'.
func TestRunRefusesAPlainHTTPBase(t *testing.T) {
	t.Parallel()

	for _, plain := range []struct {
		refresh func(context.Context, *bwpin.Config) error
		point   func(*bwpin.Config)
		name    string
	}{
		{name: "the API base, for a run", refresh: bwpin.Run, point: func(cfg *bwpin.Config) { cfg.API = plainBase }},
		{name: "the API base, for a dry run", refresh: nextError, point: func(cfg *bwpin.Config) { cfg.API = plainBase }},
		{name: "the download base", refresh: bwpin.Run, point: func(cfg *bwpin.Config) { cfg.Download = plainBase + "/download" }},
	} {
		t.Run(plain.name, func(t *testing.T) {
			t.Parallel()

			archive, _ := buildZip(t)
			out := stagePinFile(t)
			before := readFile(t, out)

			handler, downloaded := recordRequests(releaseHandler(t, feed(feedEntry{TagName: newerTag}), archive), downloadPath)
			cfg := pointAt(handler)
			cfg.Out = out
			plain.point(&cfg)

			if err := plain.refresh(t.Context(), &cfg); !errors.Is(err, bwpin.ErrNotHTTPS) {
				t.Fatalf("refresh over a plain http base = %v, want ErrNotHTTPS", err)
			}

			if got := downloaded(); len(got) != 0 {
				t.Fatalf("downloaded %v over plain http, want nothing", got)
			}

			if after := readFile(t, out); after != before {
				t.Fatalf("a plain http base rewrote the pin:\n%s", after)
			}
		})
	}
}

// TestRunStopsOnAnAnswerThatIsNot200 covers an error page from any of the
// three things a run reads: the release listing, an archive, or the release
// record read again after hashing. Each fails a run, and a failed listing a
// dry run too, with ErrBadStatus, so an error page is never parsed as a
// listing or hashed as an archive.
func TestRunStopsOnAnAnswerThatIsNot200(t *testing.T) {
	t.Parallel()

	for _, failing := range []struct {
		refresh func(context.Context, *bwpin.Config) error
		name    string
		path    string
		status  int
	}{
		{name: "a release listing that answers 403", refresh: bwpin.Run, path: releasesPath, status: http.StatusForbidden},
		{name: "a release listing that answers 500", refresh: bwpin.Run, path: releasesPath, status: http.StatusInternalServerError},
		{name: "a release listing that answers 500, for a dry run", refresh: nextError, path: releasesPath, status: http.StatusInternalServerError},
		{
			name: "an archive that answers 404", refresh: bwpin.Run,
			path: downloadPrefix + newerTag + "/bw-linux-" + newerVersion + ".zip", status: http.StatusNotFound,
		},
		{name: "a release record that answers 404", refresh: bwpin.Run, path: releaseRecordPrefix + newerTag, status: http.StatusNotFound},
	} {
		t.Run(failing.name, func(t *testing.T) {
			t.Parallel()

			archive, _ := buildZip(t)
			out := stagePinFile(t)
			before := readFile(t, out)
			inner := releaseHandler(t, feed(feedEntry{TagName: newerTag}), archive)

			cfg := pointAt(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
				if request.URL.Path == failing.path {
					http.Error(writer, http.StatusText(failing.status), failing.status)

					return
				}

				inner.ServeHTTP(writer, request)
			}))
			cfg.Out = out

			if err := failing.refresh(t.Context(), &cfg); !errors.Is(err, bwpin.ErrBadStatus) {
				t.Fatalf("refresh = %v, want ErrBadStatus", err)
			}

			if after := readFile(t, out); after != before {
				t.Fatalf("a failed answer rewrote the pin:\n%s", after)
			}
		})
	}
}

// TestRunWalksTheReleaseFeed covers paging through the feed every Bitwarden
// client releases into: a CLI release on page 2 is found after a full first
// page, a short or empty page ends the walk, and five full pages is as far as
// it goes. A page the walk does not need is never asked for, since calls
// spend a shared hourly budget.
func TestRunWalksTheReleaseFeed(t *testing.T) {
	t.Parallel()

	release := []feedEntry{{TagName: newerTag}}

	for _, walk := range []struct {
		want      error
		name      string
		pinned    string
		requested []string
		pages     [][]feedEntry
	}{
		{
			name:  "a CLI release on the second page after a full first page",
			pages: [][]feedEntry{webReleases(releasesPerPage), release}, pinned: newerVersion,
			requested: []string{"1", "2"},
		},
		{
			name:  "a short first page",
			pages: [][]feedEntry{webReleases(1), release}, want: bwpin.ErrNoCLIRelease,
			requested: []string{"1"},
		},
		{
			name:  "an empty page after a full one",
			pages: [][]feedEntry{webReleases(releasesPerPage), nil, release}, want: bwpin.ErrNoCLIRelease,
			requested: []string{"1", "2"},
		},
		{
			name: "a CLI release on the sixth page",
			pages: [][]feedEntry{
				webReleases(releasesPerPage), webReleases(releasesPerPage), webReleases(releasesPerPage),
				webReleases(releasesPerPage), webReleases(releasesPerPage), release,
			},
			want: bwpin.ErrNoCLIRelease, requested: []string{"1", "2", "3", "4", "5"},
		},
	} {
		t.Run(walk.name, func(t *testing.T) {
			t.Parallel()

			archive, _ := buildZip(t)
			out := stagePinFile(t)

			handler, requested := recordRequests(releaseHandler(t, pagedFeed(walk.pages...), archive), listingPage)
			cfg := pointAt(handler)
			cfg.Out = out

			if err := bwpin.Run(t.Context(), &cfg); !errors.Is(err, walk.want) {
				t.Fatalf("run = %v, want %v", err, walk.want)
			}

			if got := slices.Sorted(slices.Values(requested())); !slices.Equal(got, walk.requested) {
				t.Fatalf("asked for pages %v, want %v", got, walk.requested)
			}

			if walk.pinned != "" && versionIn(t, out) != walk.pinned {
				t.Fatalf("pinned %q, want %q", versionIn(t, out), walk.pinned)
			}
		})
	}
}

// TestRunSkipsAReleaseYoungerThanTheCutoff is the three-day rule: the newest CLI
// release is a day too young, so the pin moves to the newest one before it,
// and the skip is reported under the release's tag.
func TestRunSkipsAReleaseYoungerThanTheCutoff(t *testing.T) {
	t.Parallel()

	archive, _ := buildZip(t)
	out := stagePinFile(t)

	cfg := serveRelease(t, feed(
		feedEntry{TagName: youngerTag, PublishedAt: new(youngRelease())},
		feedEntry{TagName: newerTag},
		feedEntry{TagName: "cli-v" + pinnedVersion},
	), archive)
	cfg.Out = out
	logs := captureLogs(&cfg)

	if err := bwpin.Run(t.Context(), &cfg); err != nil {
		t.Fatalf("run: %v", err)
	}

	if version := versionIn(t, out); version != newerVersion {
		t.Fatalf("pinned %q, want %q, the newest release before the cutoff", version, newerVersion)
	}

	if !reported(t, logs, slog.LevelInfo, youngerTag) {
		t.Fatalf("no log line names the skipped %s:\n%s", youngerTag, logs.String())
	}
}

// TestRunHoldsAReleaseWithNoPublishDate covers a finished release GitHub
// returns undated. It is never taken, the newest dated one before it is, and
// the hold is reported as a warning under the release's tag.
func TestRunHoldsAReleaseWithNoPublishDate(t *testing.T) {
	t.Parallel()

	archive, _ := buildZip(t)
	out := stagePinFile(t)

	cfg := serveRelease(t, feed(
		feedEntry{TagName: newerTag, undated: true},
		feedEntry{TagName: "cli-v" + olderVersion},
		feedEntry{TagName: "cli-v" + pinnedVersion},
	), archive)
	cfg.Out = out
	logs := captureLogs(&cfg)

	if err := bwpin.Run(t.Context(), &cfg); err != nil {
		t.Fatalf("run: %v", err)
	}

	if version := versionIn(t, out); version != olderVersion {
		t.Fatalf("pinned %q, want %q, the newest release with a publish date", version, olderVersion)
	}

	if !reported(t, logs, slog.LevelWarn, newerTag) {
		t.Fatalf("no log line names the held %s:\n%s", newerTag, logs.String())
	}
}

// TestRunNeverMovesThePinBackwards covers a pin set by hand to a release the
// cutoff does not allow yet. The older release the cutoff allows is not a
// reason to rewrite it.
func TestRunNeverMovesThePinBackwards(t *testing.T) {
	t.Parallel()

	archive, _ := buildZip(t)
	out := stagePinFile(t)
	before := readFile(t, out)

	cfg := serveRelease(t, feed(
		feedEntry{TagName: "cli-v" + pinnedVersion, PublishedAt: new(youngRelease())},
		feedEntry{TagName: "cli-v2026.7.0"},
	), archive)
	cfg.Out = out

	if err := bwpin.Run(t.Context(), &cfg); err != nil {
		t.Fatalf("run: %v", err)
	}

	if after := readFile(t, out); after != before {
		t.Fatalf("a pin newer than the cutoff allows was rewritten:\n%s", after)
	}
}

// TestRunSkipsAReleasePublishedAtTheCutoff covers the boundary: the cutoff
// itself is young, the way every other check in update-deps.sh treats it.
func TestRunSkipsAReleasePublishedAtTheCutoff(t *testing.T) {
	t.Parallel()

	archive, _ := buildZip(t)
	out := stagePinFile(t)

	cfg := serveRelease(t, feed(
		feedEntry{TagName: newerTag, PublishedAt: new(cutoff())},
		feedEntry{TagName: "cli-v" + olderVersion},
	), archive)
	cfg.Out = out

	if err := bwpin.Run(t.Context(), &cfg); err != nil {
		t.Fatalf("run: %v", err)
	}

	if version := versionIn(t, out); version != olderVersion {
		t.Fatalf("pinned %q, want %q: a release at the cutoff is too young", version, olderVersion)
	}
}

// TestRunSkipsAReleaseWhoseArchiveIsNotOldEnough covers an old release with an
// archive uploaded after the cutoff, at the cutoff instant itself, or with no
// upload time at all. Its publish time is old, but the bytes the pin would
// hash are not known to be, so the release before it is pinned and the skip
// is reported.
func TestRunSkipsAReleaseWhoseArchiveIsNotOldEnough(t *testing.T) {
	t.Parallel()

	for _, upload := range []struct {
		updated *time.Time
		name    string
	}{
		{name: "re-uploaded a day after the cutoff", updated: new(youngRelease())},
		{name: "uploaded at the cutoff instant", updated: new(cutoff())},
		{name: "no upload time"},
	} {
		t.Run(upload.name, func(t *testing.T) {
			t.Parallel()

			archive, _ := buildZip(t)
			out := stagePinFile(t)

			assets := archives(newerVersion, oldRelease())
			assets[0].UpdatedAt = upload.updated

			cfg := serveRelease(t, feed(
				feedEntry{TagName: newerTag, Assets: assets},
				feedEntry{TagName: "cli-v" + olderVersion},
			), archive)
			cfg.Out = out
			logs := captureLogs(&cfg)

			if err := bwpin.Run(t.Context(), &cfg); err != nil {
				t.Fatalf("run: %v", err)
			}

			if version := versionIn(t, out); version != olderVersion {
				t.Fatalf("pinned %q, want %q: the archive is not older than the cutoff", version, olderVersion)
			}

			if !reported(t, logs, slog.LevelInfo, newerTag) {
				t.Fatalf("no log line names the skipped %s:\n%s", newerTag, logs.String())
			}
		})
	}
}

// TestRunSkipsAReleaseMissingAnArchive covers a release that no longer carries
// an archive under the name the pin downloads, which would fail the download
// part way through the bump. The skip is reported under the release's tag.
func TestRunSkipsAReleaseMissingAnArchive(t *testing.T) {
	t.Parallel()

	archive, _ := buildZip(t)
	out := stagePinFile(t)

	cfg := serveRelease(t, feed(
		feedEntry{TagName: newerTag, Assets: archives(newerVersion, oldRelease())[:1]},
		feedEntry{TagName: "cli-v" + olderVersion},
	), archive)
	cfg.Out = out
	logs := captureLogs(&cfg)

	if err := bwpin.Run(t.Context(), &cfg); err != nil {
		t.Fatalf("run: %v", err)
	}

	if version := versionIn(t, out); version != olderVersion {
		t.Fatalf("pinned %q, want %q: a release missing an archive cannot be pinned", version, olderVersion)
	}

	if !reported(t, logs, slog.LevelInfo, newerTag) {
		t.Fatalf("no log line names the skipped %s:\n%s", newerTag, logs.String())
	}
}

// TestRunPinsTheBitBuildWhenTheReleaseHasIt covers the 2026.11.0 rename: the
// release carries bw-bit-, bw-, and bw-oss- archives, and the pin takes the
// bw-bit- build Bitwarden's own download link serves, records its names, and
// hashes those files, in whichever order it fetches them.
func TestRunPinsTheBitBuildWhenTheReleaseHasIt(t *testing.T) {
	t.Parallel()

	archive, _ := buildZip(t)
	out := stagePinFile(t)

	handler, downloaded := recordRequests(releaseHandler(t, feed(
		feedEntry{TagName: newerTag, Assets: named(oldRelease(),
			"bw-oss-linux-"+newerVersion+".zip", "bw-linux-"+newerVersion+".zip", "bw-bit-linux-"+newerVersion+".zip",
			"bw-oss-macos-"+newerVersion+".zip", "bw-macos-"+newerVersion+".zip", "bw-bit-macos-"+newerVersion+".zip")},
	), archive), downloadPath)
	cfg := pointAt(handler)
	cfg.Out = out

	if err := bwpin.Run(t.Context(), &cfg); err != nil {
		t.Fatalf("run: %v", err)
	}

	rendered := readFile(t, out)
	for _, want := range []string{`"bw-bit-linux-` + newerVersion + `.zip"`, `"bw-bit-macos-` + newerVersion + `.zip"`} {
		if !strings.Contains(rendered, want) {
			t.Fatalf("the pin does not record %s:\n%s", want, rendered)
		}
	}

	want := []string{
		downloadPrefix + newerTag + "/bw-bit-linux-" + newerVersion + ".zip",
		downloadPrefix + newerTag + "/bw-bit-macos-" + newerVersion + ".zip",
	}
	if got := slices.Sorted(slices.Values(downloaded())); !slices.Equal(got, want) {
		t.Fatalf("downloaded %v, want %v in any order", got, want)
	}
}

// TestRunRefusesAnArchiveReplacedWhileItWasHashed covers an archive swapped
// between the listing and the download. The record read after hashing gives it
// a new ID or upload time, so the run fails and writes no pin.
func TestRunRefusesAnArchiveReplacedWhileItWasHashed(t *testing.T) {
	t.Parallel()

	for _, replaced := range []struct {
		change func(*feedAsset)
		name   string
	}{
		{name: "new asset id", change: func(asset *feedAsset) { asset.ID = 99 }},
		{name: "new upload time", change: func(asset *feedAsset) { asset.UpdatedAt = new(youngRelease()) }},
	} {
		t.Run(replaced.name, func(t *testing.T) {
			t.Parallel()

			archive, _ := buildZip(t)
			out := stagePinFile(t)
			before := readFile(t, out)

			listed := feedEntry{TagName: newerTag}
			pages := feed(listed)

			later := feedEntry{TagName: listed.TagName, PublishedAt: new(oldRelease()), Assets: archives(newerVersion, oldRelease())}
			replaced.change(&later.Assets[0])

			inner := releaseHandler(t, pages, archive)
			cfg := pointAt(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
				if request.URL.Path == releaseRecordPrefix+listed.TagName {
					if _, err := writer.Write([]byte(encode(later))); err != nil {
						t.Errorf("record handler: write: %v", err)
					}

					return
				}

				inner.ServeHTTP(writer, request)
			}))
			cfg.Out = out

			if err := bwpin.Run(t.Context(), &cfg); !errors.Is(err, bwpin.ErrArchiveChanged) {
				t.Fatalf("run = %v, want ErrArchiveChanged", err)
			}

			if after := readFile(t, out); after != before {
				t.Fatalf("a refused bump rewrote the pin:\n%s", after)
			}
		})
	}
}

// TestRunPinsTheOlderNamesOfAnEarlierRelease covers a release from before the
// rename, whose archives are named bw-<platform>-<version>.zip.
func TestRunPinsTheOlderNamesOfAnEarlierRelease(t *testing.T) {
	t.Parallel()

	archive, _ := buildZip(t)
	out := stagePinFile(t)

	cfg := serveRelease(t, feed(feedEntry{TagName: newerTag}), archive)
	cfg.Out = out

	if err := bwpin.Run(t.Context(), &cfg); err != nil {
		t.Fatalf("run: %v", err)
	}

	rendered := readFile(t, out)
	for _, want := range []string{`"bw-linux-` + newerVersion + `.zip"`, `"bw-macos-` + newerVersion + `.zip"`} {
		if !strings.Contains(rendered, want) {
			t.Fatalf("the pin does not record %s:\n%s", want, rendered)
		}
	}
}

// TestRunSkipsAReleaseWithOnlyTheOSSBuild covers a release that carries no
// bw-bit- or bw- archive. The bw-oss- build is never taken, so the release
// before it is pinned.
func TestRunSkipsAReleaseWithOnlyTheOSSBuild(t *testing.T) {
	t.Parallel()

	archive, _ := buildZip(t)
	out := stagePinFile(t)

	cfg := serveRelease(t, feed(
		feedEntry{TagName: newerTag, Assets: named(oldRelease(),
			"bw-oss-linux-"+newerVersion+".zip", "bw-oss-macos-"+newerVersion+".zip")},
		feedEntry{TagName: "cli-v" + olderVersion},
	), archive)
	cfg.Out = out

	if err := bwpin.Run(t.Context(), &cfg); err != nil {
		t.Fatalf("run: %v", err)
	}

	if version := versionIn(t, out); version != olderVersion {
		t.Fatalf("pinned %q, want %q: a release with only bw-oss- archives is skipped", version, olderVersion)
	}

	if rendered := readFile(t, out); strings.Contains(rendered, "bw-oss-") {
		t.Fatalf("the pin records a bw-oss- archive:\n%s", rendered)
	}
}

// TestRunAndNextStopOnAPinFileWithNoVersionLine covers a generated file
// someone edited by hand. Without a bwVersion line there is no pin to compare
// the feed against, so neither a run nor a dry run guesses one, and the file
// keeps its bytes.
func TestRunAndNextStopOnAPinFileWithNoVersionLine(t *testing.T) {
	t.Parallel()

	archive, _ := buildZip(t)
	out := filepath.Join(t.TempDir(), "bwpin_gen.go")

	const edited = "package cli\n\nconst bwLinuxArchive = \"bw-linux-2026.8.0.zip\"\n"
	if err := os.WriteFile(out, []byte(edited), 0o600); err != nil {
		t.Fatalf("stage an edited pin file: %v", err)
	}

	cfg := serveRelease(t, feed(feedEntry{TagName: newerTag}), archive)
	cfg.Out = out

	if err := bwpin.Run(t.Context(), &cfg); !errors.Is(err, bwpin.ErrNoVersionLine) {
		t.Fatalf("run = %v, want ErrNoVersionLine", err)
	}

	if _, found, err := bwpin.Next(t.Context(), &cfg); found || !errors.Is(err, bwpin.ErrNoVersionLine) {
		t.Fatalf("next = %t, %v, want no move and ErrNoVersionLine", found, err)
	}

	if after := readFile(t, out); after != edited {
		t.Fatalf("an edited pin file was rewritten:\n%s", after)
	}
}

// TestCurrentVersionReadsThePinOnDisk covers what a run compares the feed
// against: the version a pin file carries, an empty version for a file that
// is not there yet, and a failure for a file with no version line or one that
// cannot be read.
func TestCurrentVersionReadsThePinOnDisk(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()

	unversioned := filepath.Join(dir, "unversioned.go")
	if err := os.WriteFile(unversioned, []byte("package cli\n"), 0o600); err != nil {
		t.Fatalf("stage a file with no version line: %v", err)
	}

	for _, pin := range []struct {
		want    error
		name    string
		path    string
		version string
	}{
		{name: "a pin file", path: stagePinFile(t), version: pinnedVersion},
		{name: "no pin file yet", path: filepath.Join(dir, "missing.go")},
		{name: "a file with no version line", path: unversioned, want: bwpin.ErrNoVersionLine},
		{name: "a directory where the file should be", path: dir, want: rootfile.ErrNotRegular},
	} {
		t.Run(pin.name, func(t *testing.T) {
			t.Parallel()

			version, err := bwpin.CurrentVersion(pin.path)
			if version != pin.version || !errors.Is(err, pin.want) {
				t.Fatalf("CurrentVersion = %q, %v, want %q, %v", version, err, pin.version, pin.want)
			}
		})
	}
}

// TestCurrentVersionRefusesALinkThatLeadsOutOfItsDirectory covers a pin file
// that is a link to a pin elsewhere. Run would replace the link rather than
// write through it, so the read refuses it instead of reporting the version
// the other file holds.
func TestCurrentVersionRefusesALinkThatLeadsOutOfItsDirectory(t *testing.T) {
	t.Parallel()

	link := filepath.Join(t.TempDir(), "bw_pin.go")
	symlinktest.Link(t, stagePinFile(t), link)

	version, err := bwpin.CurrentVersion(link)
	if version != "" || !errors.Is(err, rootfile.ErrEscapes) {
		t.Fatalf("CurrentVersion = %q, %v, want no version and rootfile.ErrEscapes", version, err)
	}
}

// TestNextDoesNotReportAReleaseItCannotPin is the dry run's side of the same
// rule: the only newer release lacks its macos archive, so there is no move
// to report.
func TestNextDoesNotReportAReleaseItCannotPin(t *testing.T) {
	t.Parallel()

	archive, _ := buildZip(t)
	out := stagePinFile(t)

	cfg := serveRelease(t, feed(
		feedEntry{TagName: newerTag, Assets: archives(newerVersion, oldRelease())[:1]},
		feedEntry{TagName: "cli-v" + pinnedVersion},
	), archive)
	cfg.Out = out

	bump, found, err := bwpin.Next(t.Context(), &cfg)
	if err != nil {
		t.Fatalf("next: %v", err)
	}

	if found {
		t.Fatalf("next = %+v, want no move to a release missing an archive", bump)
	}
}

// TestNextReportsTheMoveWithoutDownloading is what the dry run prints: the
// pinned and next versions with the next one's publish date, and no archive
// fetched to learn them.
func TestNextReportsTheMoveWithoutDownloading(t *testing.T) {
	t.Parallel()

	archive, _ := buildZip(t)
	out := stagePinFile(t)

	var downloads atomic.Int64

	cfg := serveRelease(t, feed(feedEntry{TagName: newerTag}), archive)
	cfg.Out = out
	cfg.Client = countingClient(cfg.Client, &downloads)

	bump, found, err := bwpin.Next(t.Context(), &cfg)
	if err != nil {
		t.Fatalf("next: %v", err)
	}

	want := bwpin.Bump{From: pinnedVersion, To: newerVersion, Published: oldRelease()}
	if !found || bump != want {
		t.Fatalf("next = %+v, %t, want %+v, true", bump, found, want)
	}

	if hits := downloads.Load(); hits != 0 {
		t.Fatalf("next fetched %d assets, want none", hits)
	}
}

// TestTheTokenReachesOnlyTheReleaseListing covers GH_TOKEN. The listing needs
// it, and an asset host has no business receiving it.
func TestTheTokenReachesOnlyTheReleaseListing(t *testing.T) {
	t.Parallel()

	archive, _ := buildZip(t)
	out := stagePinFile(t)

	var (
		mutex sync.Mutex
		sent  = map[string]string{}
	)

	inner := releaseHandler(t, feed(feedEntry{TagName: newerTag}), archive)
	cfg := pointAt(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		mutex.Lock()
		sent[request.URL.Path] = request.Header.Get("Authorization")
		mutex.Unlock()

		inner.ServeHTTP(writer, request)
	}))
	cfg.Out = out
	cfg.Token = apiToken

	if err := bwpin.Run(t.Context(), &cfg); err != nil {
		t.Fatalf("run: %v", err)
	}

	mutex.Lock()
	defer mutex.Unlock()

	for path, header := range sent {
		want := bearerHeader
		if strings.HasPrefix(path, downloadPrefix) {
			want = ""
		}

		if header != want {
			t.Errorf("%s carried Authorization %q, want %q", path, header, want)
		}
	}
}

// TestRunReportsAFeedWithNoCLIRelease covers the tag pattern moving: a feed of
// other clients' releases, or an empty one, has no CLI release at all. Hashing
// whatever is newest in that case would pin a desktop or web build, so a run
// and a dry run both fail and the pin keeps its bytes.
func TestRunReportsAFeedWithNoCLIRelease(t *testing.T) {
	t.Parallel()

	for _, empty := range []struct {
		refresh func(context.Context, *bwpin.Config) error
		pages   map[string]string
		name    string
	}{
		{name: "another client's release, for a run", refresh: bwpin.Run, pages: feed(feedEntry{TagName: webReleaseTag})},
		{name: "another client's release, for a dry run", refresh: nextError, pages: feed(feedEntry{TagName: webReleaseTag})},
		{name: "an empty feed, for a run", refresh: bwpin.Run, pages: feed()},
		{name: "an empty feed, for a dry run", refresh: nextError, pages: feed()},
	} {
		t.Run(empty.name, func(t *testing.T) {
			t.Parallel()

			archive, _ := buildZip(t)
			out := stagePinFile(t)
			before := readFile(t, out)

			cfg := serveRelease(t, empty.pages, archive)
			cfg.Out = out

			if err := empty.refresh(t.Context(), &cfg); !errors.Is(err, bwpin.ErrNoCLIRelease) {
				t.Fatalf("refresh over a feed with no CLI release = %v, want ErrNoCLIRelease", err)
			}

			if after := readFile(t, out); after != before {
				t.Fatalf("a feed with no CLI release rewrote the pin:\n%s", after)
			}
		})
	}
}

// TestRunAndNextMoveNothingWhenEveryCLIReleaseIsTooYoung covers a feed whose
// CLI releases are all at or after the cutoff. That is the same as a pin that
// is already the newest release the cutoff allows, not a failure: a dry run
// reports no move, a run downloads nothing, and the pin keeps its bytes.
func TestRunAndNextMoveNothingWhenEveryCLIReleaseIsTooYoung(t *testing.T) {
	t.Parallel()

	for _, young := range []struct {
		name     string
		releases []feedEntry
	}{
		{
			name: "two releases a day after the cutoff",
			releases: []feedEntry{
				{TagName: youngerTag, PublishedAt: new(youngRelease())}, {TagName: newerTag, PublishedAt: new(youngRelease())},
			},
		},
		{name: "one release at the cutoff instant", releases: []feedEntry{{TagName: newerTag, PublishedAt: new(cutoff())}}},
	} {
		t.Run(young.name, func(t *testing.T) {
			t.Parallel()

			archive, _ := buildZip(t)
			out := stagePinFile(t)
			before := readFile(t, out)

			var downloads atomic.Int64

			cfg := serveRelease(t, feed(young.releases...), archive)
			cfg.Out = out
			cfg.Client = countingClient(cfg.Client, &downloads)

			bump, found, err := bwpin.Next(t.Context(), &cfg)
			if err != nil || found || bump != (bwpin.Bump{From: pinnedVersion}) {
				t.Fatalf("next = %+v, %t, %v, want no move from %s and no error", bump, found, err, pinnedVersion)
			}

			if err := bwpin.Run(t.Context(), &cfg); err != nil {
				t.Fatalf("run: %v", err)
			}

			if after := readFile(t, out); after != before {
				t.Fatalf("a feed of releases too young rewrote the pin:\n%s", after)
			}

			if hits := downloads.Load(); hits != 0 {
				t.Fatalf("a feed of releases too young fetched %d assets, want none", hits)
			}
		})
	}
}

// TestRunWritesNoPinFileWhenEveryCLIReleaseIsTooYoung covers the first run in
// a tree whose feed has only releases too young to take. Nothing is
// downloaded and no pin file is written, rather than one naming no version.
func TestRunWritesNoPinFileWhenEveryCLIReleaseIsTooYoung(t *testing.T) {
	t.Parallel()

	archive, _ := buildZip(t)
	out := filepath.Join(t.TempDir(), "bwpin_gen.go")

	var downloads atomic.Int64

	cfg := serveRelease(t, feed(feedEntry{TagName: newerTag, PublishedAt: new(youngRelease())}), archive)
	cfg.Out = out
	cfg.Client = countingClient(cfg.Client, &downloads)

	if err := bwpin.Run(t.Context(), &cfg); err != nil {
		t.Fatalf("run: %v", err)
	}

	if _, err := os.Stat(out); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("stat %s = %v, want no pin file written", out, err)
	}

	if hits := downloads.Load(); hits != 0 {
		t.Fatalf("a feed of releases too young fetched %d assets, want none", hits)
	}
}

// TestRunTakesTheOneOldReleaseAmongYoungOnes covers a feed where a single CLI
// release is older than the cutoff and every other one, newer and older in
// version, is too young. That one is pinned, so the young ones neither block
// the move nor stand in for it.
func TestRunTakesTheOneOldReleaseAmongYoungOnes(t *testing.T) {
	t.Parallel()

	archive, _ := buildZip(t)
	out := stagePinFile(t)

	cfg := serveRelease(t, feed(
		feedEntry{TagName: "cli-v2026.12.0", PublishedAt: new(youngRelease())},
		feedEntry{TagName: newerTag},
		feedEntry{TagName: youngerTag, PublishedAt: new(cutoff())},
		feedEntry{TagName: "cli-v" + olderVersion, PublishedAt: new(youngRelease())},
	), archive)
	cfg.Out = out

	if err := bwpin.Run(t.Context(), &cfg); err != nil {
		t.Fatalf("run: %v", err)
	}

	if version := versionIn(t, out); version != newerVersion {
		t.Fatalf("pinned %q, want %q, the one release older than the cutoff", version, newerVersion)
	}
}

// feedEntry is one release in the wire shape the GitHub API renders, spelled
// out here so a case serves what the tool has to read. undated leaves
// published_at null; otherwise an entry with no date is published at
// oldRelease. One with no assets of its own carries both CLI archives,
// uploaded at oldRelease.
type feedEntry struct {
	PublishedAt *time.Time  `json:"published_at"`
	TagName     string      `json:"tag_name"`
	Assets      []feedAsset `json:"assets"`
	Draft       bool        `json:"draft"`
	Prerelease  bool        `json:"prerelease"`
	undated     bool
}

// feedAsset is one release asset as the GitHub API renders it.
type feedAsset struct {
	UpdatedAt *time.Time `json:"updated_at"`
	Name      string     `json:"name"`
	ID        int64      `json:"id"`
}

// feed renders one page of the release list, and an empty second page, the way
// the API answers when there is nothing more.
func feed(releases ...feedEntry) map[string]string {
	return pagedFeed(releases)
}

// pagedFeed renders the release list one page per argument, numbered from 1,
// and an empty page after the last. Each entry takes the defaults feedEntry
// describes.
func pagedFeed(pages ...[]feedEntry) map[string]string {
	rendered := make(map[string]string, len(pages)+1)

	for index, releases := range pages {
		rendered[strconv.Itoa(index+1)] = encode(withDefaults(releases))
	}

	rendered[strconv.Itoa(len(pages)+1)] = emptyPage

	return rendered
}

// withDefaults gives each release with no date of its own the old publish
// time, and each with no assets both CLI archives. An empty page stays an
// empty list rather than null.
func withDefaults(releases []feedEntry) []feedEntry {
	filled := make([]feedEntry, 0, len(releases))

	for _, entry := range releases {
		if entry.PublishedAt == nil && !entry.undated {
			entry.PublishedAt = new(oldRelease())
		}

		if entry.Assets == nil {
			entry.Assets = archives(strings.TrimPrefix(entry.TagName, "cli-v"), oldRelease())
		}

		filled = append(filled, entry)
	}

	return filled
}

// webReleases lists count releases of the web vault, which share the feed
// with the CLI and which the CLI tag pattern skips.
func webReleases(count int) []feedEntry {
	releases := make([]feedEntry, 0, count)
	for index := range count {
		releases = append(releases, feedEntry{TagName: "web-v2027.1." + strconv.Itoa(index)})
	}

	return releases
}

// archives lists the linux and macos CLI archives of one version under the
// names releases before 2026.11.0 used, both uploaded at the given time.
func archives(version string, uploaded time.Time) []feedAsset {
	return named(uploaded, "bw-linux-"+version+".zip", "bw-macos-"+version+".zip")
}

// named lists release assets by name, all uploaded at the given time, with IDs
// in the order given.
func named(uploaded time.Time, names ...string) []feedAsset {
	assets := make([]feedAsset, 0, len(names))
	for index, name := range names {
		assets = append(assets, feedAsset{Name: name, UpdatedAt: new(uploaded), ID: int64(index + 1)})
	}

	return assets
}

// recordRequests wraps a release handler and keeps, in order, what key returns
// for each request it does not return "" for, so a case can tell what the run
// asked for.
func recordRequests(inner http.Handler, key func(*http.Request) string) (http.Handler, func() []string) {
	var (
		mutex sync.Mutex
		kept  []string
	)

	handler := http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		if value := key(request); value != "" {
			mutex.Lock()

			kept = append(kept, value)

			mutex.Unlock()
		}

		inner.ServeHTTP(writer, request)
	})

	return handler, func() []string {
		mutex.Lock()
		defer mutex.Unlock()

		return slices.Clone(kept)
	}
}

// downloadPath keys an archive request by its path.
func downloadPath(request *http.Request) string {
	if strings.HasPrefix(request.URL.Path, downloadPrefix) {
		return request.URL.Path
	}

	return ""
}

// listingPage keys a release listing request by the page it asks for.
func listingPage(request *http.Request) string {
	if request.URL.Path == releasesPath {
		return request.URL.Query().Get("page")
	}

	return ""
}

// encode renders a fixture through encoding/json rather than by concatenation.
func encode(value any) string {
	raw, err := json.Marshal(value)
	if err != nil {
		return emptyPage
	}

	return string(raw)
}

// serveRelease stands the feed and both platform assets up on one loopback
// server and returns a bwpin.Config pointed at it. The tool refuses anything but
// https, so the URLs keep that scheme and the client dials the listener.
func serveRelease(t *testing.T, pages map[string]string, archive []byte) bwpin.Config {
	t.Helper()

	return pointAt(releaseHandler(t, pages, archive))
}

// serveDowngrade answers the feed normally and sends every asset request to a
// plaintext URL, which is the hop the redirect guard has to stop.
func serveDowngrade(t *testing.T, pages map[string]string) bwpin.Config {
	t.Helper()

	return pointAt(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		if strings.HasPrefix(request.URL.Path, downloadPrefix) {
			http.Redirect(writer, request, plaintextAsset, http.StatusFound)

			return
		}

		feedHandler(t, pages).ServeHTTP(writer, request)
	}))
}

// pointAt returns a bwpin.Config whose client answers from handler in this
// process. The tool refuses anything but https, and the fixture transport
// serves the handler whatever the URL says, so the scheme check still sees
// https.
func pointAt(handler http.Handler) bwpin.Config {
	return bwpin.Config{
		Cutoff:   cutoff(),
		Client:   nettest.Client(handler),
		Logger:   slog.New(slog.DiscardHandler),
		API:      "https://bwpin.test",
		Download: "https://bwpin.test/download",
	}
}

// releaseHandler answers the two endpoints the tool drives: the paged release
// list, and the asset for either platform.
func releaseHandler(t *testing.T, pages map[string]string, archive []byte) http.Handler {
	t.Helper()

	return http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		if !strings.HasPrefix(request.URL.Path, downloadPrefix) {
			feedHandler(t, pages).ServeHTTP(writer, request)

			return
		}

		if _, err := writer.Write(archive); err != nil {
			t.Errorf("release handler: write archive: %v", err)
		}
	})
}

// feedHandler answers one page of the release list, and an empty body for a
// page the case did not stage.
func feedHandler(t *testing.T, pages map[string]string) http.Handler {
	t.Helper()

	return http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		if tag, isRecord := strings.CutPrefix(request.URL.Path, releaseRecordPrefix); isRecord {
			serveRecord(t, writer, pages, tag)

			return
		}

		body, served := pages[request.URL.Query().Get("page")]
		if !served {
			body = emptyPage
		}

		writer.Header().Set("Content-Type", "application/json")

		if _, err := writer.Write([]byte(body)); err != nil {
			t.Errorf("feed handler: write page: %v", err)
		}
	})
}

// releaseRecordPrefix is the path the API serves one release record under,
// which the tool reads again after hashing the archives.
const releaseRecordPrefix = releasesPath + "/tags/"

// serveRecord answers the release record for one tag out of whichever feed
// page lists it, the way the API serves it, and a 404 for a tag no page has.
func serveRecord(t *testing.T, writer http.ResponseWriter, pages map[string]string, tag string) {
	t.Helper()

	record, found := findRecord(t, pages, tag)
	if !found {
		http.Error(writer, "no such release", http.StatusNotFound)

		return
	}

	writer.Header().Set("Content-Type", "application/json")

	if _, err := writer.Write([]byte(encode(record))); err != nil {
		t.Errorf("feed handler: write a release record: %v", err)
	}
}

// findRecord looks a tag up across every staged feed page.
func findRecord(t *testing.T, pages map[string]string, tag string) (map[string]any, bool) {
	t.Helper()

	for page, body := range pages {
		var releases []map[string]any
		if err := json.Unmarshal([]byte(body), &releases); err != nil {
			t.Errorf("feed handler: parse page %s: %v", page, err)

			continue
		}

		if index := slices.IndexFunc(releases, func(entry map[string]any) bool { return entry["tag_name"] == tag }); index >= 0 {
			return releases[index], true
		}
	}

	return nil, false
}

// countingClient wraps a client and counts asset fetches, which is how a case
// proves an unchanged pin downloaded nothing.
func countingClient(inner *http.Client, hits *atomic.Int64) *http.Client {
	return &http.Client{Transport: &countingTransport{inner: inner.Transport, hits: hits}}
}

// countingTransport counts requests for a release asset and passes everything
// through.
type countingTransport struct {
	inner http.RoundTripper
	hits  *atomic.Int64
}

func (t *countingTransport) RoundTrip(request *http.Request) (*http.Response, error) {
	if strings.HasPrefix(request.URL.Path, downloadPrefix) {
		t.hits.Add(1)
	}

	return t.inner.RoundTrip(request)
}

// nextError runs a dry run and keeps only its error, so a table can drive Run
// and Next alike.
func nextError(ctx context.Context, cfg *bwpin.Config) error {
	_, _, err := bwpin.Next(ctx, cfg)

	return err
}

// roundTripFunc lets a case put a function where a transport goes.
type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(request *http.Request) (*http.Response, error) {
	return f(request)
}

// zipEntry is one file a fixture archive holds. A zero mode is a plain file.
type zipEntry struct {
	name string
	body string
	mode fs.FileMode
}

// buildZip renders the archive a release normally carries, one bw entry, and
// returns its bytes with their digest, so a case can serve a body whose
// checksum it knows.
func buildZip(t *testing.T) ([]byte, string) {
	t.Helper()

	return zipOf(t, zipEntry{name: entryName, body: binaryBody})
}

// zipOf renders an archive holding entries in order, and returns its bytes
// with their digest.
func zipOf(t *testing.T, entries ...zipEntry) ([]byte, string) {
	t.Helper()

	var body bytes.Buffer

	archive := zip.NewWriter(&body)

	for _, entry := range entries {
		header := &zip.FileHeader{Name: entry.name, Method: zip.Deflate}
		if entry.mode != 0 {
			header.SetMode(entry.mode)
		}

		file, err := archive.CreateHeader(header)
		if err != nil {
			t.Fatalf("add %s to the archive: %v", entry.name, err)
		}

		if _, err := file.Write([]byte(entry.body)); err != nil {
			t.Fatalf("write %s into the archive: %v", entry.name, err)
		}
	}

	if err := archive.Close(); err != nil {
		t.Fatalf("close the archive: %v", err)
	}

	return body.Bytes(), digestOf(body.String())
}

// digestOf hashes one string the way the tool hashes bytes.
func digestOf(content string) string {
	sum := sha256.Sum256([]byte(content))

	return hex.EncodeToString(sum[:])
}

// stagePinFile writes a generated file at the version every case starts from,
// so the run has a pin to read before it decides anything. It is a literal
// rather than a render, so a case that asserts on the rewritten file is not
// comparing the renderer against itself.
func stagePinFile(t *testing.T) string {
	t.Helper()

	path := filepath.Join(t.TempDir(), "bwpin_gen.go")

	body := "// Code generated by tools/bwpin. DO NOT EDIT.\n\n" +
		"package cli\n\nconst (\n" +
		"\tbwVersion = \"" + pinnedVersion + "\"\n\n" +
		"\tbwLinuxArchiveSHA256 = \"" + digestOf("linux-archive") + "\"\n" +
		"\tbwLinuxBinarySHA256  = \"" + digestOf("linux-binary") + "\"\n\n" +
		"\tbwMacOSArchiveSHA256 = \"" + digestOf("macos-archive") + "\"\n" +
		"\tbwMacOSBinarySHA256  = \"" + digestOf("macos-binary") + "\"\n)\n"

	if err := os.WriteFile(path, []byte(body), pinFilePerm); err != nil {
		t.Fatalf("stage a pin file: %v", err)
	}

	return path
}

// pinFilePerm is the mode the staged fixture carries. It differs from
// generatedPerm, so a rewrite case shows the run sets the mode rather than
// keeping the one the file arrived with.
const pinFilePerm = 0o600

// versionIn reads the version the file on disk pins, through the same reader
// the tool uses to decide whether there is anything to do.
func versionIn(t *testing.T, path string) string {
	t.Helper()

	version, err := bwpin.CurrentVersion(path)
	if err != nil {
		t.Fatalf("read the pinned version: %v", err)
	}

	return version
}

// pinnedConstants parses the generated file as Go and returns each string
// constant it declares by name, which is what internal/cli compiles in.
func pinnedConstants(t *testing.T, path string) map[string]string {
	t.Helper()

	file, err := parser.ParseFile(token.NewFileSet(), path, nil, 0)
	if err != nil {
		t.Fatalf("parse the generated pin as Go: %v", err)
	}

	constants := map[string]string{}

	ast.Inspect(file, func(node ast.Node) bool {
		spec, isValue := node.(*ast.ValueSpec)
		if !isValue {
			return true
		}

		for index, name := range spec.Names {
			literal, isLiteral := spec.Values[min(index, len(spec.Values)-1)].(*ast.BasicLit)
			if !isLiteral || literal.Kind != token.STRING {
				continue
			}

			value, err := strconv.Unquote(literal.Value)
			if err != nil {
				t.Fatalf("unquote %s: %v", name.Name, err)
			}

			constants[name.Name] = value
		}

		return false
	})

	return constants
}

// modeOf reads the permission bits of a file the run wrote.
func modeOf(t *testing.T, path string) fs.FileMode {
	t.Helper()

	info, err := os.Stat(path)
	if err != nil {
		t.Fatalf("stat %s: %v", path, err)
	}

	return info.Mode().Perm()
}

// readFile reads a fixture the test wrote.
func readFile(t *testing.T, path string) string {
	t.Helper()

	body, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}

	return string(body)
}

// captureLogs sends cfg's log lines to a buffer the case reads back. The
// logger keeps Info and above, the lines tools/bwpin shows on stderr.
func captureLogs(cfg *bwpin.Config) *bytes.Buffer {
	var logs bytes.Buffer

	cfg.Logger = slog.New(slog.NewJSONHandler(&logs, nil))

	return &logs
}

// reported reports whether a line logged at least at level carries every one
// of values as an attribute, which is how a case tells that a hold or a skip
// was shown, and what it named, without matching the sentence.
func reported(t *testing.T, logs *bytes.Buffer, least slog.Level, values ...string) bool {
	t.Helper()

	for line := range strings.Lines(logs.String()) {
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
