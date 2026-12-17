package api

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"strings"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	cairnosv1 "github.com/chadit/CairnOS/internal/api/gen/cairnos/v1"
	"github.com/chadit/CairnOS/internal/atomicfile"
	"github.com/chadit/CairnOS/internal/cairnerr"
	"github.com/chadit/CairnOS/internal/engine"
	"github.com/chadit/CairnOS/internal/store"
	"github.com/chadit/CairnOS/internal/workflow"
)

// defaultListLimit caps ListRuns when the request does not set one.
const defaultListLimit = 50

// workflowFileSuffix selects workflow definitions in the workflows directory.
const workflowFileSuffix = ".toml"

// savedFilePerm is the permission a saved workflow file keeps: owner
// read/write only, matching the applier's applyFilePerm precedent.
const savedFilePerm = 0o600

// cancelAckStatus acknowledges a cancel signal; the run finalizes
// asynchronously and lands in history as canceled.
const cancelAckStatus = "canceling"

// resumeAckStatus acknowledges an approval decision; the run resumes
// asynchronously and lands in history when its loop settles.
const resumeAckStatus = "resuming"

// workflowService implements cairnos.v1.WorkflowService over the run
// manager, the durable store, and the workflows directory. authenticator is
// nil when auth is disabled; approval decisions then record "local" as the
// actor, the same fallback governance audit rows use.
type workflowService struct {
	cairnosv1.UnimplementedWorkflowServiceServer

	runs          store.RunReader
	approvals     store.ApprovalStore
	versions      store.WorkflowVersionStore
	authenticator Authenticator
	manager       *Manager
	logger        *slog.Logger
	workflowsDir  string
}

// RunWorkflow starts a run by name and streams its events until the run
// finalizes. A dropped HTTP or gRPC client does not cancel the run; only
// CancelRun and server shutdown do (canceled means an operator stopped the
// run).
func (s *workflowService) RunWorkflow(req *cairnosv1.RunWorkflowRequest, stream cairnosv1.WorkflowService_RunWorkflowServer) error {
	flow, err := s.resolveRunFlow(req)
	if err != nil {
		return err
	}

	handle, err := s.manager.StreamRun(stream.Context(), flow, req.GetInputs().AsMap(), triggerAPI)
	if err != nil {
		return CanonicalStatus(err)
	}

	if err := ForwardEvents(handle, stream, protoEvent, "run event"); err != nil {
		return err
	}

	return s.sendFinished(handle, stream)
}

// GetRun fetches one run and its action results.
func (s *workflowService) GetRun(ctx context.Context, req *cairnosv1.GetRunRequest) (*cairnosv1.GetRunResponse, error) {
	run, err := s.runs.GetRun(ctx, req.GetRunId())
	if err != nil {
		return nil, RunLookupStatus(req.GetRunId(), err)
	}

	results, err := s.runs.ListActionResults(ctx, run.ID)
	if err != nil {
		return nil, CanonicalStatus(err)
	}

	actions := make([]*cairnosv1.ActionResult, 0, len(results))
	for _, result := range results {
		actions = append(actions, ProtoActionResult(result))
	}

	return &cairnosv1.GetRunResponse{Run: protoRun(run), Actions: actions}, nil
}

// ListRuns lists runs newest-first under the request filter.
func (s *workflowService) ListRuns(ctx context.Context, req *cairnosv1.ListRunsRequest) (*cairnosv1.ListRunsResponse, error) {
	limit := int(req.GetLimit())
	if limit <= 0 {
		limit = defaultListLimit
	}

	runs, err := s.runs.ListRuns(ctx, store.ListFilter{
		WorkflowName: req.GetWorkflow(),
		Status:       store.RunStatus(req.GetStatus()),
		Limit:        limit,
	})
	if err != nil {
		return nil, CanonicalStatus(err)
	}

	out := make([]*cairnosv1.Run, 0, len(runs))
	for _, run := range runs {
		out = append(out, protoRun(run))
	}

	return &cairnosv1.ListRunsResponse{Runs: out}, nil
}

