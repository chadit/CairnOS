package engine_test

import (
	"errors"
	"slices"
	"testing"

	"github.com/chadit/CairnOS/internal/cairnerr"
	"github.com/chadit/CairnOS/internal/engine"
	"github.com/chadit/CairnOS/internal/redact"
	"github.com/chadit/CairnOS/internal/store"
	"github.com/chadit/CairnOS/internal/workflow"
)

// tokenInput is the input the token flows declare.
const tokenInput = "token"

// redactedInputs is a token input holding the placeholder text, whether the
// run store put it there in place of a secret or a person typed it.
func redactedInputs() map[string]any {
	return map[string]any{tokenInput: redact.Placeholder}
}

// priorRunID names the prior run the replay cases replay.
const priorRunID = "run-prior"

// assertRedactedInputRefusal fails unless err is the precondition refusal for
// a run whose stored inputs were redacted.
func assertRedactedInputRefusal(t *testing.T, err error) {
	t.Helper()

	if !errors.Is(err, engine.ErrRedactedInput) {
		t.Fatalf("err = %v, want ErrRedactedInput", err)
	}

	cerr, isCanonical := errors.AsType[*cairnerr.Error](err)
	if !isCanonical || cerr.Code != engine.CodePreconditionFailed {
		t.Fatalf("err = %#v, want a %s error", err, engine.CodePreconditionFailed)
	}
}

// TestReplayRunRefusesARunWithARedactedInput proves a replay never starts when
// the writer redacted the prior run's stored inputs: no run is created.
func TestReplayRunRefusesARunWithARedactedInput(t *testing.T) {
	t.Parallel()

	eng, db := newTestEngine(t, baseConfig(), approvalFuncs(nil))
	flow := parseFlow(t, approvalFlowTOML)
	prior := &store.Run{ID: priorRunID, WorkflowName: flow.Name, Status: store.RunFailed, Inputs: redactedInputs(), InputsRedacted: true}

	replayed, err := eng.ReplayRun(t.Context(), prior, nil, flow)
	assertRedactedInputRefusal(t, err)

	if replayed != nil || db.runCount() != 0 {
		t.Fatalf("ReplayRun returned %#v with %d stored runs, want nothing created", replayed, db.runCount())
	}
}

// TestResumeRunRefusesARunWithARedactedInput proves a resume leaves the held
// run alone when the writer redacted its stored inputs and no gate was denied.
// Callers check before they write a decision; this is the engine's own refusal
// behind them.
func TestResumeRunRefusesARunWithARedactedInput(t *testing.T) {
	t.Parallel()

	eng, _ := newTestEngine(t, baseConfig(), approvalFuncs(nil))
	flow := parseFlow(t, approvalFlowTOML)
	held := &store.Run{ID: "run-held", WorkflowName: flow.Name, Status: store.RunHeld, Inputs: redactedInputs(), InputsRedacted: true}

	resumed, err := eng.ResumeRun(t.Context(), held, nil, flow)
	assertRedactedInputRefusal(t, err)

	if resumed != nil || held.Status != store.RunHeld {
		t.Fatalf("ResumeRun returned %#v and left the run %s, want nil and still held", resumed, held.Status)
	}
}

// tokenApprovalFlowTOML is approvalFlowTOML with a token input, so a held run
// can carry the placeholder in its stored inputs.
const tokenApprovalFlowTOML = `
[workflow]
name = "signoff_token_flow"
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
`

// parkRedactedRun runs flow with the placeholder text as its token and returns
// the id of the run held on signoff.
func parkRedactedRun(t *testing.T, eng *engine.Engine, flow *workflow.Workflow) string {
	t.Helper()

	run := mustRun(t, eng, flow, redactedInputs())
	wantRunStatus(t, run, store.RunHeld)

	return run.ID
}

// resumeRedacted resumes the held run as the redacting run store would have
// stored it: the token replaced by the placeholder and InputsRedacted set. The
// fake store does not redact, so both are set on the copy the resume reads.
func (f *fakeStore) resumeRedacted(t *testing.T, eng *engine.Engine, runID string, flow *workflow.Workflow) (*store.Run, error) {
	t.Helper()

	results, err := f.ListActionResults(t.Context(), runID)
	if err != nil {
		t.Fatalf("list action results: %v", err)
	}

	held := f.storedRun(runID)
	held.Inputs = redactedInputs()
	held.InputsRedacted = true

	return eng.ResumeRun(t.Context(), held, results, flow)
}

