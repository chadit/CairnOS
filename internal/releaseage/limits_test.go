package releaseage_test

import (
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/chadit/CairnOS/internal/nettest"
	"github.com/chadit/CairnOS/internal/releaseage"
)

// requestLimit is the request limit the silent-server cases set: far below
// the fixture client's own timeout, so a fetch that ends near it ended at the
// Config's limit and nowhere else.
const requestLimit = 200 * time.Millisecond

// silentServerBound is the longest a silent-server case may take, well under
// the fixture client's 30 seconds.
const silentServerBound = 5 * time.Second

// The fixed keys a progress line counts under.
const (
	checkedKey = "checked"
	totalKey   = "total"
	pagesKey   = "pages"
)

// TestFetchStopsAtTheRequestLimitOnAServerThatNeverAnswers covers a source that
// accepts the request and never answers it: the fetch ends at the request
// limit, and the error is a timeout that names the host it waited on.
func TestFetchStopsAtTheRequestLimitOnAServerThatNeverAnswers(t *testing.T) {
	t.Parallel()

	cases := []struct {
		run  func(*testing.T, *releaseage.Config) error
		name string
		host string
	}{
		{
			name: "the module proxy", host: "proxy.invalid",
			run: func(t *testing.T, cfg *releaseage.Config) error {
				t.Helper()

				_, err := releaseage.Plan(t.Context(), cfg, strings.NewReader(""), goLine)

				return err
			},
		},
		{
			name: "the npm registry", host: "registry.invalid",
			run: func(t *testing.T, cfg *releaseage.Config) error {
				t.Helper()

				_, err := releaseage.NPM(t.Context(), cfg, strings.NewReader(`{"dependencies": {"left": "1.0.0"}}`))

				return err
			},
		},
	}

	for _, row := range cases {
		t.Run(row.name, func(t *testing.T) {
			t.Parallel()

			server := nettest.NewServer(t, http.HandlerFunc(func(_ http.ResponseWriter, request *http.Request) {
				select {
				case <-request.Context().Done():
				case <-t.Context().Done():
				}
			}))

			cfg := &releaseage.Config{
				Cutoff:         cutoff(),
				Client:         server.Client(),
				Logger:         slog.New(slog.DiscardHandler),
				Proxy:          "http://" + row.host,
				Registry:       "http://" + row.host,
				RequestTimeout: requestLimit,
			}

			started := time.Now()
			err := row.run(t, cfg)
			took := time.Since(started)

			if !timedOutOn(err, row.host) {
				t.Fatalf("the error %v is not a timeout naming %s", err, row.host)
			}

			if took < requestLimit || took > silentServerBound {
				t.Fatalf("the fetch ended after %s, want the %s limit", took, requestLimit)
			}
		})
	}
}

// TestPlanLogsHowFarItHasRead covers the progress lines of the two long reads
// a plan makes: the module count once every module is checked, and the index
// page count.
func TestPlanLogsHowFarItHasRead(t *testing.T) {
	t.Parallel()

	source := newSource()
	source.info(tagged, tagV110, oldTime())
	source.info(raised, tagV110, oldTime())

	plan(t, source,
		listed{Path: tagged, Version: tagV100, Versions: []string{tagV100, tagV110}, Update: &upgrade{Version: tagV110}},
		listed{Path: raised, Version: tagV100, Versions: []string{tagV100, tagV110}, Update: &upgrade{Version: tagV110}},
	)

	// The toolchain walk is checked alongside the two modules.
	if !source.counted(t, map[string]float64{checkedKey: 3, totalKey: 3}) {
		t.Fatalf("no progress line counts 3 of 3 modules checked:\n%s", source.logs.String())
	}

	if !source.counted(t, map[string]float64{pagesKey: 1}) {
		t.Fatalf("no progress line counts the index pages read:\n%s", source.logs.String())
	}
}

// TestNPMLogsHowManyPackagesItHasChecked covers the npm progress line, which
// counts the packages read out of all package.json pins.
func TestNPMLogsHowManyPackagesItHasChecked(t *testing.T) {
	t.Parallel()

	source := newSource()
	source.packages[leftPackage] = packageDocument(t, release100, map[string]time.Time{release100: oldTime()})
	source.packages[rightPackage] = packageDocument(t, release200, map[string]time.Time{release200: oldTime()})

	npm(t, source, `{"dependencies": {"left": "1.0.0"}, "devDependencies": {"@scope/right": "2.0.0"}}`)

	if !source.counted(t, map[string]float64{checkedKey: 2, totalKey: 2}) {
		t.Fatalf("no progress line counts 2 of 2 packages checked:\n%s", source.logs.String())
	}
}

// counted reports whether an info line carries each named number, which is
// how a case finds a progress line by its fixed keys without matching the
// sentence.
func (s *source) counted(t *testing.T, want map[string]float64) bool {
	t.Helper()

	for line := range strings.Lines(s.logs.String()) {
		var record map[string]any
		if err := json.Unmarshal([]byte(line), &record); err != nil {
			t.Fatalf("parse the log line %q: %v", line, err)
		}

		if record[slog.LevelKey] == slog.LevelInfo.String() && holdsNumbers(record, want) {
			return true
		}
	}

	return false
}

// holdsNumbers reports whether a log record carries each key with its number.
func holdsNumbers(record map[string]any, want map[string]float64) bool {
	for key, number := range want {
		if got, isNumber := record[key].(float64); !isNumber || got != number {
			return false
		}
	}

	return true
}

// timedOutOn reports whether a fetch failed by running out of time on a
// request to host. The URL an *url.Error carries is the one its message names.
func timedOutOn(err error, host string) bool {
	failed, found := errors.AsType[*url.Error](err)
	if !found || !failed.Timeout() {
		return false
	}

	target, parseErr := url.Parse(failed.URL)

	return parseErr == nil && target.Host == host
}
