package engine

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"slices"
	"sync"
	"time"

	"github.com/chadit/CairnOS/internal/cairnerr"
	"github.com/chadit/CairnOS/internal/store"
	"github.com/chadit/CairnOS/internal/workflow"
)

// depsResult classifies an action's upstream state at scheduling time.
type depsResult int

const (
	// depsWaiting means at least one upstream action has not finished.
	depsWaiting depsResult = iota
	// depsSucceeded means every upstream action succeeded.
	depsSucceeded
	// depsBlocked means an upstream action failed or was skipped, so this
	// action can never run and must be skipped; skip propagates downstream
	// the same way under halt and continue.
	depsBlocked
)

// actionEvent is one worker's terminal report back to the scheduling loop.
// The worker persists its own terminal row; the loop only updates scheduling
// state from the event.
type actionEvent struct {
	output any
	cerr   *cairnerr.Error
	name   string
	status store.ActionStatus
}

// runExec is the in-memory state of one run. The scheduling loop goroutine
// owns every mutable field; workers communicate only through the events
// channel, so no lock guards the maps.
type runExec struct {
	outputs   map[string]any
	cancelRun context.CancelFunc
	run       *store.Run
	inputs    map[string]any
	sem       chan struct{}
	statuses  map[string]store.ActionStatus
	flow      *workflow.Workflow
	events    chan actionEvent
	eng       *Engine
	firstErr  *cairnerr.Error
	seeds     map[string]any

	// firstErrAction names the action behind firstErr, so an error-workflow
	// fire can report which stage failed. It stays empty when the run fails
	// without an action failure, such as a run timeout.
	firstErrAction string

	order        []string
	wg           sync.WaitGroup
	persistSeeds bool
}

// runSeeds are the actions whose output a run already knows (replay, resume),
// keyed by action name. The loop treats each as succeeded and never launches
// it. persist true gives those actions a persisted succeeded row (a replay's new
// run); false primes only in-memory state so the original run's rows stay
// byte-identical (a resume). The zero value seeds nothing.
type runSeeds struct {
	outputs map[string]any

	// skipped names the actions a resume keeps skipped, so a condition decided
	// before the hold is not checked again. Their stored rows already say
	// skipped, so nothing is written for them.
	skipped []string
	persist bool
}

// newRunExec builds the scheduling state for one run, with every action
// pending and a semaphore sized to the engine's concurrency cap. seeds
// pre-populates the actions whose output is already known. The run's stored
// inputs are the validated set every action resolves against.
func (e *Engine) newRunExec(flow *workflow.Workflow, run *store.Run, cancelRun context.CancelFunc, seeds runSeeds) *runExec {
	statuses := make(map[string]store.ActionStatus, len(flow.Actions))
	for name := range flow.Actions {
		statuses[name] = store.ActionPending
	}

	for _, name := range seeds.skipped {
		statuses[name] = store.ActionSkipped
	}

	return &runExec{
		eng:          e,
		flow:         flow,
		run:          run,
		inputs:       run.Inputs,
		order:        slices.Sorted(maps.Keys(flow.Actions)),
		statuses:     statuses,
		outputs:      make(map[string]any, len(flow.Actions)),
		seeds:        seeds.outputs,
		persistSeeds: seeds.persist,
		cancelRun:    cancelRun,
		events:       make(chan actionEvent),
		sem:          make(chan struct{}, e.cfg.MaxConcurrentActions),
	}
}

// seed moves the run to running and persists a pending row for every action,
// so a crash before the first launch still leaves a complete picture. A seeded
// action is primed succeeded instead, so the loop carries its output forward
// without ever launching it, and an action a resume keeps skipped keeps the
// row it has.
func (x *runExec) seed(ctx context.Context) {
	x.run.StartedAt = time.Now()
	x.run.Status = store.RunRunning
	x.eng.persistRunStatus(ctx, x.run.ID, store.RunRunning, nil)
	x.eng.emit(&Event{RunID: x.run.ID, Type: EventRunStarted, Status: string(store.RunRunning)})

	for _, name := range x.order {
		if output, seeded := x.seeds[name]; seeded {
			x.seedAction(ctx, name, output)

			continue
		}

		if x.statuses[name] == store.ActionSkipped {
			continue
		}

		x.eng.persistAction(ctx, &store.ActionResult{
			RunID:      x.run.ID,
			ActionName: name,
			Runner:     runnerLabel(x.flow.Actions[name]),
			Status:     store.ActionPending,
		})
	}
}

