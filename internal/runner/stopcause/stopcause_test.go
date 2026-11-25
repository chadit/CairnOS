package stopcause_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/chadit/CairnOS/internal/runner/stopcause"
	"github.com/chadit/CairnOS/pkg/runner"
)

var errCause = errors.New("the call's own failure")

// TestWrapTellsACancelFromATimeout covers both endings. The code, the class,
// and the message each have to name the same one, and the cause has to stay
// reachable for a caller that matches on it.
func TestWrapTellsACancelFromATimeout(t *testing.T) {
	t.Parallel()

	for _, tt := range []struct {
		name        string
		wantCode    string
		wantMessage string
		wantClass   runner.ErrorClass
		timedOut    bool
	}{
		{
			name: "after a cancel", wantCode: "demo.canceled",
			wantMessage: "demo call canceled", wantClass: runner.ClassPermanent,
		},
		{
			name: "past its deadline", timedOut: true, wantCode: "demo.timeout",
			wantMessage: "demo call timed out", wantClass: runner.ClassTransient,
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			got := stopcause.Wrap(endedContext(t, tt.timedOut), errCause, "demo", "demo call")

			if got.Code != tt.wantCode || got.Class != tt.wantClass || got.Message != tt.wantMessage {
				t.Fatalf("error = %q/%v/%q, want %q/%v/%q",
					got.Code, got.Class, got.Message, tt.wantCode, tt.wantClass, tt.wantMessage)
			}

			if !errors.Is(got, errCause) {
				t.Fatalf("errors.Is(%v, the cause) = false, want the cause kept", got)
			}
		})
	}
}

// endedContext returns a context that has already ended: past its deadline
// when timedOut is true, and canceled otherwise.
func endedContext(t *testing.T, timedOut bool) context.Context {
	t.Helper()

	if timedOut {
		ctx, cancel := context.WithDeadline(t.Context(), time.Now().Add(-time.Second))
		t.Cleanup(cancel)

		return ctx
	}

	ctx, cancel := context.WithCancel(t.Context())
	cancel()

	return ctx
}
