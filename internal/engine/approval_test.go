package engine_test

import (
	"context"
	"errors"
	"maps"
	"reflect"
	"slices"
	"testing"

	"github.com/chadit/CairnOS/internal/cairnerr"
	"github.com/chadit/CairnOS/internal/engine"
	"github.com/chadit/CairnOS/internal/runner/builtins"
	"github.com/chadit/CairnOS/internal/store"
	"github.com/chadit/CairnOS/internal/workflow"
	"github.com/chadit/CairnOS/pkg/runner"
)

// Approval test fixtures. The action names are named consts so the repeated
// literals do not trip goconst.
const (
	apActionDraft   = "draft"
	apActionSignoff = "signoff"
	apActionSend    = "send"
	apActorAlice    = "alice"
	apComment       = "ship it"
	apMessageWant   = "approve 3 emails?"
)

// errApprovalBoom fails the parallel branch in the failure-beats-park case.
var errApprovalBoom = errors.New("approval branch boom")

// approvalFlowTOML is a draft (task) -> signoff (approval) -> send (task) chain:
// the approval parks the run after draft, and send runs only once the approval
// resumes.
const approvalFlowTOML = `
[workflow]
name = "signoff_flow"
[action.draft]
runner = "local_fn"
params = { fn = "emit_count" }
[action.signoff]
kind = "approval"
depends_on = ["draft"]
message = "approve ${{ draft.output.email_count }} emails?"
[action.send]
runner = "local_fn"
depends_on = ["signoff"]
params = { fn = "mark" }
`

// apActionSide is the action skipBeforeHoldFlowTOML skips before the hold.
const apActionSide = "side"

// skipBeforeHoldFlowTOML is approvalFlowTOML plus side, a sibling of signoff
// after draft whose condition is false for the token the tests pass, so side
// skips before the run holds. on_error = "continue" keeps a denied gate from
// halting the run, so nothing but the skip itself keeps side from running.
const skipBeforeHoldFlowTOML = `
[workflow]
name = "skip_before_hold_flow"
on_error = "continue"
[workflow.inputs.token]
type = "string"
[action.draft]
runner = "local_fn"
params = { fn = "emit_count" }
[action.signoff]
kind = "approval"
depends_on = ["draft"]
[action.send]
runner = "local_fn"
depends_on = ["signoff"]
params = { fn = "mark" }
[action.side]
runner = "local_fn"
depends_on = ["draft"]
condition = "${{ inputs.token }} != 'fake-token-for-tests'"
params = { fn = "mark" }
`

// approvalFuncs registers the local_fn helpers the approval tests use: emit_count
// yields the draft output the message reads, mark records that a downstream
// action ran, and boom fails a parallel branch.
func approvalFuncs(rec *recorder) map[string]builtins.Func {
	if rec == nil {
		rec = &recorder{}
	}

	return map[string]builtins.Func{
		"emit_count": func(_ context.Context, _ *runner.Task) (any, error) {
			return map[string]any{"email_count": float64(3)}, nil
		},
		"mark": rec.record,
		fnBoom: func(_ context.Context, _ *runner.Task) (any, error) {
			return nil, errApprovalBoom
		},
	}
}

func TestApprovalParksRunHeld(t *testing.T) {
	t.Parallel()

	eng, db := newTestEngine(t, baseConfig(), approvalFuncs(nil))

	run := mustRun(t, eng, parseFlow(t, approvalFlowTOML), nil)

	wantRunStatus(t, run, store.RunHeld)

	if !run.FinishedAt.IsZero() {
		t.Errorf("held run has finished_at %v, want zero (a parked run is not finished)", run.FinishedAt)
	}

	db.wantActionStatus(t, run.ID, apActionDraft, store.ActionSucceeded)
	db.wantActionStatus(t, run.ID, apActionSignoff, store.ActionWaiting)
	// send is blocked on the parked approval, so it never launched.
	db.wantActionStatus(t, run.ID, apActionSend, store.ActionPending)

	gate, err := db.GetApproval(t.Context(), run.ID, apActionSignoff)
	if err != nil {
		t.Fatalf("get approval: %v", err)
	}

	if gate.Status != store.ApprovalPending {
		t.Errorf("gate status = %q, want pending", gate.Status)
	}

	if gate.Message != apMessageWant {
		t.Errorf("gate message = %q, want interpolated %q", gate.Message, apMessageWant)
	}
}