// seedAction primes a seeded action's output into scheduling state so the loop
// treats it as already succeeded. A persisted seed (replay) also writes the
// succeeded row stamped with the run it was carried from; an in-memory seed
// (resume) writes nothing, because the original run's succeeded row already
// exists and must stay byte-identical.
func (x *runExec) seedAction(ctx context.Context, name string, output any) {
	x.statuses[name] = store.ActionSucceeded
	x.outputs[name] = output

	if !x.persistSeeds {
		return
	}

	x.eng.persistAction(ctx, &store.ActionResult{
		RunID:      x.run.ID,
		ActionName: name,
		Runner:     runnerLabel(x.flow.Actions[name]),
		Status:     store.ActionSucceeded,
		Output:     output,
		Meta:       map[string]string{metaReplayedFrom: x.run.ParentRunID},
		FinishedAt: time.Now(),
	})
}

// loop implements the scheduling algorithm: launch every ready
// action, wait for a terminal event, apply it, and reschedule, until every
// action is terminal.
func (x *runExec) loop(ctx context.Context) {
	x.scheduleReady(ctx)

	// The loop runs until every action is terminal, with one exception: nothing
	// in flight but an action parked on a human decision quiesces the run, and
	// the break lets finalize settle it as held. Every in-flight branch still
	// reports first, since inFlight stays true until the last worker's event
	// lands.
	for !x.allTerminal() {
		if !x.inFlight() {
			break
		}

		evt := <-x.events
		x.applyEvent(ctx, evt)
		x.scheduleReady(ctx)
	}

	x.wg.Wait()
}

// inFlight reports whether any action is launched and still owes a terminal
// event, so the loop keeps receiving until the last worker reports. An approval
// that parks reports ActionWaiting and stops being in flight, which is how a run
// reaches quiescence and parks.
func (x *runExec) inFlight() bool {
	for _, status := range x.statuses {
		switch status {
		case store.ActionReady, store.ActionRunning:
			return true
		case store.ActionPending, store.ActionWaiting, store.ActionSucceeded, store.ActionFailed, store.ActionSkipped:
		}
	}

	return false
}

// anyWaiting reports whether an action is parked waiting on a human decision,
// the signal outcome reads to finalize a quiesced run as held.
func (x *runExec) anyWaiting() bool {
	for _, status := range x.statuses {
		if status == store.ActionWaiting {
			return true
		}
	}

	return false
}

// finalize settles the run's terminal state: canceled when the caller's
// context was canceled or, for a workflow-call child, when a deadline it
// inherited from its caller passed; failed on its own run timeout or any failed
// action; and succeeded when every action ended succeeded or skipped.
func (x *runExec) finalize(parent, runCtx context.Context) {
	status, runErr := x.outcome(parent, runCtx)

	x.eng.persistRunStatus(runCtx, x.run.ID, status, runErr)

	x.run.Status = status
	x.run.Error = runErr

	// A held run is parked, not finished: leave FinishedAt zero so the in-memory
	// run matches the store, which never stamps finished_at for a non-terminal
	// status.
	if status != store.RunHeld {
		x.run.FinishedAt = time.Now()
	}

	x.eng.emit(&Event{
		RunID:       x.run.ID,
		ParentRunID: x.enclosingRunID(),
		Type:        EventRunFinished,
		Status:      string(status),
		Err:         runErr,
	})
}

