package engine_test

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/chadit/CairnOS/internal/engine"
	"github.com/chadit/CairnOS/internal/reliability"
	"github.com/chadit/CairnOS/internal/runner/builtins"
	"github.com/chadit/CairnOS/internal/store"
	"github.com/chadit/CairnOS/internal/workflow"
	"github.com/chadit/CairnOS/pkg/runner"
)

// Local functions the breaker cases call. All of them run on the local_fn
// runner, so every run below shares one breaker.
const (
	fnHold    = "hold"
	fnSucceed = "succeed"
	fnProbe   = "probe"
	fnFlaky   = "flaky"
)

// oneStepTOML runs a single local_fn step that calls the function at the %s
// slot.
const oneStepTOML = `
[workflow]
name = "one_step"

[action.work]
runner = "local_fn"
params = { fn = "%s" }
`

// startTimeout bounds the wait for a held step to start, so a run that never
// reaches its step fails the case instead of hanging it.
const startTimeout = 30 * time.Second

// handoffSlots gives each signal and outcome channel one slot, so a held step
// or a finished run hands over its value and moves on even when the case is
// not reading yet, or failed before it could.
const handoffSlots = 1

// errServiceDown is the real failure fnBoom returns, the kind the breaker counts.
var errServiceDown = errors.New("the service is down")

// breakerFuncs holds a step until its run ends, fails one outright, and lets
// one succeed. started gets one value each time a held step begins.
func breakerFuncs(started chan<- struct{}) map[string]builtins.Func {
	return map[string]builtins.Func{
		fnHold: func(ctx context.Context, _ *runner.Task) (any, error) {
			started <- struct{}{}

			<-ctx.Done()

			return nil, ctx.Err()
		},
		fnBoom: func(context.Context, *runner.Task) (any, error) {
			return nil, errServiceDown
		},
		fnSucceed: func(context.Context, *runner.Task) (any, error) {
			return outputOK, nil
		},
	}
}

// TestCanceledRunsLeaveTheBreakerClosed cancels enough runs on one runner to
// cross the breaker's threshold had they counted as failures. The next run on
// that runner is still accepted, while the same number of real failures opens
// the breaker and turns the next run away.
func TestCanceledRunsLeaveTheBreakerClosed(t *testing.T) {
	t.Parallel()

	const endings = 3

	for _, tt := range []struct {
		name     string
		wantCode string
		cancel   bool
	}{
		{name: "canceled runs", cancel: true},
		{name: "failed runs", wantCode: engine.CodeCircuitOpen},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			cfg := baseConfig()
			cfg.Breaker = reliability.BreakerConfig{
				FailureThreshold: 0.5, Window: time.Minute, MinRequests: endings, Cooldown: time.Minute,
			}

			started := make(chan struct{}, handoffSlots)
			eng, _ := newTestEngine(t, cfg, breakerFuncs(started))

			for range endings {
				if tt.cancel {
					wantRunStatus(t, cancelOnceStarted(t, eng, fnHold, started), store.RunCanceled)

					continue
				}

				wantRunStatus(t, mustRun(t, eng, parseFlow(t, fmt.Sprintf(oneStepTOML, fnBoom)), nil), store.RunFailed)
			}

			next := mustRun(t, eng, parseFlow(t, fmt.Sprintf(oneStepTOML, fnSucceed)), nil)

			if tt.wantCode == "" {
				wantRunStatus(t, next, store.RunSucceeded)

				return
			}

			wantRunStatus(t, next, store.RunFailed)
			wantErrCode(t, next.Error, tt.wantCode)
		})
	}
}