// CancelRun signals an active run to stop. Runs not managed by this server
// (finished, unknown, or started elsewhere) answer with a canonical error
// instead of a silent no-op.
func (s *workflowService) CancelRun(ctx context.Context, req *cairnosv1.CancelRunRequest) (*cairnosv1.CancelRunResponse, error) {
	runID := req.GetRunId()

	if s.manager.Cancel(ctx, runID) {
		return &cairnosv1.CancelRunResponse{RunId: runID, Status: cancelAckStatus}, nil
	}

	run, err := s.runs.GetRun(ctx, runID)
	if err != nil {
		return nil, RunLookupStatus(runID, err)
	}

	if run.Status == store.RunSucceeded || run.Status == store.RunFailed || run.Status == store.RunCanceled {
		return nil, errorStatus(codes.FailedPrecondition,
			&cairnerr.Error{Code: CodeRunFinished, Message: fmt.Sprintf("run %s already finished as %s", runID, run.Status)})
	}

	return nil, errorStatus(codes.FailedPrecondition,
		&cairnerr.Error{Code: CodeRunNotManaged, Message: fmt.Sprintf("run %s was not started by this server; cancel it where it was started", runID)})
}

// ReplayRun reruns a prior run from its first failed action and streams the new
// run's events until it finalizes. A foreign run reads as not-found, the
// workflow is resolved fresh by name, and a workflow-hash mismatch is refused
// unless force is set. The replay goes through the manager, so it is watchable
// and cancelable.
func (s *workflowService) ReplayRun(req *cairnosv1.ReplayRunRequest, stream cairnosv1.WorkflowService_ReplayRunServer) error {
	ctx := stream.Context()

	prior, err := s.runs.GetRun(ctx, req.GetRunId())
	if err != nil {
		return RunLookupStatus(req.GetRunId(), err)
	}

	results, err := s.runs.ListActionResults(ctx, prior.ID)
	if err != nil {
		return CanonicalStatus(err)
	}

	flow, err := NewWorkflowResolver(s.workflowsDir, s.logger).Resolve(prior.WorkflowName)
	if err != nil {
		return err
	}

	if !req.GetForce() && flow.Hash != prior.WorkflowHash {
		return errorStatus(codes.FailedPrecondition, &cairnerr.Error{
			Code: codeReplayHashMismatch,
			Message: fmt.Sprintf("workflow %q changed since run %s (stored hash %s, current %s); replay with force to override",
				prior.WorkflowName, prior.ID, prior.WorkflowHash, flow.Hash),
		})
	}

	handle, err := s.manager.StartReplay(ctx, prior, results, flow)
	if err != nil {
		return CanonicalStatus(err)
	}

	if err := ForwardEvents(handle, stream, protoEvent, "run event"); err != nil {
		return err
	}

	return s.sendFinished(handle, stream)
}

// ValidateWorkflow parses and validates a workflow file without running it.
// Validation problems are the successful answer here (valid=false plus the
// canonical codes), not an RPC error: the caller asked whether the file is
// good, and "no, here is why" answers that question.
func (s *workflowService) ValidateWorkflow(ctx context.Context, req *cairnosv1.ValidateWorkflowRequest) (*cairnosv1.ValidateWorkflowResponse, error) {
	if err := ctx.Err(); err != nil {
		return nil, CanonicalStatus(err)
	}

	_, err := workflow.ParseInDir(req.GetToml(), s.workflowsDir)
	if err == nil {
		return &cairnosv1.ValidateWorkflowResponse{Valid: true}, nil
	}

	list, isList := errors.AsType[cairnerr.Errors](err)
	if !isList {
		return nil, CanonicalStatus(err)
	}

	problems := make([]*cairnosv1.Error, 0, len(list))
	for _, item := range list {
		problems = append(problems, ProtoError(item))
	}

	return &cairnosv1.ValidateWorkflowResponse{Valid: false, Errors: problems}, nil
}