func TestApprovalApproveResumesRun(t *testing.T) {
	t.Parallel()

	rec := &recorder{}
	eng, db := newTestEngine(t, baseConfig(), approvalFuncs(rec))
	flow := parseFlow(t, approvalFlowTOML)

	run := mustRun(t, eng, flow, nil)
	wantRunStatus(t, run, store.RunHeld)

	// Snapshot the pre-park succeeded draft row; resume must leave it untouched.
	draftBefore := db.storedAction(run.ID, apActionDraft)

	decide(t, db, run.ID, store.Decision{Status: store.ApprovalApproved, Actor: apActorAlice, Comment: apComment})

	resumed := db.mustResume(t, eng, run.ID, flow)
	wantRunStatus(t, resumed, store.RunSucceeded)

	signoff := db.wantActionStatus(t, run.ID, apActionSignoff, store.ActionSucceeded)

	out, isMap := signoff.Output.(map[string]any)
	if !isMap {
		t.Fatalf("signoff output = %#v, want a map", signoff.Output)
	}

	if out["approved"] != true || out["actor"] != apActorAlice || out["comment"] != apComment {
		t.Errorf("signoff output = %#v, want approved with actor %q and comment %q", out, apActorAlice, apComment)
	}

	if !slices.Contains(rec.order(), apActionSend) {
		t.Errorf("send did not run after the approval resumed; order = %v", rec.order())
	}

	if draftAfter := db.storedAction(run.ID, apActionDraft); !sameActionRow(draftBefore, draftAfter) {
		t.Errorf("resume changed the pre-park draft row:\n before %#v\n after  %#v", draftBefore, draftAfter)
	}
}

// sameActionRow compares two snapshots of one action row, column by column. A
// whole-struct DeepEqual would compare the chain behind the row's
// *cairnerr.Error rather than the code and message the row carries.
func sameActionRow(before, after *store.ActionResult) bool {
	if before == nil || after == nil {
		return before == after
	}

	return cairnerr.Equal(before.Error, after.Error) &&
		sameActionColumns(before, after) &&
		reflect.DeepEqual(before.Output, after.Output) &&
		maps.Equal(before.Meta, after.Meta)
}

// sameActionColumns compares the row's scalar columns and its timestamps.
func sameActionColumns(before, after *store.ActionResult) bool {
	return before.RunID == after.RunID &&
		before.ActionName == after.ActionName &&
		before.Runner == after.Runner &&
		before.Status == after.Status &&
		before.Attempt == after.Attempt &&
		before.Usage == after.Usage &&
		before.StartedAt.Equal(after.StartedAt) &&
		before.FinishedAt.Equal(after.FinishedAt)
}

// TestApprovalResumeKeepsAConditionSkippedActionSkipped proves an approve
// resume runs send and leaves side, which skipped before the hold, skipped with
// its stored row unchanged, rather than checking its condition again.
func TestApprovalResumeKeepsAConditionSkippedActionSkipped(t *testing.T) {
	t.Parallel()

	rec := &recorder{}
	eng, db := newTestEngine(t, baseConfig(), approvalFuncs(rec))
	flow := parseFlow(t, skipBeforeHoldFlowTOML)

	run := mustRun(t, eng, flow, map[string]any{tokenInput: fakeTokenValue})
	wantRunStatus(t, run, store.RunHeld)

	sideBefore := db.wantActionStatus(t, run.ID, apActionSide, store.ActionSkipped)
	decide(t, db, run.ID, store.Decision{Status: store.ApprovalApproved, Actor: apActorAlice})

	resumed := db.mustResume(t, eng, run.ID, flow)
	wantRunStatus(t, resumed, store.RunSucceeded)

	if ran := rec.order(); !slices.Equal(ran, []string{apActionSend}) {
		t.Fatalf("actions executed after the approval = %v, want [%s]", ran, apActionSend)
	}

	if sideAfter := db.storedAction(run.ID, apActionSide); !sameActionRow(sideBefore, sideAfter) {
		t.Fatalf("resume changed the skipped side row:\n before %#v\n after  %#v", sideBefore, sideAfter)
	}
}

func TestApprovalDenyFailsRun(t *testing.T) {
	t.Parallel()

	eng, db := newTestEngine(t, baseConfig(), approvalFuncs(nil))
	flow := parseFlow(t, approvalFlowTOML)

	run := mustRun(t, eng, flow, nil)
	wantRunStatus(t, run, store.RunHeld)

	decide(t, db, run.ID, store.Decision{Status: store.ApprovalDenied, Actor: apActorAlice, Comment: "too risky"})

	resumed := db.mustResume(t, eng, run.ID, flow)
	wantRunStatus(t, resumed, store.RunFailed)

	signoff := db.wantActionStatus(t, run.ID, apActionSignoff, store.ActionFailed)
	wantErrCode(t, signoff.Error, engine.CodeApprovalDenied)

	// The denied branch halts the run, so the downstream send is skipped.
	db.wantActionStatus(t, run.ID, apActionSend, store.ActionSkipped)
}