// TestResumeRunSettlesADenialOnARunWithARedactedInput proves a denied gate
// still closes a run whose stored inputs were redacted: the run fails under the
// denial the way any denied run does, and send never executes.
func TestResumeRunSettlesADenialOnARunWithARedactedInput(t *testing.T) {
	t.Parallel()

	rec := &recorder{}
	eng, db := newTestEngine(t, baseConfig(), approvalFuncs(rec))
	flow := parseFlow(t, tokenApprovalFlowTOML)
	runID := parkRedactedRun(t, eng, flow)
	decide(t, db, runID, store.Decision{Status: store.ApprovalDenied, Actor: apActorAlice})

	resumed, err := db.resumeRedacted(t, eng, runID, flow)
	if err != nil {
		t.Fatalf("ResumeRun: %v", err)
	}

	wantRunStatus(t, resumed, store.RunFailed)
	wantErrCode(t, resumed.Error, engine.CodeApprovalDenied)

	signoff := db.wantActionStatus(t, runID, apActionSignoff, store.ActionFailed)
	wantErrCode(t, signoff.Error, engine.CodeApprovalDenied)
	db.wantActionStatus(t, runID, apActionSend, store.ActionSkipped)

	if ran := rec.order(); len(ran) != 0 {
		t.Fatalf("actions executed after the denial: %v, want none", ran)
	}
}

// TestResumeRunRefusesAnApprovedGateOnARunWithARedactedInput proves an approved
// gate cannot carry the placeholder into send: the resume is refused and the
// run stays held with send never executed.
func TestResumeRunRefusesAnApprovedGateOnARunWithARedactedInput(t *testing.T) {
	t.Parallel()

	rec := &recorder{}
	eng, db := newTestEngine(t, baseConfig(), approvalFuncs(rec))
	flow := parseFlow(t, tokenApprovalFlowTOML)
	runID := parkRedactedRun(t, eng, flow)
	decide(t, db, runID, store.Decision{Status: store.ApprovalApproved, Actor: apActorAlice})

	resumed, err := db.resumeRedacted(t, eng, runID, flow)
	assertRedactedInputRefusal(t, err)

	if resumed != nil || db.storedRun(runID).Status != store.RunHeld {
		t.Fatalf("ResumeRun returned %#v and left the run %s, want nil and still held", resumed, db.storedRun(runID).Status)
	}

	db.wantActionStatus(t, runID, apActionSend, store.ActionPending)

	if ran := rec.order(); len(ran) != 0 {
		t.Fatalf("actions executed after the refused resume: %v, want none", ran)
	}
}

// TestReplayRunReplaysTypedPlaceholderText proves a run whose input holds the
// placeholder text with nothing redacted replays: the text is what the run ran
// with, so running it again is faithful.
func TestReplayRunReplaysTypedPlaceholderText(t *testing.T) {
	t.Parallel()

	eng, db := newTestEngine(t, baseConfig(), approvalFuncs(nil))
	flow := parseFlow(t, tokenApprovalFlowTOML)
	prior := &store.Run{ID: priorRunID, WorkflowName: flow.Name, Status: store.RunFailed, Inputs: redactedInputs()}

	replayed, err := eng.ReplayRun(t.Context(), prior, nil, flow)
	if err != nil {
		t.Fatalf("ReplayRun of typed placeholder text: %v, want it to run", err)
	}

	if replayed.ParentRunID != prior.ID || db.runCount() != 1 {
		t.Fatalf("replay = %#v with %d stored runs, want one run replaying %s", replayed, db.runCount(), prior.ID)
	}
}