// SaveWorkflow validates a definition and writes it into the workflows
// directory. Overwriting an existing workflow captures the prior definition in
// the version store before the write, so cairnos suggestions revert restores
// the pre-save definition with no new rollback machinery. Unlike
// ValidateWorkflow, a bad file here is an RPC error: the save refuses it and
// nothing touches disk.
func (s *workflowService) SaveWorkflow(ctx context.Context, req *cairnosv1.SaveWorkflowRequest) (*cairnosv1.SaveWorkflowResponse, error) {
	name := req.GetWorkflowName()

	if _, err := s.parseNamedDefinition(req.GetToml(), name); err != nil {
		return nil, err
	}

	path, priorHash, created, err := s.captureRollbackPoint(ctx, name)
	if err != nil {
		return nil, err
	}

	// A rename replaces the directory entry, so a hard link there never carries
	// the caller's bytes into a file outside the workflows directory. The new
	// file keeps the old one's mode and is owned by the serve user.
	mode := atomicfile.Mode{Perm: atomicfile.ExistingPerm(path, savedFilePerm)}
	writeFileErr := atomicfile.Replace(path, req.GetToml(), mode, s.logger)

	// The temp file's name means nothing to the caller, so a directory serve
	// cannot write is reported by the directory alone.
	if errors.Is(writeFileErr, fs.ErrPermission) {
		return nil, errorStatus(codes.FailedPrecondition, &cairnerr.Error{
			Code:    codeWorkflowsDirNotWritable,
			Message: fmt.Sprintf("save workflow %q: the server cannot write the workflows directory %s", name, s.workflowsDir),
		})
	}

	if writeFileErr != nil {
		return nil, errorStatus(codes.Internal, &cairnerr.Error{Code: codeInternal, Message: fmt.Sprintf("write workflow %q: %v", name, writeFileErr)})
	}

	// Reloading proves the written file loads and returns the stamped hash the
	// response reports.
	saved, err := workflow.Load(path)
	if err != nil {
		return nil, CanonicalStatus(err)
	}

	return &cairnosv1.SaveWorkflowResponse{
		WorkflowName: name,
		Hash:         saved.Hash,
		PriorHash:    priorHash,
		Created:      created,
	}, nil
}

// ApproveRun decides an approval gate on a held run, then resumes it through the
// manager. The resume is detached, so the response is only an ack and GetRun
// reports the outcome. Everything fallible resolves before the decision is
// written, so nothing strands a decided gate on a held run. A foreign run is
// not-found, never forbidden.
func (s *workflowService) ApproveRun(ctx context.Context, req *cairnosv1.ApproveRunRequest) (*cairnosv1.ApproveRunResponse, error) {
	held, err := s.runs.GetRun(ctx, req.GetRunId())
	if err != nil {
		return nil, RunLookupStatus(req.GetRunId(), err)
	}

	// A run that already finished can still own a pending gate: when a
	// failure or cancel beat the approval branch, the branch's detached write
	// left the gate behind while the run finalized. Deciding that orphaned
	// gate must not resurrect the terminal run, so refuse before touching it.
	if held.Status != store.RunHeld {
		return nil, errorStatus(codes.FailedPrecondition, &cairnerr.Error{
			Code:    codeRunNotHeld,
			Message: fmt.Sprintf("run %s is not awaiting approval (status %s)", held.ID, held.Status),
		})
	}

	actionName, err := s.resolveApprovalAction(ctx, held.ID, req.GetActionName())
	if err != nil {
		return nil, err
	}

	results, err := s.runs.ListActionResults(ctx, held.ID)
	if err != nil {
		return nil, CanonicalStatus(err)
	}

	flow, err := NewWorkflowResolver(s.workflowsDir, s.logger).Resolve(held.WorkflowName)
	if err != nil {
		return nil, err
	}

	// Unless the workflow changed during the hold, a deny fails the gate, skips
	// the actions after it, and keeps the actions that skipped before the hold
	// skipped, so only an approve is refused over a redacted input, the same
	// split ResumeRun makes.
	if req.GetApprove() {
		if err := engine.CheckStoredInputs(held); err != nil {
			return nil, CanonicalStatus(err)
		}
	}

	approvalStatus := store.ApprovalApproved
	if !req.GetApprove() {
		approvalStatus = store.ApprovalDenied
	}

	actor := actorFromContext(ctx, s.authenticator)
	if err := s.approvals.DecideApproval(ctx, held.ID, actionName, store.Decision{Status: approvalStatus, Actor: actor, Comment: req.GetComment()}); err != nil {
		return nil, approvalDecisionStatus(held.ID, actionName, err)
	}

	if err := s.startResume(ctx, decidedRun{held: held, results: results, flow: flow, actionName: actionName}); err != nil {
		return nil, err
	}

	return &cairnosv1.ApproveRunResponse{
		RunId:      held.ID,
		ActionName: actionName,
		Approved:   req.GetApprove(),
		Status:     resumeAckStatus,
	}, nil
}

