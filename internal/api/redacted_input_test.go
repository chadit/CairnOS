package api_test

import (
	"strings"
	"testing"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/structpb"

	cairnosv1 "github.com/chadit/CairnOS/internal/api/gen/cairnos/v1"
	"github.com/chadit/CairnOS/internal/engine"
	"github.com/chadit/CairnOS/internal/redact"
	"github.com/chadit/CairnOS/internal/store"
)

// redactedTokenInputs is a token input holding the placeholder text, whether
// the run store put it there in place of a secret or a person typed it.
func redactedTokenInputs() map[string]any {
	return map[string]any{"token": redact.Placeholder}
}

// redactedRefusal is the part of the refusal message every redacted-input case
// checks for: it says why the run is refused.
const redactedRefusal = "a secret in its inputs replaced"

// gatedTokenName is the workflow gatedTokenTOML declares.
const gatedTokenName = "gated_token"

// gatedTokenTOML is gatedTOML with a token input, so a held run can carry the
// placeholder in its stored inputs.
const gatedTokenTOML = `
[workflow]
name = "gated_token"

[workflow.inputs.token]
type = "string"

[action.signoff]
kind    = "approval"
message = "send it?"

[action.send]
runner     = "mock"
depends_on = ["signoff"]
params     = { output = "${{ inputs.token }}" }
`

// TestReplayRunRefusesARunWithARedactedInput proves a replay over the API of a
// run whose stored inputs the writer redacted is refused as a failed
// precondition before any run exists.
func TestReplayRunRefusesARunWithARedactedInput(t *testing.T) {
	t.Parallel()

	fix := startServer(t)
	runID := "redacted-input-run"

	if err := fix.db.CreateRun(t.Context(), &store.Run{
		ID: runID, WorkflowName: helloName, Status: store.RunFailed, Trigger: triggerCLI,
		Inputs: redactedTokenInputs(), InputsRedacted: true, CreatedAt: time.Now(),
	}); err != nil {
		t.Fatalf("seed run: %v", err)
	}

	stream, err := fix.workflow.ReplayRun(t.Context(), &cairnosv1.ReplayRunRequest{RunId: runID, Force: true})
	if err != nil {
		t.Fatalf("ReplayRun: %v", err)
	}

	_, recvErr := stream.Recv()
	if refusal := status.Convert(recvErr); refusal.Code() != codes.FailedPrecondition || !strings.Contains(refusal.Message(), redactedRefusal) {
		t.Fatalf("replay of a redacted input = %v, want FailedPrecondition saying a secret in the inputs was replaced", recvErr)
	}

	runs, err := fix.db.ListRuns(t.Context(), store.ListFilter{})
	if err != nil || len(runs) != 1 {
		t.Fatalf("runs after the refused replay = %d (%v), want only the seeded one", len(runs), err)
	}
}

// seedRedactedHeldRun stores a gatedTokenTOML run held on signoff whose token
// input the writer redacted, the row the redacting run store leaves behind.
// The API fixture's store does not redact, so the row is written directly.
func seedRedactedHeldRun(t *testing.T, fix *fixture) string {
	t.Helper()

	writeWorkflow(t, fix.workflowsDir, gatedTokenName+".toml", gatedTokenTOML)

	runID := "redacted-held-run"
	ctx := t.Context()

	if err := fix.db.CreateRun(ctx, &store.Run{
		ID: runID, WorkflowName: gatedTokenName, Status: store.RunHeld, Trigger: triggerCLI,
		Inputs: redactedTokenInputs(), InputsRedacted: true, CreatedAt: time.Now(),
	}); err != nil {
		t.Fatalf("seed held run: %v", err)
	}

	if err := fix.db.UpsertActionResult(ctx, &store.ActionResult{
		RunID: runID, ActionName: actionSignoff, Runner: "approval", Status: store.ActionWaiting, StartedAt: time.Now(),
	}); err != nil {
		t.Fatalf("seed waiting signoff: %v", err)
	}

	if err := fix.db.CreateApproval(ctx, &store.Approval{
		RunID: runID, ActionName: actionSignoff, Status: store.ApprovalPending, Message: "send it?",
	}); err != nil {
		t.Fatalf("seed pending gate: %v", err)
	}

	return runID
}

