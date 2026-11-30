package engine_test

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"sync"
	"time"

	"github.com/chadit/CairnOS/internal/cairnerr"
	"github.com/chadit/CairnOS/internal/engine"
	"github.com/chadit/CairnOS/internal/store"
	"github.com/chadit/CairnOS/internal/workflow"
	"github.com/chadit/CairnOS/pkg/runner"
)

// Sentinels for the fakes.
var (
	errRunNotFound      = errors.New("run not found")
	errSecretNotFound   = errors.New("secret not found")
	errWorkflowNotFound = errors.New("workflow not found")
)

// fakeStore is an in-memory stand-in for the store roles the engine takes and
// the pause and spend reads its governance gate makes. The engine writing
// against this fake proves the interface seam: nothing in the engine may
// depend on the SQLite implementation.
type fakeStore struct {
	runs        map[string]*store.Run
	results     map[string]map[string]*store.ActionResult
	transitions map[string][]store.ActionStatus
	pauses      map[string]*store.WorkflowPause
	approvals   map[string]*store.Approval
	mu          sync.Mutex
}

func newFakeStore() *fakeStore {
	return &fakeStore{
		runs:        map[string]*store.Run{},
		results:     map[string]map[string]*store.ActionResult{},
		transitions: map[string][]store.ActionStatus{},
		pauses:      map[string]*store.WorkflowPause{},
		approvals:   map[string]*store.Approval{},
	}
}

// CreateRun implements store.RunWriter. It honors cancellation the way the
// sqlite and postgres stores do, so a caller that passes a canceled context
// here fails in tests exactly as it would against a real database.
func (f *fakeStore) CreateRun(ctx context.Context, run *store.Run) error {
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("insert run %s: %w", run.ID, err)
	}

	f.mu.Lock()
	defer f.mu.Unlock()

	copied := *run
	f.runs[run.ID] = &copied

	return nil
}

// UpdateRunStatus implements store.RunWriter, stamping timestamps the way the
// real store does.
func (f *fakeStore) UpdateRunStatus(_ context.Context, id string, status store.RunStatus, runErr *cairnerr.Error) error {
	f.mu.Lock()
	defer f.mu.Unlock()

	run, exists := f.runs[id]
	if !exists {
		return fmt.Errorf("%w: %s", errRunNotFound, id)
	}

	run.Status = status
	run.Error = runErr

	if status == store.RunRunning && run.StartedAt.IsZero() {
		run.StartedAt = time.Now()
	}

	if status == store.RunSucceeded || status == store.RunFailed || status == store.RunCanceled {
		run.FinishedAt = time.Now()
	}

	return nil
}

// GetRun implements store.RunReader.
func (f *fakeStore) GetRun(_ context.Context, id string) (*store.Run, error) {
	f.mu.Lock()
	defer f.mu.Unlock()

	run, exists := f.runs[id]
	if !exists {
		return nil, fmt.Errorf("%w: %s", errRunNotFound, id)
	}

	copied := *run

	return &copied, nil
}

// ListRuns implements store.RunReader.
func (f *fakeStore) ListRuns(_ context.Context, filter store.ListFilter) ([]*store.Run, error) {
	f.mu.Lock()
	defer f.mu.Unlock()

	out := make([]*store.Run, 0, len(f.runs))

	for _, id := range slices.Sorted(maps.Keys(f.runs)) {
		run := f.runs[id]
		if filter.WorkflowName != "" && run.WorkflowName != filter.WorkflowName {
			continue
		}

		if filter.Status != "" && run.Status != filter.Status {
			continue
		}

		copied := *run
		out = append(out, &copied)
	}

	return out, nil
}

// UpsertActionResult implements store.RunWriter, recording every transition so
// tests can assert the full lifecycle was persisted.
func (f *fakeStore) UpsertActionResult(_ context.Context, result *store.ActionResult) error {
	f.mu.Lock()
	defer f.mu.Unlock()

	byName, exists := f.results[result.RunID]
	if !exists {
		byName = map[string]*store.ActionResult{}
		f.results[result.RunID] = byName
	}

	copied := *result
	byName[result.ActionName] = &copied

	key := result.RunID + "/" + result.ActionName
	f.transitions[key] = append(f.transitions[key], result.Status)

	return nil
}

// ListActionResults implements store.RunReader, sorted by action name.
func (f *fakeStore) ListActionResults(_ context.Context, runID string) ([]*store.ActionResult, error) {
	f.mu.Lock()
	defer f.mu.Unlock()

	byName := f.results[runID]

	out := make([]*store.ActionResult, 0, len(byName))

	for _, name := range slices.Sorted(maps.Keys(byName)) {
		copied := *byName[name]
		out = append(out, &copied)
	}

	return out, nil
}

