package engine

import (
	"context"

	"github.com/chadit/CairnOS/internal/store"
	"github.com/chadit/CairnOS/internal/workflow"
	"github.com/chadit/CairnOS/pkg/runner"
)

// ExecutionInstrumentation follows a run through its actions and runner calls,
// the hooks that build the run -> action -> runner.call span tree. Each In
// hook opens its scope, calls work exactly once with a context that carries
// the scope, and closes the scope before it returns.
type ExecutionInstrumentation interface {
	// InRun runs work, the whole run from running to terminal, inside the
	// run scope. The scope reads run's status and error once work returns.
	InRun(ctx context.Context, run *store.Run, work func(context.Context))

	// InAction runs work, one executing action, inside its scope under the
	// run scope carried by ctx, and returns the row work returns: the
	// terminal row, or the waiting row of a parked approval. Actions that
	// never execute go through ActionSettled instead.
	InAction(ctx context.Context, action *workflow.Action, work func(context.Context) *store.ActionResult) *store.ActionResult

	// ActionSettled records an action that reached a terminal state without
	// executing: a skip, a pre-launch failure, or a missing agent executor.
	// Counters move; no span opens, so duration views stay honest.
	ActionSettled(ctx context.Context, result *store.ActionResult)

	// InCall runs work, one runner.call attempt, inside its scope under the
	// action scope in ctx, and returns work's result and error unchanged.
	InCall(ctx context.Context, call *Call, work func(context.Context) (runner.Result, error)) (runner.Result, error)
}

// BudgetInstrumentation receives the budget gate's spend readings and breaches.
type BudgetInstrumentation interface {
	// BudgetSpend records a workflow's accumulated spend against its limit for
	// the current period, feeding the cairnos_budget_spend_usd gauge. The
	// engine calls it whenever a budgeted run is evaluated, so the gauge
	// reflects the latest computed spend.
	BudgetSpend(ctx context.Context, workflowName string, spend, limitUSD float64)

	// BudgetExceeded records one budget-limit breach, feeding the
	// cairnos_budget_exceeded_total counter labeled by the action taken
	// (pause or warn).
	BudgetExceeded(ctx context.Context, workflowName, action string)
}

// Instrumentation observes execution milestones so the telemetry layer can
// build its spans and budget metrics without the engine importing a telemetry
// SDK. Implementations must be concurrency-safe and return promptly: every
// hook sits on the hot path.
type Instrumentation interface {
	ExecutionInstrumentation
	BudgetInstrumentation
}

// Call identifies one runner.call attempt for instrumentation.
type Call struct {
	Runner string
	Action string

	// BreakerState is the runner's circuit position when the call launched.
	BreakerState string

	// Attempt is zero-based, so retries show as attempt 1 and up.
	Attempt int
}

// nopInstrumentation is the default when Config.Instrumentation is nil: the
// engine pays one interface call per milestone and nothing else. With no
// telemetry wired there is no counter or gauge to move, so the settle and
// budget hooks have empty bodies.
type nopInstrumentation struct{}

// InRun implements Instrumentation.
func (nopInstrumentation) InRun(ctx context.Context, _ *store.Run, work func(context.Context)) {
	work(ctx)
}

// InAction implements Instrumentation.
func (nopInstrumentation) InAction(ctx context.Context, _ *workflow.Action, work func(context.Context) *store.ActionResult) *store.ActionResult {
	return work(ctx)
}

func (nopInstrumentation) ActionSettled(context.Context, *store.ActionResult) {}

// InCall implements Instrumentation.
func (nopInstrumentation) InCall(ctx context.Context, _ *Call, work func(context.Context) (runner.Result, error)) (runner.Result, error) {
	return work(ctx)
}

func (nopInstrumentation) BudgetSpend(context.Context, string, float64, float64) {}

func (nopInstrumentation) BudgetExceeded(context.Context, string, string) {}