// resolveApprovalAction picks the gate to decide: the named one, or the
// single pending gate when the name is omitted. Zero or several pending
// gates with no name is refused, the several case listing the pending action
// names so the caller reruns naming one, matching the CLI's semantics.
func (s *workflowService) resolveApprovalAction(ctx context.Context, runID, actionName string) (string, error) {
	if actionName != "" {
		return actionName, nil
	}

	pending, err := s.approvals.ListPendingApprovals(ctx, runID)
	if err != nil {
		return "", CanonicalStatus(err)
	}

	switch len(pending) {
	case 0:
		return "", errorStatus(codes.FailedPrecondition, &cairnerr.Error{
			Code:    codeNoPendingApproval,
			Message: fmt.Sprintf("run %s has no pending approvals", runID),
		})
	case 1:
		return pending[0].ActionName, nil
	default:
		return "", errorStatus(codes.FailedPrecondition, &cairnerr.Error{
			Code: codeApprovalAmbiguous,
			Message: fmt.Sprintf("run %s has %d pending approvals; rerun naming one of: %s",
				runID, len(pending), strings.Join(approvalActionNames(pending), ", ")),
		})
	}
}

// decidedRun is a held run whose approval was just decided: the run and its
// action results, the workflow it runs, and the gate the decision settled.
type decidedRun struct {
	held       *store.Run
	flow       *workflow.Workflow
	actionName string
	results    []*store.ActionResult
}

// startResume hands the decided run to the manager and drains its outcome in
// the background so an unattended resume failure still lands in the log. A
// run the manager is already driving is a success here, not an error: the
// decision is recorded, and resumeAfterRelease settles it if the active loop
// parked without reading it.
func (s *workflowService) startResume(ctx context.Context, run decidedRun) error {
	held := run.held

	handle, err := s.manager.StartResume(ctx, held, run.results, run.flow)
	if errors.Is(err, ErrRunActive) {
		go s.resumeAfterRelease(context.WithoutCancel(ctx), held.ID, run.actionName, run.flow)

		return nil
	}

	if err != nil {
		return CanonicalStatus(err)
	}

	go func() {
		out := <-handle.Outcome
		if out.Err != nil {
			s.logger.Error("resume after approval decision failed",
				"run_id", held.ID, logKeyError, out.Err)
		}
	}()

	return nil
}