// SetWorkflowPause records a pause flag so a governance test can pause a
// workflow the way the pause command does.
func (f *fakeStore) SetWorkflowPause(_ context.Context, pause *store.WorkflowPause) error {
	f.mu.Lock()
	defer f.mu.Unlock()

	copied := *pause
	f.pauses[pause.WorkflowName] = &copied

	return nil
}

// ClearWorkflowPause removes a pause flag the way the resume command does.
func (f *fakeStore) ClearWorkflowPause(_ context.Context, workflowName string) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()

	_, existed := f.pauses[workflowName]
	delete(f.pauses, workflowName)

	return existed, nil
}

// GetWorkflowPause implements engine.PauseChecker, reporting whether the
// workflow is paused for the engine's pause check.
func (f *fakeStore) GetWorkflowPause(_ context.Context, workflowName string) (*store.WorkflowPause, bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()

	pause, exists := f.pauses[workflowName]
	if !exists {
		return nil, false, nil
	}

	copied := *pause

	return &copied, true, nil
}

// SpendSince implements engine.BudgetChecker, summing cost across this fake's
// action rows whose run was created at or after since.
func (f *fakeStore) SpendSince(_ context.Context, workflowName string, since time.Time) (float64, error) {
	f.mu.Lock()
	defer f.mu.Unlock()

	var spend float64

	for runID, byName := range f.results {
		run, exists := f.runs[runID]
		if !exists || run.WorkflowName != workflowName || run.CreatedAt.Before(since) {
			continue
		}

		for _, result := range byName {
			spend += result.Usage.CostUSD
		}
	}

	return spend, nil
}

// approvalKey keys one gate by run and action.
func approvalKey(runID, actionName string) string {
	return runID + "/" + actionName
}

// CreateApproval implements store.ApprovalStore, defaulting workspace, status,
// and timestamp the way the real backends do.
func (f *fakeStore) CreateApproval(ctx context.Context, approval *store.Approval) error {
	f.mu.Lock()
	defer f.mu.Unlock()

	copied := *approval

	if copied.WorkspaceID == "" {
		copied.WorkspaceID = store.WorkspaceFromContext(ctx)
	}

	if copied.Status == "" {
		copied.Status = store.ApprovalPending
	}

	if copied.CreatedAt.IsZero() {
		copied.CreatedAt = time.Now()
	}

	f.approvals[approvalKey(approval.RunID, approval.ActionName)] = &copied

	return nil
}

// GetApproval implements store.ApprovalStore, scoped to the request workspace.
func (f *fakeStore) GetApproval(ctx context.Context, runID, actionName string) (*store.Approval, error) {
	f.mu.Lock()
	defer f.mu.Unlock()

	approval, exists := f.approvals[approvalKey(runID, actionName)]
	if !exists || approval.WorkspaceID != store.WorkspaceFromContext(ctx) {
		return nil, fmt.Errorf("%w: %s/%s", store.ErrApprovalNotFound, runID, actionName)
	}

	copied := *approval

	return &copied, nil
}

// ListPendingApprovals implements store.ApprovalStore, ordered by action name.
func (f *fakeStore) ListPendingApprovals(ctx context.Context, runID string) ([]*store.Approval, error) {
	f.mu.Lock()
	defer f.mu.Unlock()

	workspace := store.WorkspaceFromContext(ctx)

	var out []*store.Approval

	for _, key := range slices.Sorted(maps.Keys(f.approvals)) {
		approval := f.approvals[key]
		if approval.RunID != runID || approval.WorkspaceID != workspace || approval.Status != store.ApprovalPending {
			continue
		}

		copied := *approval
		out = append(out, &copied)
	}

	return out, nil
}

// DecideApproval implements store.ApprovalStore, moving a pending gate once.
func (f *fakeStore) DecideApproval(ctx context.Context, runID, actionName string, decision store.Decision) error {
	f.mu.Lock()
	defer f.mu.Unlock()

	approval, exists := f.approvals[approvalKey(runID, actionName)]
	if !exists || approval.WorkspaceID != store.WorkspaceFromContext(ctx) || approval.Status != store.ApprovalPending {
		return fmt.Errorf("%w: %s/%s", store.ErrApprovalNotFound, runID, actionName)
	}

	approval.Status = decision.Status
	approval.Actor = decision.Actor
	approval.Comment = decision.Comment
	approval.DecidedAt = time.Now()

	return nil
}

// runCount reports how many runs were ever created.
func (f *fakeStore) runCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()

	return len(f.runs)
}

// storedRun returns a copy of one run row, or nil when absent.
func (f *fakeStore) storedRun(id string) *store.Run {
	f.mu.Lock()
	defer f.mu.Unlock()

	run, exists := f.runs[id]
	if !exists {
		return nil
	}

	copied := *run

	return &copied
}