// TestCanceledProbeLeavesTheRunnerUsable cancels the one run a half-open
// breaker lets through as its probe. The breaker stays half-open instead of
// reopening, and the next run becomes the new probe and closes it, with no
// admin reset.
func TestCanceledProbeLeavesTheRunnerUsable(t *testing.T) {
	t.Parallel()

	const cooldown = 50 * time.Millisecond

	cfg := baseConfig()
	cfg.Breaker = reliability.BreakerConfig{
		FailureThreshold: 0.5, Window: time.Minute, MinRequests: 1, Cooldown: cooldown,
	}

	started := make(chan struct{}, handoffSlots)
	eng, _ := newTestEngine(t, cfg, breakerFuncs(started))
	breaker := eng.Breakers().Get(builtins.LocalFnName)

	wantRunStatus(t, mustRun(t, eng, parseFlow(t, fmt.Sprintf(oneStepTOML, fnBoom)), nil), store.RunFailed)

	if state := breaker.State(); state != reliability.StateOpen {
		t.Fatalf("breaker = %v after a failed run, want OPEN", state)
	}

	// The breaker admits a probe only once its cooldown has passed.
	<-time.After(cooldown)

	wantRunStatus(t, cancelOnceStarted(t, eng, fnHold, started), store.RunCanceled)

	if state := breaker.State(); state != reliability.StateHalfOpen {
		t.Fatalf("breaker = %v after the canceled probe, want HALF_OPEN", state)
	}

	wantRunStatus(t, mustRun(t, eng, parseFlow(t, fmt.Sprintf(oneStepTOML, fnSucceed)), nil), store.RunSucceeded)

	if state := breaker.State(); state != reliability.StateClosed {
		t.Fatalf("breaker = %v after the next run succeeded, want CLOSED", state)
	}
}

