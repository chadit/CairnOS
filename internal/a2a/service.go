package a2a

import (
	"context"
	"fmt"

	"github.com/chadit/CairnOS/internal/api"
	a2av1 "github.com/chadit/CairnOS/internal/api/gen/cairnos/a2a/v1"
	cairnosv1 "github.com/chadit/CairnOS/internal/api/gen/cairnos/v1"
	"github.com/chadit/CairnOS/internal/cairnerr"
	"github.com/chadit/CairnOS/internal/store"
)

// triggerA2A marks runs started over A2A in run history, the value reserved
// for this protocol (store.Run.Trigger: cli|schedule|api|a2a|webhook).
const triggerA2A = "a2a"

// defaultListLimit caps ListTasks when the request sets no limit, matching the
// WorkflowService ListRuns default so the two list surfaces behave alike.
const defaultListLimit = 50

// cancelAckState acknowledges a cancel signal; the task finalizes
// asynchronously and lands in history as canceled.
const cancelAckState = a2av1.TaskState_TASK_STATE_RUNNING

// Service implements cairnos.a2a.v1.A2AService by translating the A2A task
// vocabulary onto CairnOS runs and reusing the run manager, the workflow
// resolver, and the durable store. It owns no engine of its own.
type Service struct {
	a2av1.UnimplementedA2AServiceServer

	manager  *api.Manager
	resolver *api.WorkflowResolver
	store    store.RunReader

	// bridge runs the conversational half (chat.go). Nil means chat is off on
	// this node and SendMessage answers FailedPrecondition.
	bridge BridgeHandler
}

// ServiceConfig carries the collaborators the A2A service handlers run on.
type ServiceConfig struct {
	// Manager is the shared run manager the task handlers start runs through.
	Manager *api.Manager

	// Resolver resolves workflow references against the node's workflows
	// directory.
	Resolver *api.WorkflowResolver

	// Store is the run store the task handlers read back from.
	Store store.RunReader

	// Bridge is the chat core SendMessage runs turns through. Nil leaves the
	// task surface working and the conversational one refusing.
	Bridge BridgeHandler
}

// NewService wires the adapter over its collaborators.
func NewService(cfg *ServiceConfig) *Service {
	return &Service{manager: cfg.Manager, resolver: cfg.Resolver, store: cfg.Store, bridge: cfg.Bridge}
}

// CreateTask starts a run and returns without waiting; TaskUpdates streams
// progress. The run detaches from the request context, so a dropped client
// does not kill it.
//
// The task is composed from the request and new run id, not read back:
// StartWatched returns before CreateRun finishes persisting, so a GetRun
// would race that write.
func (s *Service) CreateTask(ctx context.Context, req *a2av1.CreateTaskRequest) (*a2av1.CreateTaskResponse, error) {
	flow, err := s.resolver.Resolve(req.GetSkill())
	if err != nil {
		return nil, fmt.Errorf("create task: %w", err)
	}

	runID, err := s.manager.StartWatched(ctx, flow, req.GetParams().AsMap(), triggerA2A)
	if err != nil {
		return nil, fmt.Errorf("create task: %w", api.CanonicalStatus(err))
	}

	task := &a2av1.Task{
		TaskId: runID,
		Skill:  req.GetSkill(),
		State:  a2av1.TaskState_TASK_STATE_RUNNING,
		Params: req.GetParams(),
	}

	return &a2av1.CreateTaskResponse{
		Task:         task,
		ClientTaskId: req.GetClientTaskId(),
	}, nil
}

// GetTask reads one task's current state plus its action results, backed by
// the store's GetRun and ListActionResults.
func (s *Service) GetTask(ctx context.Context, req *a2av1.GetTaskRequest) (*a2av1.GetTaskResponse, error) {
	run, err := s.store.GetRun(ctx, req.GetTaskId())
	if err != nil {
		return nil, fmt.Errorf("get task: %w", api.RunLookupStatus(req.GetTaskId(), err))
	}

	results, err := s.store.ListActionResults(ctx, run.ID)
	if err != nil {
		return nil, fmt.Errorf("get task: %w", api.CanonicalStatus(err))
	}

	actions := make([]*cairnosv1.ActionResult, 0, len(results))
	for _, result := range results {
		actions = append(actions, api.ProtoActionResult(result))
	}

	return &a2av1.GetTaskResponse{Task: taskFromRun(run), Actions: actions}, nil
}