// storedAction returns a copy of one action row, or nil when absent.
func (f *fakeStore) storedAction(runID, name string) *store.ActionResult {
	f.mu.Lock()
	defer f.mu.Unlock()

	result, exists := f.results[runID][name]
	if !exists {
		return nil
	}

	copied := *result

	return &copied
}

// transitionsFor returns every persisted status for one action, in order.
func (f *fakeStore) transitionsFor(runID, name string) []store.ActionStatus {
	f.mu.Lock()
	defer f.mu.Unlock()

	return slices.Clone(f.transitions[runID+"/"+name])
}

// eventSink collects every emitted engine event. The mutex matters: the
// engine fires the hook from scheduling and worker goroutines.
type eventSink struct {
	seen []engine.Event
	mu   sync.Mutex
}

func (s *eventSink) collect(evt *engine.Event) {
	s.mu.Lock()
	defer s.mu.Unlock()

	s.seen = append(s.seen, *evt)
}

func (s *eventSink) events() []engine.Event {
	s.mu.Lock()
	defer s.mu.Unlock()

	return slices.Clone(s.seen)
}

// statusesFor returns the transition statuses one action emitted, in order.
func (s *eventSink) statusesFor(action string) []string {
	s.mu.Lock()
	defer s.mu.Unlock()

	var statuses []string

	for _, evt := range s.seen {
		if evt.Type == engine.EventActionTransition && evt.Action == action {
			statuses = append(statuses, evt.Status)
		}
	}

	return statuses
}

// fakeAgentExecutor scripts the engine's agent seam: ValidateAction returns
// a canned error and Execute returns a canned result or error while
// capturing the resolved action and task it received.
type fakeAgentExecutor struct {
	validateErr error
	execErr     error
	gotAction   *workflow.Action
	gotTask     *runner.Task
	result      runner.Result
	mu          sync.Mutex
}

var _ engine.AgentExecutor = (*fakeAgentExecutor)(nil)

// ValidateAction implements engine.AgentExecutor.
func (f *fakeAgentExecutor) ValidateAction(_ *workflow.Action) error {
	return f.validateErr
}

// Execute implements engine.AgentExecutor.
func (f *fakeAgentExecutor) Execute(_ context.Context, action *workflow.Action, task *runner.Task) (runner.Result, error) {
	f.mu.Lock()
	defer f.mu.Unlock()

	f.gotAction = action
	f.gotTask = task

	return f.result, f.execErr
}

// captured returns the action and task the last Execute call received.
func (f *fakeAgentExecutor) captured() (*workflow.Action, *runner.Task) {
	f.mu.Lock()
	defer f.mu.Unlock()

	return f.gotAction, f.gotTask
}

// fakeWorkflowSource is a map-backed engine.WorkflowSource: it resolves a child
// workflow-call target by name from a fixed set of parsed workflows, so a
// workflow-call action runs a real child run without touching the filesystem.
type fakeWorkflowSource struct {
	flows map[string]*workflow.Workflow
}

var _ engine.WorkflowSource = (*fakeWorkflowSource)(nil)

// Resolve implements engine.WorkflowSource.
func (f *fakeWorkflowSource) Resolve(name string) (*workflow.Workflow, error) {
	flow, exists := f.flows[name]
	if !exists {
		return nil, fmt.Errorf("%w: %s", errWorkflowNotFound, name)
	}

	return flow, nil
}

// fakeSecrets is a map-backed SecretSource.
type fakeSecrets struct {
	values map[string]string
}

func (f *fakeSecrets) Get(_ context.Context, name string) (string, error) {
	value, exists := f.values[name]
	if !exists {
		return "", fmt.Errorf("%w: %s", errSecretNotFound, name)
	}

	return value, nil
}

// recorder collects action names in completion order through a local_fn, so
// ordering tests observe real execution rather than store timestamps.
type recorder struct {
	names []string
	mu    sync.Mutex
}

func (r *recorder) record(_ context.Context, task *runner.Task) (any, error) {
	r.mu.Lock()
	defer r.mu.Unlock()

	r.names = append(r.names, task.ActionName)

	return task.ActionName, nil
}

func (r *recorder) order() []string {
	r.mu.Lock()
	defer r.mu.Unlock()

	return slices.Clone(r.names)
}

// paramSink captures the fully resolved params one action received, and the
// definition its task carried.
type paramSink struct {
	params     map[string]any
	definition []runner.DefinitionFile
	mu         sync.Mutex
}

func (p *paramSink) capture(_ context.Context, task *runner.Task) (any, error) {
	p.mu.Lock()
	defer p.mu.Unlock()

	p.params = maps.Clone(task.Params)
	p.definition = task.Definition

	return "captured", nil
}

func (p *paramSink) seenDefinition() []runner.DefinitionFile {
	p.mu.Lock()
	defer p.mu.Unlock()

	return p.definition
}

func (p *paramSink) snapshot() map[string]any {
	p.mu.Lock()
	defer p.mu.Unlock()

	return p.params
}
