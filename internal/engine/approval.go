package engine

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/chadit/CairnOS/internal/cairnerr"
	"github.com/chadit/CairnOS/internal/store"
	"github.com/chadit/CairnOS/internal/workflow"
	"github.com/chadit/CairnOS/pkg/runner"
)

// CodeApprovalDenied marks an approval action an operator denied. It engages
// on_error and error_workflow like any action failure.
const CodeApprovalDenied = "action.approval_denied"

// detailComment carries a denier's note on the action error, so history shows
// why an approval was refused.
const detailComment = "comment"

// approvalAttempt runs a human-approval action against its decision record. No
// row yet means the gate is fresh: it persists a pending row and parks the run
// as held. A decided row resolves the action: approval succeeds with the
// decider's identity, denial fails with action.approval_denied. A still-pending
// row (a resume before deciding) re-parks without writing a second gate.
func (e *Engine) approvalAttempt(ctx context.Context, launch actionLaunch) attemptOutcome {
	action := launch.action

	// The read detaches from cancellation so a run being torn down still sees the
	// decision it already recorded, the same reason persistAction writes detached.
	decision, err := e.store.GetApproval(context.WithoutCancel(ctx), launch.runID, action.Name)
	if errors.Is(err, store.ErrApprovalNotFound) {
		return e.parkApproval(ctx, launch)
	}

	if err != nil {
		return attemptOutcome{attempts: 1, cerr: asPrecondition(fmt.Errorf("read approval gate: %w", err))}
	}

	switch decision.Status {
	case store.ApprovalApproved:
		return attemptOutcome{attempts: 1, result: runner.Result{Output: map[string]any{
			"approved": true,
			"actor":    decision.Actor,
			"comment":  decision.Comment,
		}}}
	case store.ApprovalDenied:
		return attemptOutcome{attempts: 1, cerr: deniedError(action, decision)}
	case store.ApprovalPending:
		return attemptOutcome{attempts: 1, waiting: true}
	default:
		return attemptOutcome{attempts: 1, waiting: true}
	}
}

// parkApproval records a fresh pending gate and reports waiting so the run
// parks. The message is resolved here (it can reference upstream outputs, which
// are already persisted) but validation guarantees it carries no secret, so the
// persisted gate never leaks a credential.
func (e *Engine) parkApproval(ctx context.Context, launch actionLaunch) attemptOutcome {
	message, err := e.resolveApprovalMessage(ctx, launch.action, launch.inputs, launch.outputs)
	if err != nil {
		return attemptOutcome{attempts: 1, cerr: asPrecondition(err)}
	}

	gate := &store.Approval{
		RunID:       launch.runID,
		ActionName:  launch.action.Name,
		WorkspaceID: store.WorkspaceFromContext(ctx),
		Status:      store.ApprovalPending,
		Message:     message,
	}

	if err := e.store.CreateApproval(context.WithoutCancel(ctx), gate); err != nil {
		return attemptOutcome{attempts: 1, cerr: asPrecondition(fmt.Errorf("record approval gate: %w", err))}
	}

	return attemptOutcome{attempts: 1, waiting: true}
}

// resolveApprovalMessage interpolates an approval action's message at launch
// under the same reference rules as an agent goal: a whole reference keeps its
// value rendered to text, embedded references splice scalars. An empty message
// resolves to the empty string.
func (e *Engine) resolveApprovalMessage(ctx context.Context, action *workflow.Action, inputs, outputs map[string]any) (string, error) {
	if action.Message == "" {
		return "", nil
	}

	value, err := resolveString(action.Message, e.resolver(ctx, inputs, outputs))
	if err != nil {
		return "", fmt.Errorf("approval message: %w", err)
	}

	if text, isText := value.(string); isText {
		return text, nil
	}

	rendered, err := renderScalar(value)
	if err != nil {
		return "", &cairnerr.Error{
			Code:    CodePreconditionFailed,
			Message: fmt.Sprintf("approval action %q message: %v", action.Name, err),
		}
	}

	return rendered, nil
}