// enclosingRunID names the run this one runs inside, which only a
// workflow-call child has. A replay's ParentRunID names the run it reruns, and
// an error run's the failed run behind it. Both of those ended before this run
// started, so neither reports one.
func (x *runExec) enclosingRunID() string {
	if x.run.Trigger != triggerWorkflow {
		return ""
	}

	return x.run.ParentRunID
}

// outcome picks the terminal run state. Operator cancellation wins over
// everything so history can tell it apart from a timeout, which is a failure.
func (x *runExec) outcome(parent, runCtx context.Context) (store.RunStatus, *cairnerr.Error) {
	switch {
	case errors.Is(parent.Err(), context.Canceled):
		return store.RunCanceled, &cairnerr.Error{
			Code:    CodeCanceled,
			Message: "the run was canceled",
		}
	case errors.Is(runCtx.Err(), context.DeadlineExceeded):
		return x.deadlineOutcome(parent, runCtx)
	case x.firstErr != nil:
		return store.RunFailed, x.firstErr
	case x.anyWaiting():
		// Cancel and failure win above; a run that only quiesced on a pending
		// approval parks as held, carrying no error since it has not failed.
		return store.RunHeld, nil
	default:
		return store.RunSucceeded, nil
	}
}

// deadlineOutcome settles a run a deadline ended. The run's own timeout makes
// it a failed run timeout. A deadline it inherited, which parent carries, makes
// a workflow-call child canceled by the run that called it, whose own line
// then speaks for both. A run with no caller run fails on that deadline.
func (x *runExec) deadlineOutcome(parent, runCtx context.Context) (store.RunStatus, *cairnerr.Error) {
	inherited, hasInherited := parent.Deadline()
	effective, _ := runCtx.Deadline()

	switch {
	case !hasInherited || effective.Before(inherited):
		return store.RunFailed, &cairnerr.Error{
			Code:    CodeRunTimeout,
			Message: fmt.Sprintf("the run exceeded its %s timeout", x.flow.Timeout),
		}
	case x.run.Trigger == triggerWorkflow:
		return store.RunCanceled, &cairnerr.Error{
			Code:    CodeCanceled,
			Message: fmt.Sprintf("run %s, which called this one, reached its deadline and stopped it", x.run.ParentRunID),
		}
	default:
		return store.RunFailed, &cairnerr.Error{
			Code:    CodeRunTimeout,
			Message: "the run reached a deadline its caller set",
		}
	}
}

// scheduleReady sweeps pending actions until a sweep changes nothing, so a
// skip propagates transitively downstream in one call.
func (x *runExec) scheduleReady(ctx context.Context) {
	for x.scheduleOnce(ctx) {
	}
}

// scheduleOnce makes one pass over pending actions, reporting whether any
// action changed state.
func (x *runExec) scheduleOnce(ctx context.Context) bool {
	var changed bool

	for _, name := range x.order {
		if x.statuses[name] != store.ActionPending {
			continue
		}

		switch x.depsState(x.flow.Actions[name]) {
		case depsWaiting:
		case depsBlocked:
			x.markSkipped(ctx, name, "an upstream action failed or was skipped")

			changed = true
		case depsSucceeded:
			x.activate(ctx, name)

			changed = true
		}
	}

	return changed
}

// depsState reduces an action's upstream statuses to one scheduling answer.
func (x *runExec) depsState(action *workflow.Action) depsResult {
	state := depsSucceeded

	for _, dep := range action.DependsOn {
		switch x.statuses[dep] {
		case store.ActionFailed, store.ActionSkipped:
			return depsBlocked
		case store.ActionSucceeded:
		case store.ActionPending, store.ActionReady, store.ActionRunning, store.ActionWaiting:
			// A parked (waiting) upstream is not terminal, so a downstream action
			// cannot proceed until the approval resumes and it succeeds.
			state = depsWaiting
		default:
			state = depsWaiting
		}
	}

	return state
}