// TestApproveRunRefusesARunWithARedactedInput proves approving over the API is
// refused before the decision is written, so the gate stays pending and the
// held run is not left with a decision nothing acts on.
func TestApproveRunRefusesARunWithARedactedInput(t *testing.T) {
	t.Parallel()

	fix := startServer(t)
	runID := seedRedactedHeldRun(t, fix)

	_, err := fix.workflow.ApproveRun(t.Context(), &cairnosv1.ApproveRunRequest{RunId: runID, Approve: true})
	if refusal := status.Convert(err); refusal.Code() != codes.FailedPrecondition || !strings.Contains(refusal.Message(), redactedRefusal) {
		t.Fatalf("approve of a redacted input = %v, want FailedPrecondition saying a secret in the inputs was replaced", err)
	}

	approval, err := fix.db.GetApproval(t.Context(), runID, actionSignoff)
	if err != nil || approval.Status != store.ApprovalPending {
		t.Fatalf("gate after the refused approve = %+v (%v), want still pending", approval, err)
	}
}

// TestApproveRunDenySettlesARunWithARedactedInput proves a deny over the API
// still closes a held run whose stored inputs the writer redacted: the gate is
// decided, the run fails under the denial as any denied run does, and send,
// which would read the token, never executes.
func TestApproveRunDenySettlesARunWithARedactedInput(t *testing.T) {
	t.Parallel()

	fix := startServer(t)
	runID := seedRedactedHeldRun(t, fix)

	if _, err := fix.workflow.ApproveRun(t.Context(), &cairnosv1.ApproveRunRequest{RunId: runID, Approve: false}); err != nil {
		t.Fatalf("deny of a redacted input = %v, want it recorded", err)
	}

	final := waitForRunStatus(t, fix, runID, statusFailed)
	if code := final.GetRun().GetError().GetCode(); code != engine.CodeApprovalDenied {
		t.Fatalf("denied run error code = %q, want %q", code, engine.CodeApprovalDenied)
	}

	if signoff, send := actionStatus(final, actionSignoff), actionStatus(final, "send"); signoff != statusFailed || send != string(store.ActionSkipped) {
		t.Fatalf("signoff = %q and send = %q after the deny, want failed and skipped", signoff, send)
	}

	approval, err := fix.db.GetApproval(t.Context(), runID, actionSignoff)
	if err != nil || approval.Status != store.ApprovalDenied {
		t.Fatalf("gate after the deny = %+v (%v), want denied", approval, err)
	}
}

// TestApproveRunApprovesARunWhoseInputHoldsTypedPlaceholderText proves a run
// whose token is the placeholder text a person typed, with nothing redacted,
// approves over the API and runs send with that text, which is what it ran with.
func TestApproveRunApprovesARunWhoseInputHoldsTypedPlaceholderText(t *testing.T) {
	t.Parallel()

	fix := startServer(t)
	writeWorkflow(t, fix.workflowsDir, gatedTokenName+".toml", gatedTokenTOML)

	inputs, err := structpb.NewStruct(redactedTokenInputs())
	if err != nil {
		t.Fatalf("build inputs: %v", err)
	}

	stream, err := fix.workflow.RunWorkflow(t.Context(), &cairnosv1.RunWorkflowRequest{WorkflowName: gatedTokenName, Inputs: inputs})
	if err != nil {
		t.Fatalf("RunWorkflow: %v", err)
	}

	events := collectEvents(t, stream)
	runID := events[len(events)-1].GetRun().GetRunId()

	if _, err := fix.workflow.ApproveRun(t.Context(), &cairnosv1.ApproveRunRequest{RunId: runID, Approve: true}); err != nil {
		t.Fatalf("approve of typed placeholder text = %v, want it recorded", err)
	}

	final := waitForRunStatus(t, fix, runID, statusSucceeded)
	if send := actionStatus(final, "send"); send != statusSucceeded {
		t.Fatalf("send = %q after the approve, want succeeded", send)
	}
}