// parkAction persists and returns the ActionWaiting row for a parked approval,
// so the scheduling loop quiesces the run to held. The action's
// instrumentation scope closes on this row, since the action stops executing
// until the run resumes.
func (e *Engine) parkAction(ctx context.Context, runID string, action *workflow.Action, started time.Time) *store.ActionResult {
	waiting := &store.ActionResult{
		RunID:      runID,
		ActionName: action.Name,
		Runner:     runnerLabel(action),
		Status:     store.ActionWaiting,
		StartedAt:  started,
	}

	e.persistAction(ctx, waiting)

	return waiting
}

// deniedError builds the action.approval_denied failure from a denial decision,
// naming the decider and carrying any note in Details.
func deniedError(action *workflow.Action, decision *store.Approval) *cairnerr.Error {
	actor := decision.Actor
	if actor == "" {
		actor = "an operator"
	}

	cerr := &cairnerr.Error{
		Code:    CodeApprovalDenied,
		Message: fmt.Sprintf("approval action %q was denied by %s", action.Name, actor),
	}

	if decision.Comment != "" {
		return cerr.WithDetail(detailComment, decision.Comment)
	}

	return cerr
}

// Seeding does not re-write the succeeded or skipped rows, so they stay
// byte-identical. A nil error means the resume drove the existing run. A run
// that is not held (a terminal run whose gate a failure or cancel orphaned by
// beating the park) is rejected with ErrRunNotHeld so it stays terminal.

// ResumeRun drives a held run forward after its approval was decided. It seeds
// the run's succeeded actions in memory and keeps its skipped ones skipped,
// then re-runs the parked approval, which reads its decision, and what follows
// it. The returned run is terminal, or held again when a second branch still
// awaits its own approval.
func (e *Engine) ResumeRun(ctx context.Context, held *store.Run, results []*store.ActionResult, flow *workflow.Workflow) (*store.Run, error) {
	if flow == nil {
		return nil, ErrNilWorkflow
	}

	if held == nil {
		return nil, ErrNilRun
	}

	// A terminal run must stay terminal. Seeding the DAG flips the run back to
	// running and re-fires every action that neither succeeded nor skipped, so
	// refuse anything that is not parked instead of resurrecting a run whose gate
	// outlived it.
	if held.Status != store.RunHeld {
		return nil, fmt.Errorf("%w: run %s is %s", ErrRunNotHeld, held.ID, held.Status)
	}

	if err := e.checkResumeInputs(ctx, held, results); err != nil {
		return nil, err
	}

	// Seeds without persist prime only in-memory state: the pre-park succeeded
	// rows keep their bytes, while waiting and downstream actions re-run from
	// pending.
	e.executeSeededDAG(ctx, flow, held, runSeeds{outputs: succeededSeeds(flow, results), skipped: skippedActions(flow, results)})

	return held, nil
}

// skippedActions names the held run's actions the store records as skipped,
// whether a false condition or a skipped upstream skipped them, so the resume
// keeps them skipped. An action waiting on a gate has a pending row instead and
// runs once the gate succeeds. An action absent from the current workflow is
// dropped.
func skippedActions(flow *workflow.Workflow, results []*store.ActionResult) []string {
	var skipped []string

	for _, result := range results {
		if result.Status != store.ActionSkipped {
			continue
		}

		if _, defined := flow.Actions[result.ActionName]; defined {
			skipped = append(skipped, result.ActionName)
		}
	}

	return skipped
}

// checkResumeInputs lets a held run whose stored inputs were redacted resume
// only to settle a denial. A denied gate fails and skips the actions after it,
// and actions that skipped before the hold stay skipped, while an approved gate
// would hand the actions after it the placeholder. A resume with no denied gate
// is refused too.
func (e *Engine) checkResumeInputs(ctx context.Context, held *store.Run, results []*store.ActionResult) error {
	refusal := CheckStoredInputs(held)
	if refusal == nil {
		return nil
	}

	var denied bool

	for _, result := range results {
		if result.Status != store.ActionWaiting {
			continue
		}

		decision, err := e.store.GetApproval(context.WithoutCancel(ctx), held.ID, result.ActionName)
		if err != nil {
			return fmt.Errorf("read approval gate %s: %w", result.ActionName, err)
		}

		if decision.Status == store.ApprovalApproved {
			return refusal
		}

		denied = denied || decision.Status == store.ApprovalDenied
	}

	if !denied {
		return refusal
	}

	return nil
}