// activate evaluates the action's condition at readiness time, then either
// skips it (false), fails it (evaluation error), or launches it.
func (x *runExec) activate(ctx context.Context, name string) {
	action := x.flow.Actions[name]

	if action.CondExpr != nil {
		pass, err := workflow.EvalBool(action.CondExpr, x.eng.resolver(ctx, x.inputs, x.outputs))
		if err != nil {
			x.failBeforeLaunch(ctx, name, asPrecondition(err))

			return
		}

		if !pass {
			x.markSkipped(ctx, name, "its condition evaluated false")

			return
		}
	}

	x.launch(ctx, action)
}

// launch marks the action ready and hands it to a worker goroutine. The
// outputs snapshot is safe because every upstream is already terminal.
func (x *runExec) launch(ctx context.Context, action *workflow.Action) {
	x.statuses[action.Name] = store.ActionReady
	x.eng.persistAction(ctx, &store.ActionResult{
		RunID:      x.run.ID,
		ActionName: action.Name,
		Runner:     runnerLabel(action),
		Status:     store.ActionReady,
	})

	snapshot := maps.Clone(x.outputs)

	x.wg.Go(func() {
		x.work(ctx, action, snapshot)
	})
}

// work is one worker goroutine: it waits for a semaphore slot (the engine's
// concurrency cap), runs the action, and reports the terminal event. A run
// that ends while the action still waits skips it, since it never started.
func (x *runExec) work(ctx context.Context, action *workflow.Action, snapshot map[string]any) {
	select {
	case x.sem <- struct{}{}:
	case <-ctx.Done():
		x.events <- x.eng.skipUnstarted(ctx, x.run.ID, action)

		return
	}

	defer func() { <-x.sem }()

	x.events <- x.eng.runAction(ctx, actionLaunch{runID: x.run.ID, action: action, inputs: x.inputs, outputs: snapshot})
}

// applyEvent folds one worker's terminal report into scheduling state.
func (x *runExec) applyEvent(ctx context.Context, evt actionEvent) {
	x.statuses[evt.name] = evt.status

	switch evt.status {
	case store.ActionSucceeded:
		x.outputs[evt.name] = evt.output
	case store.ActionFailed:
		x.noteFailure(ctx, evt.name, evt.cerr)
	case store.ActionWaiting, store.ActionSkipped, store.ActionPending, store.ActionReady, store.ActionRunning:
		// An approval worker that parked reports waiting, and a worker whose run
		// ended before it started reports skipped; the status update above is all
		// the bookkeeping either needs, and workers never report the other
		// non-terminal states
	default:
	}
}

// noteFailure records the first failure as the run error and, under halt,
// cancels in-flight actions and skips everything still pending. name is the
// failing action, kept alongside firstErr so an error-workflow fire can name
// the stage that failed.
func (x *runExec) noteFailure(ctx context.Context, name string, cerr *cairnerr.Error) {
	if x.firstErr == nil {
		x.firstErr = cerr
		x.firstErrAction = name
	}

	if x.flow.OnError != workflow.OnErrorHalt {
		return
	}

	x.cancelRun()
	x.skipPending(ctx, "the run halted after an action failed")
}

// failBeforeLaunch persists a failure that happened before the runner was
// called, such as a condition that could not evaluate.
func (x *runExec) failBeforeLaunch(ctx context.Context, name string, cerr *cairnerr.Error) {
	x.statuses[name] = store.ActionFailed

	result := &store.ActionResult{
		RunID:      x.run.ID,
		ActionName: name,
		Runner:     runnerLabel(x.flow.Actions[name]),
		Status:     store.ActionFailed,
		Error:      cerr,
		FinishedAt: time.Now(),
	}

	x.eng.persistAction(ctx, result)
	x.eng.cfg.Instrumentation.ActionSettled(ctx, result)
	x.noteFailure(ctx, name, cerr)
}