// TestCanceledCallKeepsAnotherCallsProbe covers the reviewer's case. Call A
// starts while the breaker is closed, the breaker opens and cools down, and B
// goes through as the half-open probe. Canceling A must not free B's slot, so
// a third run is still turned away until B settles the breaker.
func TestCanceledCallKeepsAnotherCallsProbe(t *testing.T) {
	t.Parallel()

	const cooldown = 50 * time.Millisecond

	cfg := baseConfig()
	cfg.Breaker = reliability.BreakerConfig{
		FailureThreshold: 0.5, Window: time.Minute, MinRequests: 1, Cooldown: cooldown,
	}

	started := make(chan struct{}, handoffSlots)
	probeStarted := make(chan struct{}, handoffSlots)
	release := make(chan struct{})

	funcs := breakerFuncs(started)
	funcs[fnProbe] = func(ctx context.Context, _ *runner.Task) (any, error) {
		probeStarted <- struct{}{}

		select {
		case <-release:
			return outputOK, nil
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}

	eng, _ := newTestEngine(t, cfg, funcs)
	breaker := eng.Breakers().Get(builtins.LocalFnName)

	ctxA, cancelA := context.WithCancel(t.Context())
	defer cancelA()

	doneA := startRun(ctxA, t, eng, fnHold)
	waitStarted(t, started, doneA)

	wantRunStatus(t, mustRun(t, eng, parseFlow(t, fmt.Sprintf(oneStepTOML, fnBoom)), nil), store.RunFailed)

	// The breaker admits a probe only once its cooldown has passed.
	<-time.After(cooldown)

	doneB := startRun(t.Context(), t, eng, fnProbe)
	waitStarted(t, probeStarted, doneB)

	cancelA()
	wantRunStatus(t, finishedRun(t, doneA), store.RunCanceled)

	turnedAway := mustRun(t, eng, parseFlow(t, fmt.Sprintf(oneStepTOML, fnSucceed)), nil)
	wantRunStatus(t, turnedAway, store.RunFailed)
	wantErrCode(t, turnedAway.Error, engine.CodeCircuitOpen)

	close(release)
	wantRunStatus(t, finishedRun(t, doneB), store.RunSucceeded)

	if state := breaker.State(); state != reliability.StateClosed {
		t.Fatalf("breaker = %v after the probe succeeded, want CLOSED", state)
	}
}

// flakyStepTOML runs one idempotent step whose retry waits a minute between
// attempts, so a cancel after the first failure lands in that wait.
const flakyStepTOML = `
[workflow]
name = "flaky_step"

[action.work]
runner = "local_fn"
idempotent = true
params = { fn = "flaky" }

[action.work.retry]
max_attempts = 3
backoff = "constant"
base_delay = "1m"
`

// TestFailureBeforeACancelStillCounts covers a call that failed for a real
// reason and was then canceled during the retry wait. The failure reaches the
// breaker, which opens and turns the next run away, because only a call the
// cancel itself ended is left out.
func TestFailureBeforeACancelStillCounts(t *testing.T) {
	t.Parallel()

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	cfg := baseConfig()
	cfg.Breaker = reliability.BreakerConfig{
		FailureThreshold: 0.5, Window: time.Minute, MinRequests: 1, Cooldown: time.Minute,
	}
	cfg.Instrumentation = cancelAfterFailedCall{cancel: cancel}

	funcs := breakerFuncs(make(chan struct{}, handoffSlots))
	funcs[fnFlaky] = func(context.Context, *runner.Task) (any, error) {
		return nil, &runner.Error{Class: runner.ClassTransient, Code: "local_fn.flaky", Message: "the service blinked"}
	}

	eng, _ := newTestEngine(t, cfg, funcs)

	run, err := eng.RunWorkflow(ctx, parseFlow(t, flakyStepTOML), nil, triggerCLI)
	if err != nil {
		t.Fatalf("RunWorkflow: %v", err)
	}

	wantRunStatus(t, run, store.RunCanceled)

	next := mustRun(t, eng, parseFlow(t, fmt.Sprintf(oneStepTOML, fnSucceed)), nil)
	wantRunStatus(t, next, store.RunFailed)
	wantErrCode(t, next.Error, engine.CodeCircuitOpen)
}

// cancelAfterFailedCall is instrumentation that cancels the run once a runner
// call returns an error. The engine has already judged that attempt by then,
// so the cancel lands in the retry wait that follows a real failure.
type cancelAfterFailedCall struct {
	cancel context.CancelFunc
}

func (cancelAfterFailedCall) InRun(ctx context.Context, _ *store.Run, work func(context.Context)) {
	work(ctx)
}

func (cancelAfterFailedCall) InAction(
	ctx context.Context, _ *workflow.Action, work func(context.Context) *store.ActionResult,
) *store.ActionResult {
	return work(ctx)
}

func (cancelAfterFailedCall) ActionSettled(context.Context, *store.ActionResult) {}

func (c cancelAfterFailedCall) InCall(
	ctx context.Context, _ *engine.Call, work func(context.Context) (runner.Result, error),
) (runner.Result, error) {
	result, err := work(ctx)
	if err != nil {
		c.cancel()
	}

	return result, err
}

func (cancelAfterFailedCall) BudgetSpend(context.Context, string, float64, float64) {}

func (cancelAfterFailedCall) BudgetExceeded(context.Context, string, string) {}

// finished is one run's outcome as startRun reports it.
type finished struct {
	err error
	run *store.Run
}

// startRun starts a one-step workflow that calls the function named funcName
// and reports its outcome on the returned channel once it ends.
func startRun(ctx context.Context, t *testing.T, eng *engine.Engine, funcName string) <-chan finished {
	t.Helper()

	done := make(chan finished, handoffSlots)
	flow := parseFlow(t, fmt.Sprintf(oneStepTOML, funcName))

	go func() {
		run, err := eng.RunWorkflow(ctx, flow, nil, triggerCLI)
		done <- finished{run: run, err: err}
	}()

	return done
}

// waitStarted fails unless a held step reports on started before its run ends.
func waitStarted(t *testing.T, started <-chan struct{}, done <-chan finished) {
	t.Helper()

	select {
	case <-started:
	case got := <-done:
		t.Fatalf("run ended before its step started: %v", got.err)
	case <-time.After(startTimeout):
		t.Fatalf("step did not start within %v", startTimeout)
	}
}

// finishedRun waits for a run startRun began and returns its record.
func finishedRun(t *testing.T, done <-chan finished) *store.Run {
	t.Helper()

	got := <-done
	if got.err != nil {
		t.Fatalf("RunWorkflow: %v", got.err)
	}

	return got.run
}

// cancelOnceStarted runs a one-step workflow that calls the function named
// funcName and cancels the run once its step has started, then returns the
// finished run.
func cancelOnceStarted(t *testing.T, eng *engine.Engine, funcName string, started <-chan struct{}) *store.Run {
	t.Helper()

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	done := startRun(ctx, t, eng, funcName)
	waitStarted(t, started, done)
	cancel()

	return finishedRun(t, done)
}