// TestResumeRunApprovesTypedPlaceholderText proves a run whose input holds the
// placeholder text with nothing redacted resumes after an approval and runs
// send.
func TestResumeRunApprovesTypedPlaceholderText(t *testing.T) {
	t.Parallel()

	rec := &recorder{}
	eng, db := newTestEngine(t, baseConfig(), approvalFuncs(rec))
	flow := parseFlow(t, tokenApprovalFlowTOML)
	runID := parkRedactedRun(t, eng, flow)
	decide(t, db, runID, store.Decision{Status: store.ApprovalApproved, Actor: apActorAlice})

	resumed := db.mustResume(t, eng, runID, flow)
	wantRunStatus(t, resumed, store.RunSucceeded)

	if ran := rec.order(); !slices.Equal(ran, []string{apActionSend}) {
		t.Fatalf("actions executed after the approval = %v, want [%s]", ran, apActionSend)
	}
}

// fakeTokenValue stands in for a secret passed in as the token input. It is not
// a credential.
const fakeTokenValue = "fake-token-for-tests"

// TestResumeRunDenyKeepsAConditionSkippedActionSkippedOnARedactedRun is the
// review's reproduction: side skipped before the hold because its condition
// was false for the real token. With the stored placeholder that condition
// would pass, and under on_error = "continue" nothing would stop side, so a
// deny must leave it skipped and execute nothing.
func TestResumeRunDenyKeepsAConditionSkippedActionSkippedOnARedactedRun(t *testing.T) {
	t.Parallel()

	rec := &recorder{}
	eng, db := newTestEngine(t, baseConfig(), approvalFuncs(rec))
	flow := parseFlow(t, skipBeforeHoldFlowTOML)

	run := mustRun(t, eng, flow, map[string]any{tokenInput: fakeTokenValue})
	wantRunStatus(t, run, store.RunHeld)

	sideBefore := db.wantActionStatus(t, run.ID, apActionSide, store.ActionSkipped)
	decide(t, db, run.ID, store.Decision{Status: store.ApprovalDenied, Actor: apActorAlice})

	resumed, err := db.resumeRedacted(t, eng, run.ID, flow)
	if err != nil {
		t.Fatalf("ResumeRun: %v", err)
	}

	wantRunStatus(t, resumed, store.RunFailed)

	if ran := rec.order(); len(ran) != 0 {
		t.Fatalf("actions executed after the denial: %v, want none", ran)
	}

	if sideAfter := db.storedAction(run.ID, apActionSide); !sameActionRow(sideBefore, sideAfter) {
		t.Fatalf("deny changed the skipped side row:\n before %#v\n after  %#v", sideBefore, sideAfter)
	}
}

// twoGateTokenFlowTOML parks on two parallel gates, with send_a after sign_a
// only.
const twoGateTokenFlowTOML = `
[workflow]
name = "two_gate_token_flow"
[workflow.inputs.token]
type = "string"
[action.sign_a]
kind = "approval"
[action.sign_b]
kind = "approval"
[action.send_a]
runner = "local_fn"
depends_on = ["sign_a"]
params = { fn = "mark" }
`

// TestResumeRunRefusesAnApprovedGateBesideADeniedOneOnARedactedRun proves one
// denied gate does not let the resume through while another gate on the same
// redacted run is approved, since send_a would then run with the placeholder.
func TestResumeRunRefusesAnApprovedGateBesideADeniedOneOnARedactedRun(t *testing.T) {
	t.Parallel()

	rec := &recorder{}
	eng, db := newTestEngine(t, baseConfig(), approvalFuncs(rec))
	flow := parseFlow(t, twoGateTokenFlowTOML)
	runID := parkRedactedRun(t, eng, flow)

	decisions := map[string]store.ApprovalStatus{"sign_a": store.ApprovalApproved, "sign_b": store.ApprovalDenied}
	for gate, status := range decisions {
		if err := db.DecideApproval(t.Context(), runID, gate, store.Decision{Status: status, Actor: apActorAlice}); err != nil {
			t.Fatalf("decide %s: %v", gate, err)
		}
	}

	resumed, err := db.resumeRedacted(t, eng, runID, flow)
	assertRedactedInputRefusal(t, err)

	if resumed != nil || db.storedRun(runID).Status != store.RunHeld {
		t.Fatalf("ResumeRun returned %#v and left the run %s, want nil and still held", resumed, db.storedRun(runID).Status)
	}

	if ran := rec.order(); len(ran) != 0 {
		t.Fatalf("actions executed after the refused resume: %v, want none", ran)
	}
}