// markSkipped persists a skip with its reason, so history shows why the
// action correctly did not run.
func (x *runExec) markSkipped(ctx context.Context, name, reason string) {
	x.statuses[name] = store.ActionSkipped

	result := &store.ActionResult{
		RunID:      x.run.ID,
		ActionName: name,
		Runner:     runnerLabel(x.flow.Actions[name]),
		Status:     store.ActionSkipped,
		Error: &cairnerr.Error{
			Code:    CodeActionSkipped,
			Message: fmt.Sprintf("action %q skipped: %s", name, reason),
		},
		FinishedAt: time.Now(),
	}

	x.eng.persistAction(ctx, result)
	x.eng.cfg.Instrumentation.ActionSettled(ctx, result)
}

// skipPending skips every action that has not been handed to a worker yet.
func (x *runExec) skipPending(ctx context.Context, reason string) {
	for _, name := range x.order {
		if x.statuses[name] == store.ActionPending {
			x.markSkipped(ctx, name, reason)
		}
	}
}

// allTerminal reports whether every action reached a terminal state.
func (x *runExec) allTerminal() bool {
	for _, status := range x.statuses {
		switch status {
		case store.ActionSucceeded, store.ActionFailed, store.ActionSkipped:
		case store.ActionPending, store.ActionReady, store.ActionRunning, store.ActionWaiting:
			return false
		default:
			return false
		}
	}

	return true
}

// executeSeededDAG runs a created run to completion: it derives the run
// context from the workflow timeout, seeds any pre-known action outputs,
// drives the scheduling loop, and finalizes the run record. seeds pass
// straight through to newRunExec, so a replay carries a prior run's succeeded
// outputs forward without re-invoking their runners.
func (e *Engine) executeSeededDAG(ctx context.Context, flow *workflow.Workflow, run *store.Run, seeds runSeeds) {
	// Stamp the call context every action inherits: this run owns any child a
	// workflow-call action spawns, so it becomes the child's parent, and this
	// run's name extends the ancestry chain the depth cap prints. A root run
	// starts from the zero callInfo; a workflow-call child inherits the depth
	// and ancestry the caller set.
	incoming := callInfoFrom(ctx)
	ctx = context.WithValue(ctx, callInfoKey{}, callInfo{
		parentRunID: run.ID,
		depth:       incoming.depth,
		ancestry:    append(slices.Clone(incoming.ancestry), flow.Name),
	})

	runCtx, cancelRun := runContext(ctx, flow.Timeout)
	defer cancelRun()

	exec := e.newRunExec(flow, run, cancelRun, seeds)

	// The instrumented context is the one every action inherits, so the
	// run scope (span, metric labels) parents the whole tree; finalize runs
	// inside the scope so it closes on the terminal status and error.
	e.cfg.Instrumentation.InRun(runCtx, run, func(scopedCtx context.Context) {
		exec.seed(scopedCtx)
		exec.loop(scopedCtx)
		exec.finalize(ctx, scopedCtx)
	})

	// finalize already persisted the terminal status, so the error-workflow
	// fire runs after every watcher has seen the failure and cannot race a
	// one-shot process exit. It reads exec.firstErrAction to name the stage
	// that failed.
	e.fireErrorWorkflow(ctx, flow, run, exec.firstErrAction)
}

// triggerError marks a run created by an error-workflow fire. A run already
// carrying this trigger never fires its own error workflow, the n8n loop guard.
const triggerError = "error"