func TestApprovalParkWaitsForParallelBranch(t *testing.T) {
	t.Parallel()

	const flowTOML = `
[workflow]
name = "parallel_signoff"
[action.draft]
runner = "local_fn"
params = { fn = "emit_count" }
[action.signoff]
kind = "approval"
depends_on = ["draft"]
[action.sidecar]
runner = "local_fn"
params = { fn = "mark" }
`

	rec := &recorder{}
	eng, db := newTestEngine(t, baseConfig(), approvalFuncs(rec))

	run := mustRun(t, eng, parseFlow(t, flowTOML), nil)

	wantRunStatus(t, run, store.RunHeld)
	db.wantActionStatus(t, run.ID, "sidecar", store.ActionSucceeded)
	db.wantActionStatus(t, run.ID, apActionSignoff, store.ActionWaiting)

	if !slices.Contains(rec.order(), "sidecar") {
		t.Errorf("the parallel sidecar did not finish before the park; order = %v", rec.order())
	}
}

func TestApprovalTwoPendingParkTogether(t *testing.T) {
	t.Parallel()

	const flowTOML = `
[workflow]
name = "two_signoffs"
[action.sign_a]
kind = "approval"
[action.sign_b]
kind = "approval"
`

	eng, db := newTestEngine(t, baseConfig(), approvalFuncs(nil))

	run := mustRun(t, eng, parseFlow(t, flowTOML), nil)
	wantRunStatus(t, run, store.RunHeld)

	pending, err := db.ListPendingApprovals(t.Context(), run.ID)
	if err != nil {
		t.Fatalf("list pending approvals: %v", err)
	}

	if len(pending) != 2 {
		t.Fatalf("pending approvals = %d, want 2 (parallel branches each park)", len(pending))
	}
}

func TestApprovalFailureBeatsPark(t *testing.T) {
	t.Parallel()

	const flowTOML = `
[workflow]
name = "fail_beats_park"
[action.signoff]
kind = "approval"
[action.boom]
runner = "local_fn"
params = { fn = "boom" }
`

	eng, _ := newTestEngine(t, baseConfig(), approvalFuncs(nil))

	run := mustRun(t, eng, parseFlow(t, flowTOML), nil)

	// A failed branch under halt fails the run even though another branch parked.
	wantRunStatus(t, run, store.RunFailed)
}

func TestResumeRunRejectsTerminalRun(t *testing.T) {
	t.Parallel()

	eng, _ := newTestEngine(t, baseConfig(), approvalFuncs(nil))
	flow := parseFlow(t, approvalFlowTOML)

	// A failure or cancel that beat the park leaves the gate orphaned on a run
	// that finalized terminal; a stored terminal run stands in for that shape.
	terminal := &store.Run{ID: "run-terminal", WorkflowName: flow.Name, Status: store.RunFailed}

	resumed, err := eng.ResumeRun(t.Context(), terminal, nil, flow)
	if !errors.Is(err, engine.ErrRunNotHeld) {
		t.Fatalf("ResumeRun on a %s run: err = %v, want ErrRunNotHeld", terminal.Status, err)
	}

	if resumed != nil {
		t.Errorf("ResumeRun returned %#v, want nil when it refuses a terminal run", resumed)
	}

	if terminal.Status != store.RunFailed {
		t.Errorf("ResumeRun flipped the terminal run to %s, want it left failed", terminal.Status)
	}
}

// decide records a decision on the run's signoff gate through the store,
// failing the test on a store error so the cases stay focused on the engine
// behavior.
func decide(t *testing.T, db *fakeStore, runID string, decision store.Decision) {
	t.Helper()

	if err := db.DecideApproval(t.Context(), runID, apActionSignoff, decision); err != nil {
		t.Fatalf("decide approval %s/%s: %v", runID, apActionSignoff, err)
	}
}

// mustResume loads the held run's rows from the store and drives it forward
// through eng, failing on a resume rejection.
func (f *fakeStore) mustResume(t *testing.T, eng *engine.Engine, runID string, flow *workflow.Workflow) *store.Run {
	t.Helper()

	results, err := f.ListActionResults(t.Context(), runID)
	if err != nil {
		t.Fatalf("list action results: %v", err)
	}

	resumed, err := eng.ResumeRun(t.Context(), f.storedRun(runID), results, flow)
	if err != nil {
		t.Fatalf("ResumeRun: %v", err)
	}

	return resumed
}
