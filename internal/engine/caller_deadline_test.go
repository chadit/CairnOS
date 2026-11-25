package engine_test

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/chadit/CairnOS/internal/engine"
	"github.com/chadit/CairnOS/internal/runner/builtins"
	"github.com/chadit/CairnOS/internal/store"
	"github.com/chadit/CairnOS/pkg/runner"
)

// Workflow names for the caller-deadline cases. The caller calls mid, and the
// nested case has mid call leaf. Each run names an error workflow of its own,
// so a case can see which of them fired.
const (
	midName         = "mid"
	leafName        = "leaf"
	midHandlerName  = "mid_handler"
	leafHandlerName = "leaf_handler"
)

// callerShortTimeout is the caller timeout that stops a child still running,
// and callerLongTimeout one no case waits out.
const (
	callerShortTimeout = "200ms"
	callerLongTimeout  = "1m"
)

// deadlineCallerTOML calls mid under the timeout at the %s slot.
const deadlineCallerTOML = `
[workflow]
name = "caller"
timeout = "%s"
error_workflow = "on_failure"

[action.call]
kind = "workflow"
workflow = "mid"
`

// deadlineMidTOML takes the workflow lines at the first %s slot and its one
// action at the second.
const deadlineMidTOML = `
[workflow]
name = "mid"
error_workflow = "mid_handler"
%s

%s
`

// deadlineLeafTOML waits far longer than any case runs.
const deadlineLeafTOML = `
[workflow]
name = "leaf"
error_workflow = "leaf_handler"

[action.wait]
runner = "mock"
params = { delay_ms = 60000 }
`

// The two actions mid can run: a long wait, or a call to leaf.
const (
	midWaits = `[action.wait]
runner = "mock"
params = { delay_ms = 60000 }`

	midCallsLeaf = `[action.call]
kind = "workflow"
workflow = "leaf"`
)

// Two more actions mid can run: one that cancels the caller from inside the
// child, and one that fails on its own.
const (
	midCancelsCaller = `[action.stop]
runner = "local_fn"
params = { fn = "cancel_run" }`

	midFails = `[action.boom]
runner = "mock"
params = { fail_class = "permanent" }`
)

// quietHandlerTOML is an error workflow that succeeds at once, under the name
// at the %s slot.
const quietHandlerTOML = `
[workflow]
name = "%s"

[action.note]
runner = "mock"
`

// TestCallerDeadlineCancelsTheChildItStopped covers a workflow-call child that
// its caller's deadline stops. The child ends canceled by its caller, the
// caller fails on its own timeout, and only the caller's error workflow fires.
// A child whose own shorter timeout passes first still fails on it.
func TestCallerDeadlineCancelsTheChildItStopped(t *testing.T) {
	t.Parallel()

	for _, tt := range []struct {
		name            string
		callerTimeout   string
		midLines        string
		midAction       string
		wantMid         stopWant
		wantMidHandlers int
		nested          bool
	}{
		{
			name: "a child with no timeout of its own", callerTimeout: callerShortTimeout, midAction: midWaits,
			wantMid: stopWant{status: store.RunCanceled, code: engine.CodeCanceled},
		},
		{
			name: "a child whose own longer timeout had not passed", callerTimeout: callerShortTimeout,
			midLines: `timeout = "1m"`, midAction: midWaits,
			wantMid: stopWant{status: store.RunCanceled, code: engine.CodeCanceled},
		},
		{
			name: "a child whose own shorter timeout passed first", callerTimeout: callerLongTimeout,
			midLines: `timeout = "100ms"`, midAction: midWaits,
			wantMid:         stopWant{status: store.RunFailed, code: engine.CodeRunTimeout, text: "100ms"},
			wantMidHandlers: 1,
		},
		{
			name: "a child and a grandchild", callerTimeout: callerShortTimeout, midAction: midCallsLeaf, nested: true,
			wantMid: stopWant{status: store.RunCanceled, code: engine.CodeCanceled},
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			cfg := errorSourceConfig(t, map[string]string{
				midName:         fmt.Sprintf(deadlineMidTOML, tt.midLines, tt.midAction),
				leafName:        deadlineLeafTOML,
				handlerName:     handlerTOML,
				midHandlerName:  fmt.Sprintf(quietHandlerTOML, midHandlerName),
				leafHandlerName: fmt.Sprintf(quietHandlerTOML, leafHandlerName),
			})
			eng, db := newTestEngine(t, cfg, nil)

			caller := mustRun(t, eng, parseFlow(t, fmt.Sprintf(deadlineCallerTOML, tt.callerTimeout)), nil)

			wantRunStatus(t, caller, store.RunFailed)
			wantErrCode(t, caller.Error, engine.CodeRunTimeout)
			childRunOf(t, db, handlerName)

			if tt.wantMid.status == store.RunCanceled && !strings.Contains(caller.Error.Message, tt.callerTimeout) {
				t.Fatalf("caller message = %q, want its own %s timeout named", caller.Error.Message, tt.callerTimeout)
			}

			mid := childRunOf(t, db, midName)
			wantStoppedRun(t, mid, caller.ID, tt.wantMid)
			wantRunCount(t, db, midHandlerName, tt.wantMidHandlers)

			if tt.nested {
				wantStoppedRun(t, childRunOf(t, db, leafName), mid.ID, stopWant{status: store.RunCanceled, code: engine.CodeCanceled})
				wantRunCount(t, db, leafHandlerName, 0)
			}
		})
	}
}