// fireErrorWorkflow runs a failed run's declared error_workflow to completion,
// synchronously, before executeSeededDAG returns. Only a failed run fires, and
// only when it was not itself an error run. The fire never alters the original
// run's terminal state: a missing source, an unresolvable name, a rejection, or
// a failing error run each log at error level and return.
func (e *Engine) fireErrorWorkflow(ctx context.Context, flow *workflow.Workflow, run *store.Run, failedAction string) {
	if run.Status != store.RunFailed || run.Trigger == triggerError || flow.ErrorWorkflow == "" {
		return
	}

	if e.cfg.Workflows == nil {
		slog.Error("error workflow not fired: no workflow source configured on the engine",
			logKeyRunID, run.ID, logKeyWorkflow, flow.Name, "error_workflow", flow.ErrorWorkflow)

		return
	}

	child, err := e.cfg.Workflows.Resolve(flow.ErrorWorkflow)
	if err != nil {
		slog.Error("error workflow not fired: resolve failed",
			logKeyRunID, run.ID, logKeyWorkflow, flow.Name, "error_workflow", flow.ErrorWorkflow, logKeyError, err)

		return
	}

	// WithoutCancel detaches the fire from a timed-out or canceled parent so the
	// error run still reports; it copies context values, keeping the ancestry
	// key the child inherits and the parent_run_id this run stamped.
	fireCtx := context.WithoutCancel(ctx)

	childRun, err := e.RunWorkflow(fireCtx, child, failureInputs(child, run, failedAction), triggerError)
	if err != nil {
		slog.Error("error workflow rejected before any run record",
			logKeyRunID, run.ID, "error_workflow", child.Name, logKeyError, err)

		return
	}

	if childRun.Status != store.RunSucceeded {
		slog.Error("error workflow did not succeed",
			logKeyRunID, run.ID, "error_run_id", childRun.ID, "status", string(childRun.Status), logKeyError, childRun.Error)
	}
}

// failureInputs builds the failure-context inputs an error workflow receives,
// keeping only the keys it declares because validateInputs rejects unknown
// ones. An error workflow declaring none of them gets an empty map.
func failureInputs(child *workflow.Workflow, run *store.Run, failedAction string) map[string]any {
	full := failureContext(run, failedAction)

	inputs := make(map[string]any, len(full))

	for key, value := range full {
		if _, declared := child.Inputs[key]; declared {
			inputs[key] = value
		}
	}

	return inputs
}

// failureContext is the full set of fields an error workflow may declare out of
// its failed parent: the run id, the workflow name, the action that failed, and
// the canonical code and message behind the failure.
func failureContext(run *store.Run, failedAction string) map[string]any {
	var code, message string

	if run.Error != nil {
		code = run.Error.Code
		message = run.Error.Message
	}

	return map[string]any{
		fieldRunID:      run.ID,
		"workflow":      run.WorkflowName,
		"failed_action": failedAction,
		"error_code":    code,
		"error_message": message,
	}
}

// persistAction writes one action transition. The write context is detached
// from cancellation so a canceled or timed-out run still records its final
// states; a store failure is logged rather than crashing the run, since the
// in-memory state keeps driving scheduling. Every persisted transition also
// reaches the event hook, so API stream consumers see exactly what history
// records.
func (e *Engine) persistAction(ctx context.Context, result *store.ActionResult) {
	if err := e.store.UpsertActionResult(context.WithoutCancel(ctx), result); err != nil {
		slog.Error("persist action result",
			logKeyRunID, result.RunID,
			"action_name", result.ActionName,
			"status", string(result.Status),
			logKeyError, err)
	}

	e.emit(&Event{
		RunID:   result.RunID,
		Type:    EventActionTransition,
		Action:  result.ActionName,
		Status:  string(result.Status),
		Attempt: result.Attempt,
		Err:     result.Error,
	})
}

// persistRunStatus writes one run transition, detached from cancellation for
// the same reason as persistAction.
func (e *Engine) persistRunStatus(ctx context.Context, id string, status store.RunStatus, runErr *cairnerr.Error) {
	if err := e.store.UpdateRunStatus(context.WithoutCancel(ctx), id, status, runErr); err != nil {
		slog.Error("persist run status", logKeyRunID, id, "status", string(status), logKeyError, err)
	}
}

// runContext layers the workflow's whole-run timeout onto the caller's
// context. The cancel func doubles as the halt signal for in-flight actions.
func runContext(ctx context.Context, timeout time.Duration) (context.Context, context.CancelFunc) {
	if timeout > 0 {
		return context.WithTimeout(ctx, timeout)
	}

	return context.WithCancel(ctx)
}

// runnerLabel names what executes the action for persisted rows: the runner
// for task actions, the driver for agent actions.
func runnerLabel(action *workflow.Action) string {
	if action.Kind == workflow.KindAgent {
		return action.Driver
	}

	return action.Runner
}
