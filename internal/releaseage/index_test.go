package releaseage_test

import (
	"context"
	"errors"
	"io"
	"net/http"
	"slices"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"testing/iotest"

	"github.com/chadit/CairnOS/internal/nettest"
	"github.com/chadit/CairnOS/internal/releaseage"
)

// tagV130 is the version of raised the index first saw after the cutoff.
const tagV130 = "v1.3.0"

// errStreamReset is how a body that breaks partway ends in these cases.
var errStreamReset = errors.New("stream error: INTERNAL_ERROR; received from peer")

// answer is what one intercepted request gets in place of the source's.
type answer func(*http.Request) (*http.Response, error)

// dropped is a request that never reached the host.
func dropped(request *http.Request) (*http.Response, error) {
	return nettest.Unreachable(syscall.ECONNRESET).RoundTrip(request)
}

// status is an answer with an empty body and the given status.
func status(code int) answer {
	return answerBody(code, "")
}

// answerBody is an answer with the given status and body.
func answerBody(code int, body string) answer {
	return func(request *http.Request) (*http.Response, error) {
		return &http.Response{
			StatusCode: code, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(body)), Request: request,
		}, nil
	}
}

// brokenAfter is a 200 whose body carries lines and then breaks.
func brokenAfter(t *testing.T, lines ...any) answer {
	t.Helper()

	rendered := stream(t, lines...)

	return func(request *http.Request) (*http.Response, error) {
		body := io.MultiReader(strings.NewReader(rendered), iotest.ErrReader(errStreamReset))

		return &http.Response{StatusCode: http.StatusOK, Header: http.Header{}, Body: io.NopCloser(body), Request: request}, nil
	}
}

// toIndex picks out the requests for index pages.
func toIndex(request *http.Request) bool {
	return request.URL.Host == indexHost
}

// to picks out the requests for one path on one host.
func to(host, path string) func(*http.Request) bool {
	return func(request *http.Request) bool {
		return request.URL.Host == host && request.URL.Path == path
	}
}

// roundTripFunc lets a case put a function where a transport goes.
type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(request *http.Request) (*http.Response, error) {
	return f(request)
}

// intercept makes the first requests cfg sends that picked selects get
// answers, in order, and lets every other request reach the source. It
// returns the number of selected requests sent, answered or not.
func intercept(cfg *releaseage.Config, picked func(*http.Request) bool, answers ...answer) *atomic.Int64 {
	var sent atomic.Int64

	next := cfg.Client.Transport
	cfg.Client = &http.Client{Transport: roundTripFunc(func(request *http.Request) (*http.Response, error) {
		if !picked(request) {
			return next.RoundTrip(request)
		}

		if try := sent.Add(1); try <= int64(len(answers)) {
			return answers[try-1](request)
		}

		return next.RoundTrip(request)
	})}

	return &sent
}

// retrySource is a source whose plan depends on the index: raised has an old
// v1.2.0 the index never lists and a v1.3.0 it first saw after the cutoff, so
// a clean read moves tagged to v1.1.0 and raised to v1.2.0.
func retrySource() *source {
	source := newSource()
	source.info(tagged, tagV110, oldTime())
	source.info(raised, tagV120, oldTime())
	source.info(raised, tagV130, oldTime())
	source.firstSeen(raised, tagV130, youngTime())

	return source
}

// retryRecords are the go list records retrySource answers for.
func retryRecords(t *testing.T) string {
	t.Helper()

	return stream(t,
		listed{Path: tagged, Version: tagV100, Versions: []string{tagV100, tagV110}, Update: &upgrade{Version: tagV110}},
		listed{Path: raised, Version: tagV100, Versions: []string{tagV100, tagV120, tagV130}, Update: &upgrade{Version: tagV130}},
	)
}

// cleanRetryPlan is the plan retrySource gives with nothing failing, and the
// number of index requests it took.
func cleanRetryPlan(t *testing.T) ([]releaseage.Update, int64) {
	t.Helper()

	cfg := retrySource().config(t)
	sent := intercept(cfg, toIndex)

	updates, err := releaseage.Plan(t.Context(), cfg, strings.NewReader(retryRecords(t)), goLine)
	if err != nil || len(updates) != 2 {
		t.Fatalf("clean plan = %v, %v, want two moves", updates, err)
	}

	return updates, sent.Load()
}