// resumeAfterRelease waits out the loop that refused a resume, then resumes the
// run if it is still parked on the decided gate. That loop can read the gate
// before the decision lands and park after it, and nothing else wakes the run.
// The wait needs no deadline: the loop always releases, at the latest when
// shutdown cancels it.
func (s *workflowService) resumeAfterRelease(ctx context.Context, runID, actionName string, flow *workflow.Workflow) {
	<-s.manager.Released(runID)

	// Shutdown releases every loop, and the store may close next, so a waiter
	// it woke stops here instead of rereading the run and failing to resume it.
	if s.manager.isClosed() {
		s.logger.Info("skip resuming a decided run: the server is shutting down", "run_id", runID)

		return
	}

	held, err := s.runs.GetRun(ctx, runID)
	if err != nil {
		s.logger.Error("reread run after its active loop released it", "run_id", runID, logKeyError, err)

		return
	}

	results, err := s.runs.ListActionResults(ctx, runID)
	if err != nil {
		s.logger.Error("reread action results after the active loop released the run", "run_id", runID, logKeyError, err)

		return
	}

	if held.Status != store.RunHeld || !actionWaiting(results, actionName) {
		return
	}

	if err := s.startResume(ctx, decidedRun{held: held, results: results, flow: flow, actionName: actionName}); err != nil {
		s.logger.Error("resume a decision the active loop parked past", "run_id", runID, logKeyError, err)
	}
}

// actionWaiting reports whether the named action is still parked on its gate,
// which is how a decision no loop has read yet looks.
func actionWaiting(results []*store.ActionResult, actionName string) bool {
	for _, result := range results {
		if result.ActionName == actionName {
			return result.Status == store.ActionWaiting
		}
	}

	return false
}

// approvalActionNames lists the pending gates' action names for the
// ambiguity message.
func approvalActionNames(pending []*store.Approval) []string {
	names := make([]string, 0, len(pending))
	for _, gate := range pending {
		names = append(names, gate.ActionName)
	}

	return names
}

// resolveRunFlow picks the definition a run executes: the named file from the
// workflows directory for an empty toml, else the inline bytes, name-checked
// and hash-stamped before any stream event. Running unsaved needs no more scope
// than save-then-run, and neither reaches exec through allow_actions: an inline
// definition has no file, and the exec gate refuses the workflows directory.
func (s *workflowService) resolveRunFlow(req *cairnosv1.RunWorkflowRequest) (*workflow.Workflow, error) {
	if len(req.GetToml()) == 0 {
		return NewWorkflowResolver(s.workflowsDir, s.logger).Resolve(req.GetWorkflowName())
	}

	flow, err := s.parseNamedDefinition(req.GetToml(), req.GetWorkflowName())
	if err != nil {
		return nil, err
	}

	flow.Hash = flow.DefinitionHash(req.GetToml())

	return flow, nil
}

// A not-found name is a create targeting name.toml. The join is traversal-safe
// because the caller pinned name to a validated lowercase identifier. A NotFound
// from an unreadable directory also lands there, so the later write fails as
// INTERNAL rather than masking the problem here.

// captureRollbackPoint resolves the save target and, for an existing name,
// records its prior bytes in the version store first. Capturing before the write
// makes the save revertible. A target that is a symlink is refused before
// anything is recorded, since os.WriteFile would follow it out of the directory.
func (s *workflowService) captureRollbackPoint(ctx context.Context, name string) (string, string, bool, error) {
	path, priorFlow, err := NewWorkflowResolver(s.workflowsDir, s.logger).ResolvePath(name)
	if err != nil && status.Code(err) != codes.NotFound {
		return "", "", false, err
	}

	if err != nil {
		path = filepath.Join(s.workflowsDir, name+workflowFileSuffix)
	}

	if info, lstatErr := os.Lstat(path); lstatErr == nil && info.Mode()&fs.ModeSymlink != 0 {
		return "", "", false, errorStatus(codes.FailedPrecondition, &cairnerr.Error{
			Code:    codeWorkflowSymlink,
			Message: fmt.Sprintf("workflow %q is saved at %s, which is a symlink; replace it with a regular file to save through the API", name, path),
		})
	}

	if priorFlow == nil {
		return path, "", true, nil
	}

	// Saving the same (hash, workflow) twice is a store-level no-op, so
	// re-saving identical bytes is safe (the applier's captureVersion shape).
	// The stored text is the file Load hashed, from the same read. The hash
	// also covers any stdin_file includes, which the text names but does not
	// hold.
	if err := s.versions.SaveWorkflowVersion(ctx, &store.WorkflowVersion{
		Hash:           priorFlow.Hash,
		WorkflowName:   name,
		DefinitionTOML: string(priorFlow.Source()),
	}); err != nil {
		return "", "", false, CanonicalStatus(err)
	}

	return path, priorFlow.Hash, false, nil
}

