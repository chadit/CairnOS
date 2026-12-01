package runner_test

import (
	"errors"
	"fmt"
	"testing"

	"github.com/chadit/CairnOS/pkg/runner"
)

// errUnderneath is the cause the unwrap case hides under a runner error.
var errUnderneath = errors.New("connection reset by peer")

// TestErrorUnwrapExposesItsCause pins the contract readers rely on: the cause
// under a classified error stays reachable through errors.Is, while Error()
// prints the message alone.
func TestErrorUnwrapExposesItsCause(t *testing.T) {
	t.Parallel()

	const message = "call http failed"

	err := &runner.Error{Class: runner.ClassTransient, Code: "http.network", Message: message, Cause: errUnderneath}

	if !errors.Is(err, errUnderneath) {
		t.Fatalf("errors.Is(%v, errUnderneath) = false, want Unwrap to expose Cause", err)
	}

	if got := err.Error(); got != message {
		t.Fatalf("Error() = %q, want the message alone", got)
	}
}

func TestIsReauthSeesThroughWrappingAndRejectsOthers(t *testing.T) {
	t.Parallel()

	reauth := &runner.Error{Class: runner.ClassNeedsReauth, Code: "qwen.needs_reauth", Message: "run: qwen login"}

	wrapped := fmt.Errorf("action %q: %w", "plan", reauth)
	if !runner.IsReauth(wrapped) {
		t.Error("IsReauth should unwrap to find a wrapped NeedsReauth error")
	}

	if runner.IsReauth(&runner.Error{Class: runner.ClassPermanent, Code: "p", Message: "bad params"}) {
		t.Error("a permanent error must not read as needs-reauth")
	}

	if runner.IsReauth(errors.New("plain")) {
		t.Error("a plain error must not read as needs-reauth")
	}
}