// TestPlanReadsAnIndexPageThatFailedTwice covers a dropped request and a 5xx
// before the page comes through: the plan is the one a clean read gives.
func TestPlanReadsAnIndexPageThatFailedTwice(t *testing.T) {
	t.Parallel()

	clean, cleanSent := cleanRetryPlan(t)

	cfg := retrySource().config(t)
	sent := intercept(cfg, toIndex, dropped, status(http.StatusServiceUnavailable))

	updates, err := releaseage.Plan(t.Context(), cfg, strings.NewReader(retryRecords(t)), goLine)
	if err != nil {
		t.Fatalf("plan after two failed tries: %v", err)
	}

	if !slices.Equal(updates, clean) {
		t.Fatalf("plan after two failed tries = %v, want the clean plan %v", updates, clean)
	}

	if sent.Load() != cleanSent+2 {
		t.Fatalf("index requests = %d, want the clean read's %d and the two failed tries", sent.Load(), cleanSent)
	}
}

// TestPlanFailsWhenAnIndexPageFailsThreeTimes covers a page that never comes
// through: the plan stops with the third failure wrapped, and only that one.
func TestPlanFailsWhenAnIndexPageFailsThreeTimes(t *testing.T) {
	t.Parallel()

	cfg := retrySource().config(t)
	sent := intercept(cfg, toIndex, brokenAfter(t), dropped, status(http.StatusBadGateway))

	_, err := releaseage.Plan(t.Context(), cfg, strings.NewReader(retryRecords(t)), goLine)
	if !errors.Is(err, releaseage.ErrBadStatus) || errors.Is(err, errStreamReset) || errors.Is(err, syscall.ECONNRESET) {
		t.Fatalf("plan = %v, want only the third try's ErrBadStatus", err)
	}

	if sent.Load() != 3 {
		t.Fatalf("index requests = %d, want 3", sent.Load())
	}
}

// TestPlanTriesAnIndexPageOnceOnA4xx covers an answer that asking again will
// not change.
func TestPlanTriesAnIndexPageOnceOnA4xx(t *testing.T) {
	t.Parallel()

	cfg := retrySource().config(t)
	sent := intercept(cfg, toIndex, status(http.StatusBadRequest))

	_, err := releaseage.Plan(t.Context(), cfg, strings.NewReader(retryRecords(t)), goLine)
	if !errors.Is(err, releaseage.ErrBadStatus) {
		t.Fatalf("plan = %v, want ErrBadStatus for the 400", err)
	}

	if sent.Load() != 1 {
		t.Fatalf("index requests = %d, want 1", sent.Load())
	}
}

// TestPlanKeepsNothingFromAnIndexPageThatBroke covers a body that breaks after
// a line saying the proxy first saw raised@v1.2.0 after the cutoff. The next
// try's page does not carry that line, so keeping it would hold raised back.
func TestPlanKeepsNothingFromAnIndexPageThatBroke(t *testing.T) {
	t.Parallel()

	clean, cleanSent := cleanRetryPlan(t)

	cfg := retrySource().config(t)
	sent := intercept(cfg, toIndex, brokenAfter(t, indexLine{Path: raised, Version: tagV120, Timestamp: youngTime()}))

	updates, err := releaseage.Plan(t.Context(), cfg, strings.NewReader(retryRecords(t)), goLine)
	if err != nil {
		t.Fatalf("plan after a broken page: %v", err)
	}

	if !slices.Equal(updates, clean) {
		t.Fatalf("plan after a broken page = %v, want the clean plan %v", updates, clean)
	}

	if sent.Load() != cleanSent+1 {
		t.Fatalf("index requests = %d, want the clean read's %d and the broken try", sent.Load(), cleanSent)
	}
}

// TestPlanStopsRetryingAnIndexPageWhenTheContextEnds covers a run stopped
// while a page is failing: no try follows the one the context ended during.
func TestPlanStopsRetryingAnIndexPageWhenTheContextEnds(t *testing.T) {
	t.Parallel()

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	cfg := retrySource().config(t)
	sent := intercept(cfg, toIndex, func(request *http.Request) (*http.Response, error) {
		cancel()

		return status(http.StatusServiceUnavailable)(request)
	})

	_, err := releaseage.Plan(ctx, cfg, strings.NewReader(retryRecords(t)), goLine)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("plan = %v, want context.Canceled", err)
	}

	if sent.Load() != 1 {
		t.Fatalf("index requests = %d, want 1", sent.Load())
	}
}