// parseNamedDefinition parses definition bytes and requires its name to match
// the path param. A parse failure returns the INVALID_ARGUMENT list
// ValidateWorkflow reports. A mismatch answers api.workflow_name_mismatch, or a
// save could strand a file under a name the client never used and an inline run
// execute under the wrong identity. stdin_file resolves in the workflows dir.
func (s *workflowService) parseNamedDefinition(toml []byte, name string) (*workflow.Workflow, error) {
	flow, err := workflow.ParseInDir(toml, s.workflowsDir)
	if err != nil {
		return nil, CanonicalStatus(err)
	}

	if flow.Name != name {
		return nil, errorStatus(codes.InvalidArgument, &cairnerr.Error{
			Code:    codeWorkflowNameMismatch,
			Message: fmt.Sprintf("definition name %q does not match workflow name %q in the request path", flow.Name, name),
		})
	}

	return flow, nil
}

// ForwardEvents relays a watched run's started and action events to stream,
// each converted by toMessage, until the manager closes the channel. The
// terminal event is skipped because the caller composes it from the run record,
// so a dropped hook event can never truncate the stream's ending. kind names
// the message in a send failure.
func ForwardEvents[T any](handle *RunHandle, stream grpc.ServerStreamingServer[T], toMessage func(*engine.Event) *T, kind string) error {
	for evt := range handle.Events {
		if evt.Type == engine.EventRunFinished {
			continue
		}

		if err := stream.Send(toMessage(&evt)); err != nil {
			// The client went away; the run keeps going and the channel
			// drains via the manager's buffer-and-drop dispatch.
			return fmt.Errorf("send %s: %w", kind, err)
		}
	}

	return nil
}

// sendFinished waits for the terminal run record and sends the closing
// run_finished event carrying the full run snapshot.
func (*workflowService) sendFinished(handle *RunHandle, stream cairnosv1.WorkflowService_RunWorkflowServer) error {
	out := <-handle.Outcome
	if out.Err != nil {
		return CanonicalStatus(out.Err)
	}

	final := &cairnosv1.RunEvent{
		RunId: out.Run.ID,
		Type:  cairnosv1.RunEventType_RUN_EVENT_TYPE_RUN_FINISHED,
		Run:   protoRun(out.Run),
		Error: ProtoError(out.Run.Error),
	}

	if err := stream.Send(final); err != nil {
		return fmt.Errorf("send run finished event: %w", err)
	}

	return nil
}

// approvalDecisionStatus classifies a failed gate decision. The store settles
// a gate in one guarded statement, so a name that was never declared and a
// gate another decision already settled both come back as not-found; without
// this the caller's own mistake would surface as INTERNAL.
func approvalDecisionStatus(runID, actionName string, err error) error {
	if errors.Is(err, store.ErrApprovalNotFound) {
		return errorStatus(codes.NotFound, &cairnerr.Error{
			Code: codeApprovalNotFound,
			Message: fmt.Sprintf("run %s has no pending approval %q: the action is not an approval gate, or the gate is already decided",
				runID, actionName),
		})
	}

	return CanonicalStatus(err)
}

// RunLookupStatus classifies a store GetRun failure: a missing run becomes
// NotFound with the api.run_not_found code, anything else maps through
// CanonicalStatus.
func RunLookupStatus(runID string, err error) error {
	if errors.Is(err, store.ErrRunNotFound) {
		return errorStatus(codes.NotFound, &cairnerr.Error{Code: codeRunNotFound, Message: "no run " + runID})
	}

	return CanonicalStatus(err)
}