// ListTasks lists tasks newest-first under the request filter, backed by
// ListRuns. The skill filter narrows by workflow name and the state filter by
// run status.
func (s *Service) ListTasks(ctx context.Context, req *a2av1.ListTasksRequest) (*a2av1.ListTasksResponse, error) {
	limit := int(req.GetLimit())
	if limit <= 0 {
		limit = defaultListLimit
	}

	runs, err := s.store.ListRuns(ctx, store.ListFilter{
		WorkflowName: req.GetSkill(),
		Status:       runStatusFilter(req.GetState()),
		Limit:        limit,
	})
	if err != nil {
		return nil, fmt.Errorf("list tasks: %w", api.CanonicalStatus(err))
	}

	tasks := make([]*a2av1.Task, 0, len(runs))
	for _, run := range runs {
		tasks = append(tasks, taskFromRun(run))
	}

	return &a2av1.ListTasksResponse{Tasks: tasks}, nil
}

// CancelTask signals an in-flight task to stop, backed by CancelRun. A task
// not managed by this node (finished, unknown, or started elsewhere) answers
// with a canonical error instead of a silent no-op, matching CancelRun.
func (s *Service) CancelTask(ctx context.Context, req *a2av1.CancelTaskRequest) (*a2av1.CancelTaskResponse, error) {
	taskID := req.GetTaskId()

	if s.manager.Cancel(ctx, taskID) {
		return &a2av1.CancelTaskResponse{TaskId: taskID, State: cancelAckState}, nil
	}

	run, err := s.store.GetRun(ctx, taskID)
	if err != nil {
		return nil, fmt.Errorf("cancel task: %w", api.RunLookupStatus(taskID, err))
	}

	if isTerminal(run.Status) {
		return nil, fmt.Errorf("cancel task: %w", api.CanonicalStatus(&cairnerr.Error{Code: api.CodeRunFinished, Message: fmt.Sprintf("run %s already finished as %s", taskID, string(run.Status))}))
	}

	return nil, fmt.Errorf("cancel task: %w", api.CanonicalStatus(&cairnerr.Error{Code: api.CodeRunNotManaged, Message: fmt.Sprintf("run %s was not started by this server; cancel it where it was started", taskID)}))
}

// TaskUpdates streams one task's run and action events until it finalizes,
// backed by the run event stream. CreateTask started the run without a
// watcher, so this method attaches to the run's live events through the
// manager and replays nothing; a consumer that wants the full stream calls
// TaskUpdates as part of, or right after, CreateTask.
func (s *Service) TaskUpdates(req *a2av1.TaskUpdatesRequest, stream a2av1.A2AService_TaskUpdatesServer) error {
	handle, watching := s.manager.Watch(stream.Context(), req.GetTaskId())
	if !watching {
		return s.sendTerminalSnapshot(stream.Context(), req.GetTaskId(), stream)
	}

	if err := api.ForwardEvents(handle, stream, taskUpdateFromEvent, "task update"); err != nil {
		return fmt.Errorf("stream task updates: %w", err)
	}

	return sendFinished(handle, stream)
}

// sendTerminalSnapshot answers TaskUpdates for a task the manager no longer
// watches: the run already finished, so the stream carries one finished update
// built from the stored record instead of live events. A missing run surfaces
// as the canonical NotFound.
func (s *Service) sendTerminalSnapshot(ctx context.Context, taskID string, stream a2av1.A2AService_TaskUpdatesServer) error {
	run, err := s.store.GetRun(ctx, taskID)
	if err != nil {
		return fmt.Errorf("load finished task: %w", api.RunLookupStatus(taskID, err))
	}

	final := &a2av1.TaskUpdate{
		TaskId: run.ID,
		Type:   a2av1.TaskUpdateType_TASK_UPDATE_TYPE_FINISHED,
		Task:   taskFromRun(run),
		Error:  api.ProtoError(run.Error),
	}

	if err := stream.Send(final); err != nil {
		return fmt.Errorf("send task finished update: %w", err)
	}

	return nil
}

// sendFinished waits for the terminal run record and sends the closing
// finished update carrying the full task snapshot, composed from the record
// instead of a hook event so a dropped event can never truncate the ending.
func sendFinished(handle *api.RunHandle, stream a2av1.A2AService_TaskUpdatesServer) error {
	out := <-handle.Outcome
	if out.Err != nil {
		return fmt.Errorf("finish task: %w", api.CanonicalStatus(out.Err))
	}

	final := &a2av1.TaskUpdate{
		TaskId: out.Run.ID,
		Type:   a2av1.TaskUpdateType_TASK_UPDATE_TYPE_FINISHED,
		Task:   taskFromRun(out.Run),
		Error:  api.ProtoError(out.Run.Error),
	}

	if err := stream.Send(final); err != nil {
		return fmt.Errorf("send task finished update: %w", err)
	}

	return nil
}

// isTerminal reports whether a run status is one of the three final states, so
// CancelTask can tell "already done" from "not mine to cancel".
func isTerminal(status store.RunStatus) bool {
	return status == store.RunSucceeded || status == store.RunFailed || status == store.RunCanceled
}