// TestCallActionReadsLikeAnyOtherAction covers the caller's workflow-call
// action row. When the caller's own run ended, the row names that ending the
// way every other action's row does, instead of the child's cancel. A child
// that fails for its own reasons still passes its code through.
func TestCallActionReadsLikeAnyOtherAction(t *testing.T) {
	t.Parallel()

	for _, tt := range []struct {
		name          string
		callerTimeout string
		midAction     string
		wantCode      string
		wantText      string
	}{
		{
			name: "a caller past its timeout", callerTimeout: callerShortTimeout, midAction: midWaits,
			wantCode: engine.CodeRunTimeout, wantText: `action "call" stopped: the run timed out`,
		},
		{
			name: "a caller an operator cancels", callerTimeout: callerLongTimeout, midAction: midCancelsCaller,
			wantCode: engine.CodeCanceled, wantText: `action "call" stopped: the run was canceled`,
		},
		{name: "a child that fails for its own reasons", callerTimeout: callerLongTimeout, midAction: midFails},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()

			stop := func(stepCtx context.Context, _ *runner.Task) (any, error) {
				cancel()
				<-stepCtx.Done()

				return nil, stepCtx.Err()
			}

			cfg := errorSourceConfig(t, map[string]string{
				midName:        fmt.Sprintf(deadlineMidTOML, "", tt.midAction),
				handlerName:    handlerTOML,
				midHandlerName: fmt.Sprintf(quietHandlerTOML, midHandlerName),
			})
			eng, db := newTestEngine(t, cfg, map[string]builtins.Func{fnCancel: stop})

			caller, err := eng.RunWorkflow(ctx, parseFlow(t, fmt.Sprintf(deadlineCallerTOML, tt.callerTimeout)), nil, triggerCLI)
			if err != nil {
				t.Fatalf("RunWorkflow: %v", err)
			}

			call := wantActionStatus(t, db, caller.ID, "call", store.ActionFailed)

			if tt.wantCode == "" {
				mid := childRunOf(t, db, midName)
				wantErrCode(t, call.Error, mid.Error.Code)

				return
			}

			wantErrCode(t, call.Error, tt.wantCode)

			if !strings.Contains(call.Error.Message, tt.wantText) {
				t.Fatalf("call row message = %q, want it to say %q", call.Error.Message, tt.wantText)
			}
		})
	}
}

// TestCallerSetDeadlineNeverReadsAsAZeroTimeout covers a top-level run whose
// caller handed it a deadline and whose workflow sets no timeout. It still
// fails on that deadline, and its message does not claim a 0s timeout.
func TestCallerSetDeadlineNeverReadsAsAZeroTimeout(t *testing.T) {
	t.Parallel()

	eng, _ := newTestEngine(t, baseConfig(), nil)

	ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
	defer cancel()

	run, err := eng.RunWorkflow(ctx, parseFlow(t, deadlineLeafTOML), nil, triggerCLI)
	if err != nil {
		t.Fatalf("RunWorkflow: %v", err)
	}

	wantRunStatus(t, run, store.RunFailed)
	wantErrCode(t, run.Error, engine.CodeRunTimeout)

	if strings.Contains(run.Error.Message, "0s") {
		t.Fatalf("message = %q, want no 0s timeout in it", run.Error.Message)
	}
}

// stopWant is how a child run should end: its status, its error code, and the
// text its error message names when its caller did not stop it.
type stopWant struct {
	status store.RunStatus
	code   string
	text   string
}

// wantStoppedRun checks a child's status and code. A child its caller stopped
// names that caller and never a 0s timeout; any other child carries want.text.
func wantStoppedRun(t *testing.T, run *store.Run, callerID string, want stopWant) {
	t.Helper()

	wantRunStatus(t, run, want.status)
	wantErrCode(t, run.Error, want.code)

	wantText := want.text
	if want.status == store.RunCanceled {
		wantText = callerID
	}

	if !strings.Contains(run.Error.Message, wantText) || strings.Contains(run.Error.Message, " 0s ") {
		t.Fatalf("run %s message = %q, want it to name %q and no 0s timeout", run.ID, run.Error.Message, wantText)
	}
}

// wantRunCount fails unless workflowName ran exactly want times.
func wantRunCount(t *testing.T, db *fakeStore, workflowName string, want int) {
	t.Helper()

	runs, err := db.ListRuns(t.Context(), store.ListFilter{WorkflowName: workflowName})
	if err != nil {
		t.Fatalf("list runs for %q: %v", workflowName, err)
	}

	if len(runs) != want {
		t.Fatalf("%s ran %d times, want %d", workflowName, len(runs), want)
	}
}
