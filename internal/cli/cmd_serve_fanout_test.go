package cli_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/chadit/CairnOS/internal/api"
	"github.com/chadit/CairnOS/internal/cairnerr"
	"github.com/chadit/CairnOS/internal/cli"
	"github.com/chadit/CairnOS/internal/config"
	"github.com/chadit/CairnOS/internal/engine"
	"github.com/chadit/CairnOS/internal/environ"
	"github.com/chadit/CairnOS/internal/nettest"
	"github.com/chadit/CairnOS/internal/notify"
	"github.com/chadit/CairnOS/internal/reliability"
	"github.com/chadit/CairnOS/internal/runner/builtins"
	"github.com/chadit/CairnOS/internal/scheduler"
	"github.com/chadit/CairnOS/internal/store"
	"github.com/chadit/CairnOS/internal/store/sqlite"
	"github.com/chadit/CairnOS/internal/workflow"
	"github.com/chadit/CairnOS/pkg/runner"
)

const fanoutTestWorkflow = "wf"

// errBreakerStep is what the step that trips the breaker fails with.
var errBreakerStep = errors.New("breaker step failed")

// fanoutCaptureServer answers every webhook POST 204 and pushes the decoded
// content string onto the returned channel, so a test sees exactly what a
// producer fanned out.
func fanoutCaptureServer(t *testing.T) (*nettest.Fake, chan string) {
	t.Helper()

	bodies := make(chan string, postCaptureSize)

	server := nettest.New(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, err := io.ReadAll(r.Body)
		if err != nil {
			t.Errorf("read webhook body: %v", err)
		}

		var payload struct {
			Content string `json:"content"`
		}

		if err := json.Unmarshal(raw, &payload); err != nil {
			t.Errorf("decode webhook body %q: %v", raw, err)
		}

		bodies <- payload.Content

		w.WriteHeader(http.StatusNoContent)
	}))

	return server, bodies
}

// drainFanout starts the fan-out drainer on a canceled-on-cleanup context.
func drainFanout(t *testing.T, fanout *notify.Fanout) context.Context {
	t.Helper()

	ctx, cancel := context.WithCancel(t.Context())
	done := cli.StartFanout(ctx, fanout)

	t.Cleanup(func() {
		cancel()
		<-done
	})

	return ctx
}

// discordEnv stages the webhook URL the Discord sink is built from. It is a
// credential, so BuildFanout reads it from the environment only, and handing one
// over per case is what lets two cases hold different URLs at once.
func discordEnv(webhook string) environ.Lookup {
	return environ.Map(map[string]string{cli.NotifyDiscordWebhookEnv: webhook})
}

// assertNoSecondPost fails if a second body arrives, proving a producer emitted
// exactly one line.
func assertNoSecondPost(t *testing.T, bodies <-chan string) {
	t.Helper()

	select {
	case got := <-bodies:
		t.Fatalf("a second line posted unexpectedly: %q", got)
	case <-time.After(100 * time.Millisecond):
	}
}

// TestReauthOnHoldRoutesHeldByteIdentical proves the default ["held"] config
// routes a held alert through the fan-out with a body byte-identical to the
// direct Notify path, so serve keeps today's re-auth hold message.
func TestReauthOnHoldRoutesHeldByteIdentical(t *testing.T) {
	t.Parallel()

	server, bodies := fanoutCaptureServer(t)

	cfg := config.Default()
	logger := slog.New(slog.DiscardHandler)

	fanout := cli.BuildFanout(&cfg, nil, discordEnv(server.URL), logger, server.Transport())
	if fanout == nil {
		t.Fatal("cli.BuildFanout returned nil with the webhook env set")
	}

	onHold := cli.NewReauthOnHold(fanout, logger)
	if onHold == nil {
		t.Fatal("cli.NewReauthOnHold returned nil with the default held event selected")
	}

	ctx := drainFanout(t, fanout)

	const remediation = "run: faketool login"

	item := &scheduler.WorkItem{ID: "wi-1", DedupKey: "sched-9|2026-07-04T00:00:00Z"}
	// A code whose tool is not a known re-auth provider keeps Account empty, so
	// the expected line does not depend on the test host's credential files.
	onHold(ctx, item, &runner.Error{
		Class:   runner.ClassNeedsReauth,
		Code:    "faketool.needs_reauth",
		Message: remediation,
	})

	want := notify.ReauthAlert{
		DedupKey:    item.DedupKey,
		Tool:        "faketool",
		Remediation: remediation,
	}.Message()

	select {
	case got := <-bodies:
		if got != want {
			t.Fatalf("held line = %q, want byte-identical %q", got, want)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for the held alert to post")
	}
}

// TestReauthOnHoldNilWhenHeldDeselected proves an operator who drops "held" from
// the event set gets no held callback, so the hold path is only logged and
// counted.
func TestReauthOnHoldNilWhenHeldDeselected(t *testing.T) {
	t.Parallel()

	logger := slog.New(slog.DiscardHandler)
	fanout := notify.NewFanout(logger, notify.Sink{
		Poster: notify.NewDiscordNotifierOver("http://example.invalid", nil),
		Events: []string{config.NotifyEventRunFailed},
	})

	if onHold := cli.NewReauthOnHold(fanout, logger); onHold != nil {
		t.Fatal("cli.NewReauthOnHold returned a callback with held deselected")
	}

	if onHold := cli.NewReauthOnHold(nil, logger); onHold != nil {
		t.Fatal("cli.NewReauthOnHold returned a callback with the fan-out off")
	}
}

// TestWrapRunFailedFanoutEmitsOnFailedFinish proves the OnEvent wrapper always
// dispatches and emits a run_failed line only on a failed run finish, naming the
// run and its error.
func TestWrapRunFailedFanoutEmitsOnFailedFinish(t *testing.T) {
	t.Parallel()

	server, bodies := fanoutCaptureServer(t)
	logger := slog.New(slog.DiscardHandler)
	fanout := notify.NewFanout(logger, notify.Sink{
		Poster: notify.NewDiscordNotifierOver(server.URL, server.Transport()),
		Events: []string{config.NotifyEventRunFailed},
	})

	ctx := drainFanout(t, fanout)

	var (
		dispatchMu sync.Mutex
		dispatched int
	)

	dispatch := func(*engine.Event) {
		dispatchMu.Lock()
		dispatched++
		dispatchMu.Unlock()
	}

	onEvent := cli.WrapRunFailedFanout(ctx, dispatch, fanout)

	const (
		succeededRunID = "r-1"
		failedRunID    = "r-2"
		failedRunCode  = "action.timeout"
		failedRunText  = "boom"
	)

	// A start and a successful finish dispatch but emit nothing.
	onEvent(&engine.Event{RunID: succeededRunID, Type: engine.EventRunStarted})
	onEvent(&engine.Event{RunID: succeededRunID, Type: engine.EventRunFinished, Status: string(store.RunSucceeded)})
	// A failed finish emits one line carrying the run ID and the error.
	onEvent(&engine.Event{
		RunID:  failedRunID,
		Type:   engine.EventRunFinished,
		Status: string(store.RunFailed),
		Err:    &cairnerr.Error{Code: failedRunCode, Message: failedRunText},
	})

	select {
	case got := <-bodies:
		for _, want := range []string{failedRunID, failedRunCode, failedRunText} {
			if !strings.Contains(got, want) {
				t.Fatalf("run_failed line %q missing %q", got, want)
			}
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for the run_failed line")
	}

	assertNoSecondPost(t, bodies)

	dispatchMu.Lock()
	defer dispatchMu.Unlock()

	if dispatched != 3 {
		t.Errorf("dispatch called %d times, want 3 (the wrapper never drops an event)", dispatched)
	}
}

// TestBudgetFanoutNotifierEmitsDeniedNotWarn proves the pause-mode denial fans a
// budget_denied line out while the warn path only logs, so warn-mode behavior is
// unchanged.
func TestBudgetFanoutNotifierEmitsDeniedNotWarn(t *testing.T) {
	t.Parallel()

	server, bodies := fanoutCaptureServer(t)
	logger := slog.New(slog.DiscardHandler)
	fanout := notify.NewFanout(logger, notify.Sink{
		Poster: notify.NewDiscordNotifierOver(server.URL, server.Transport()),
		Events: []string{config.NotifyEventBudgetDenied},
	})

	ctx := drainFanout(t, fanout)

	notifier := cli.NewBudgetFanoutNotifier(fanout, logger)
	if notifier == nil {
		t.Fatal("cli.NewBudgetFanoutNotifier returned nil with the fan-out on")
	}

	// Warn only logs: there is no warn event, so nothing posts.
	notifier.BudgetWarn(ctx, fanoutTestWorkflow, 12.0, 10.0)
	notifier.BudgetDenied(ctx, fanoutTestWorkflow, 12.0, 10.0)

	select {
	case got := <-bodies:
		for _, want := range []string{fanoutTestWorkflow, "12.00", "10.00"} {
			if !strings.Contains(got, want) {
				t.Fatalf("budget_denied line %q missing %q", got, want)
			}
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for the budget_denied line")
	}

	assertNoSecondPost(t, bodies)
}

// TestNewBudgetFanoutNotifierNilWhenFanoutOff proves a fan-out-less serve keeps
// the engine's own slog warn fallback and never wires the notifier.
func TestNewBudgetFanoutNotifierNilWhenFanoutOff(t *testing.T) {
	t.Parallel()

	if notifier := cli.NewBudgetFanoutNotifier(nil, slog.New(slog.DiscardHandler)); notifier != nil {
		t.Fatal("cli.NewBudgetFanoutNotifier returned a notifier with the fan-out off")
	}
}

// TestNewDeadLetterFanoutEmitsWhenSelected proves the dead-letter callback fans a
// line out for a settled-dead item, and is nil when the event is deselected.
func TestNewDeadLetterFanoutEmitsWhenSelected(t *testing.T) {
	t.Parallel()

	server, bodies := fanoutCaptureServer(t)
	logger := slog.New(slog.DiscardHandler)
	fanout := notify.NewFanout(logger, notify.Sink{
		Poster: notify.NewDiscordNotifierOver(server.URL, server.Transport()),
		Events: []string{config.NotifyEventDeadLettered},
	})

	ctx := drainFanout(t, fanout)

	onDeadLetter := cli.NewDeadLetterFanout(fanout)
	if onDeadLetter == nil {
		t.Fatal("cli.NewDeadLetterFanout returned nil with dead_lettered selected")
	}

	item := &scheduler.WorkItem{ID: "wi-2", DedupKey: "sched-3|fire", Deliveries: 5}
	onDeadLetter(ctx, item, &cairnerr.Error{Code: "action.failed", Message: "gave up"})

	select {
	case got := <-bodies:
		if !strings.Contains(got, item.DedupKey) {
			t.Fatalf("dead_lettered line %q missing the dedup key", got)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for the dead_lettered line")
	}

	if off := cli.NewDeadLetterFanout(nil); off != nil {
		t.Fatal("cli.NewDeadLetterFanout returned a callback with the fan-out off")
	}
}

// TestBuildFanoutSaysWhyMattermostIsSkipped proves the standalone worker says so
// when it cannot honor [notify.mattermost]. It holds no messaging identities, so
// a held job that posts to #alerts under serve posts to Discord only there, and
// #alerts staying quiet reads as "no jobs held".
func TestBuildFanoutSaysWhyMattermostIsSkipped(t *testing.T) {
	t.Parallel()

	var logs strings.Builder

	logger := slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelInfo}))

	cfg := config.Default()
	cfg.Notify.Mattermost.Identity = "ops"
	cfg.Notify.Mattermost.Channel = "#alerts"

	if fanout := cli.BuildFanout(&cfg, nil, environ.Map(nil), logger, nil); fanout != nil {
		t.Fatalf("BuildFanout with no registry returned a fan-out, want none")
	}

	if !strings.Contains(logs.String(), "notify.mattermost") {
		t.Fatalf("the skipped sink was not reported: %s", logs.String())
	}
}

// Workflows for the run_failed fan-out cases. Each ends a different way, so the
// line it fans out carries a different engine code.
// fanoutCancelFn is the local_fn the canceled-run workflows call to cancel
// their own run from inside a step.
const fanoutCancelFn = "cancel_run"

const (
	fanoutSucceedsFlow = `
[workflow]
name = "succeeds"

[action.answer]
runner = "mock"
params = { output = "ok" }
`

	fanoutCanceledFlow = `
[workflow]
name = "canceled"

[action.stopper]
runner = "local_fn"
params = { fn = "cancel_run" }
`

	fanoutActionTimeoutFlow = `
[workflow]
name = "slow_action"

[action.nap]
runner = "mock"
timeout = "50ms"
params = { delay_ms = 5000 }
`

	fanoutRunTimeoutFlow = `
[workflow]
name = "slow_run"
timeout = "50ms"

[action.nap]
runner = "mock"
params = { delay_ms = 5000 }
`
)

// TestRunFailedFanoutSaysWhyARunDidNotFinish drives real runs through an engine
// whose OnEvent is the serve wrapper, so each line carries the code the engine
// picks for that ending. A canceled run is not failed in history, yet it still
// fans out, and its line tells a cancel apart from both kinds of timeout.
func TestRunFailedFanoutSaysWhyARunDidNotFinish(t *testing.T) {
	t.Parallel()

	for _, tt := range []struct {
		name     string
		flow     string
		wantCode string
	}{
		{name: "a succeeded run sends nothing", flow: fanoutSucceedsFlow},
		{name: "a canceled run", flow: fanoutCanceledFlow, wantCode: engine.CodeCanceled},
		{name: "an action past its own timeout", flow: fanoutActionTimeoutFlow, wantCode: engine.CodeActionTimeout},
		{name: "a run past its timeout", flow: fanoutRunTimeoutFlow, wantCode: engine.CodeRunTimeout},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			server, bodies := fanoutCaptureServer(t)
			fanout := notify.NewFanout(slog.New(slog.DiscardHandler), notify.Sink{
				Poster: notify.NewDiscordNotifierOver(server.URL, server.Transport()),
				Events: []string{config.NotifyEventRunFailed},
			})

			runCtx, cancelRun := context.WithCancel(t.Context())
			defer cancelRun()

			fanoutCtx := drainFanout(t, fanout)
			eng := fanoutEngine(t, cli.WrapRunFailedFanout(fanoutCtx, func(*engine.Event) {}, fanout),
				map[string]builtins.Func{fanoutCancelFn: cancelThenWait(cancelRun)}, "")

			flow, err := workflow.ParseInDir([]byte(tt.flow), "")
			if err != nil {
				t.Fatalf("parse workflow: %v", err)
			}

			run, err := eng.RunWorkflow(runCtx, flow, nil, "cli")
			if err != nil {
				t.Fatalf("run workflow: %v", err)
			}

			if tt.wantCode != "" {
				got := nextLine(t, bodies, "run "+run.ID)
				if want := "run " + run.ID + " failed: " + tt.wantCode + ":"; !strings.Contains(got, want) {
					t.Fatalf("run_failed line %q, want it to contain %q", got, want)
				}
			}

			requireNoMoreLines(fanoutCtx, t, fanout, bodies)
		})
	}
}

// fanoutEngine builds a serve-shaped engine over the mock runner and a local_fn
// runner holding funcs, persisting to a fresh sqlite store. A non-empty
// workflowsDir is where workflow-call actions find their child workflows.
func fanoutEngine(t *testing.T, onEvent func(*engine.Event), funcs map[string]builtins.Func, workflowsDir string) *engine.Engine {
	t.Helper()

	registry := runner.NewRegistry()

	factories := map[string]runner.Factory{
		builtins.MockName:    builtins.MockFactory(),
		builtins.LocalFnName: builtins.LocalFnFactory(funcs),
	}
	for name, factory := range factories {
		if err := registry.Register(name, factory); err != nil {
			t.Fatalf("register %s: %v", name, err)
		}
	}

	if err := registry.BuildAll(nil); err != nil {
		t.Fatalf("build runners: %v", err)
	}

	db, err := sqlite.Open(filepath.Join(t.TempDir(), "runs.db"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}

	t.Cleanup(func() {
		if err := db.Close(); err != nil {
			t.Errorf("close store: %v", err)
		}
	})

	cfg := engine.Config{
		DefaultRetry: reliability.Policy{MaxAttempts: 1},
		OnEvent:      onEvent,
	}

	if workflowsDir != "" {
		cfg.Workflows = api.NewWorkflowResolver(workflowsDir, slog.New(slog.DiscardHandler))
	}

	return engine.New(&cfg, registry, engine.Stores{RunWriter: db, RunReader: db, ApprovalStore: db})
}

// cancelThenWait is a local_fn body that cancels a run from inside one of its
// steps and then waits for that cancel to reach the step.
func cancelThenWait(cancel context.CancelFunc) builtins.Func {
	return func(ctx context.Context, _ *runner.Task) (any, error) {
		cancel()
		<-ctx.Done()

		return nil, ctx.Err()
	}
}

// Workflows for the run-tree cases. The parent calls a child, and the child's
// one step either cancels the whole tree or holds until something stops it.
const (
	fanoutParentFlow = `
[workflow]
name = "tree_parent"

[action.call]
kind = "workflow"
workflow = "tree_child"
`

	fanoutHaltingParentFlow = `
[workflow]
name = "halting_parent"
on_error = "halt"

[action.call]
kind = "workflow"
workflow = "tree_child"

[action.breaker]
runner = "local_fn"
params = { fn = "fail_once_child_holds" }
`

	fanoutChildFlow = `
[workflow]
name = "tree_child"

[action.step]
runner = "local_fn"
params = { fn = "child_step" }
`
)

// TestRunFailedFanoutSpeaksOnceForARunTree covers a run whose step calls a
// child workflow. The root's line speaks for the tree: one cancel posts one
// line, and a child stopped because a sibling step failed posts nothing.
func TestRunFailedFanoutSpeaksOnceForARunTree(t *testing.T) {
	t.Parallel()

	for _, tt := range []struct {
		name     string
		flow     string
		wantCode string
		halt     bool
	}{
		{name: "a canceled parent with a child", flow: fanoutParentFlow, wantCode: engine.CodeCanceled},
		{name: "a child halted by a failed sibling", flow: fanoutHaltingParentFlow, halt: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			server, bodies := fanoutCaptureServer(t)
			fanout := notify.NewFanout(slog.New(slog.DiscardHandler), notify.Sink{
				Poster: notify.NewDiscordNotifierOver(server.URL, server.Transport()),
				Events: []string{config.NotifyEventRunFailed},
			})

			runCtx, cancelRun := context.WithCancel(t.Context())
			defer cancelRun()

			holding := make(chan struct{})
			funcs := map[string]builtins.Func{"child_step": cancelThenWait(cancelRun)}

			if tt.halt {
				funcs["child_step"] = holdUntilStopped(holding)
				funcs["fail_once_child_holds"] = func(context.Context, *runner.Task) (any, error) {
					<-holding

					return nil, errBreakerStep
				}
			}

			workflowsDir := filepath.Dir(writeWorkflowFile(t, t.TempDir(), "tree_child.toml", fanoutChildFlow))

			finished := &finishedRuns{}
			fanoutCtx := drainFanout(t, fanout)
			wrapped := cli.WrapRunFailedFanout(fanoutCtx, func(*engine.Event) {}, fanout)
			eng := fanoutEngine(t, func(evt *engine.Event) {
				finished.record(evt)
				wrapped(evt)
			}, funcs, workflowsDir)

			flow, err := workflow.ParseInDir([]byte(tt.flow), "")
			if err != nil {
				t.Fatalf("parse workflow: %v", err)
			}

			root, err := eng.RunWorkflow(runCtx, flow, nil, "cli")
			if err != nil {
				t.Fatalf("run workflow: %v", err)
			}

			finished.requireCanceledChild(t, root.ID)

			got := nextLine(t, bodies, "root run "+root.ID)
			if !strings.Contains(got, "run "+root.ID+" failed: ") {
				t.Fatalf("run_failed line %q, want the root run %s", got, root.ID)
			}

			if tt.wantCode != "" && !strings.Contains(got, tt.wantCode) {
				t.Fatalf("run_failed line %q, want code %s", got, tt.wantCode)
			}

			if tt.halt && strings.Contains(got, engine.CodeCanceled) {
				t.Fatalf("run_failed line %q says canceled, but nobody canceled the run", got)
			}

			requireNoMoreLines(fanoutCtx, t, fanout, bodies)
		})
	}
}

// holdUntilStopped is a local_fn body that reports it is running and then
// waits for its run to stop it.
func holdUntilStopped(holding chan<- struct{}) builtins.Func {
	return func(ctx context.Context, _ *runner.Task) (any, error) {
		close(holding)
		<-ctx.Done()

		return nil, ctx.Err()
	}
}

// finishedRuns keeps every run_finished event the engine emitted, so a case can
// prove the child it expects really ran and was canceled.
type finishedRuns struct {
	events []engine.Event
	mu     sync.Mutex
}

func (f *finishedRuns) record(evt *engine.Event) {
	if evt.Type != engine.EventRunFinished {
		return
	}

	f.mu.Lock()
	defer f.mu.Unlock()

	f.events = append(f.events, *evt)
}

// requireCanceledChild fails unless a run inside root finished canceled.
func (f *finishedRuns) requireCanceledChild(t *testing.T, root string) {
	t.Helper()

	f.mu.Lock()
	defer f.mu.Unlock()

	for _, evt := range f.events {
		if evt.ParentRunID == root && evt.Status == string(store.RunCanceled) {
			return
		}
	}

	t.Fatalf("no canceled child of run %s among finished runs %+v", root, f.events)
}

// TestRunFailedFanoutPostsACanceledReplay covers a replay, whose stored parent
// is the run it reruns. That run ended long before, so nothing else speaks for
// the replay, and its own cancel still posts a line.
func TestRunFailedFanoutPostsACanceledReplay(t *testing.T) {
	t.Parallel()

	server, bodies := fanoutCaptureServer(t)
	fanout := notify.NewFanout(slog.New(slog.DiscardHandler), notify.Sink{
		Poster: notify.NewDiscordNotifierOver(server.URL, server.Transport()),
		Events: []string{config.NotifyEventRunFailed},
	})

	var current atomic.Pointer[context.CancelFunc]

	stop := func(ctx context.Context, _ *runner.Task) (any, error) {
		(*current.Load())()
		<-ctx.Done()

		return nil, ctx.Err()
	}

	fanoutCtx := drainFanout(t, fanout)
	eng := fanoutEngine(t, cli.WrapRunFailedFanout(fanoutCtx, func(*engine.Event) {}, fanout),
		map[string]builtins.Func{fanoutCancelFn: stop}, "")

	flow, err := workflow.ParseInDir([]byte(fanoutCanceledFlow), "")
	if err != nil {
		t.Fatalf("parse workflow: %v", err)
	}

	priorCtx, cancelPrior := context.WithCancel(t.Context())
	defer cancelPrior()

	current.Store(&cancelPrior)

	prior, err := eng.RunWorkflow(priorCtx, flow, nil, "cli")
	if err != nil {
		t.Fatalf("run workflow: %v", err)
	}

	requireLineFor(t, bodies, prior.ID)

	replayCtx, cancelReplay := context.WithCancel(t.Context())
	defer cancelReplay()

	current.Store(&cancelReplay)

	replay, err := eng.ReplayRun(replayCtx, prior, nil, flow)
	if err != nil {
		t.Fatalf("replay run: %v", err)
	}

	requireLineFor(t, bodies, replay.ID)
	requireNoMoreLines(fanoutCtx, t, fanout, bodies)
}

// requireLineFor fails unless the next posted line reports runID as canceled.
func requireLineFor(t *testing.T, bodies <-chan string, runID string) {
	t.Helper()

	got := nextLine(t, bodies, "canceled run "+runID)
	if want := "run " + runID + " failed: " + engine.CodeCanceled + ":"; !strings.Contains(got, want) {
		t.Fatalf("run_failed line %q, want it to contain %q", got, want)
	}
}

// fanoutPostBound caps the wait for a line the fan-out should post. A passing
// case stops waiting when the line arrives, so the bound costs nothing then.
const fanoutPostBound = 30 * time.Second

// fanoutEndMarker is the line requireNoMoreLines queues behind a case's lines.
const fanoutEndMarker = "end of this case's lines"

// nextLine returns the next posted line, failing when none arrives in time.
// what names the line the case is waiting for.
func nextLine(t *testing.T, bodies <-chan string, what string) string {
	t.Helper()

	select {
	case got := <-bodies:
		return got
	case <-time.After(fanoutPostBound):
		t.Fatalf("no line for %s within %v", what, fanoutPostBound)

		return ""
	}
}

// requireNoMoreLines fails unless the next posted line is a marker it queues
// now. Every line the case's runs post was queued before their RunWorkflow
// returned, and the fan-out posts its queue in order, so the marker arriving
// next proves nothing else was queued, without waiting out a quiet window.
func requireNoMoreLines(ctx context.Context, t *testing.T, fanout *notify.Fanout, bodies <-chan string) {
	t.Helper()

	fanout.Emit(ctx, config.NotifyEventRunFailed, fanoutEndMarker)

	if got := nextLine(t, bodies, "the end marker"); !strings.Contains(got, fanoutEndMarker) {
		t.Fatalf("a second line posted unexpectedly: %q", got)
	}
}

// deadlineShortTimeout is the caller timeout that stops a child still running.
const deadlineShortTimeout = "200ms"

// Workflows for the caller-deadline cases. The caller calls mid, mid waits or
// calls leaf, and leaf waits, each far longer than any case runs.
const (
	deadlineCallerFlow = `
[workflow]
name = "deadline_caller"
timeout = "%s"
on_error = "continue"

[action.call]
kind = "workflow"
workflow = "mid"
`

	deadlineMidFlow = `
[workflow]
name = "mid"
%s

%s
`

	deadlineLeafFlow = `
[workflow]
name = "leaf"

[action.wait]
runner = "mock"
params = { delay_ms = 60000 }
`

	deadlineWait = `[action.wait]
runner = "mock"
params = { delay_ms = 60000 }`

	deadlineCallLeaf = `[action.call]
kind = "workflow"
workflow = "leaf"`
)

// TestRunFailedFanoutSpeaksOnceForACallerTimeout covers a caller whose timeout
// stops the child it called. The tree posts one line, the caller's, naming its
// own timeout. A child whose own shorter timeout passes first posts its own
// line, and the caller still posts its line after it.
func TestRunFailedFanoutSpeaksOnceForACallerTimeout(t *testing.T) {
	t.Parallel()

	for _, tt := range []struct {
		name          string
		callerTimeout string
		midLines      string
		midAction     string
		childLine     string
	}{
		{name: "a child with no timeout of its own", callerTimeout: deadlineShortTimeout, midAction: deadlineWait},
		{name: "a child whose own longer timeout had not passed", callerTimeout: deadlineShortTimeout, midLines: `timeout = "1m"`, midAction: deadlineWait},
		{name: "a child and a grandchild", callerTimeout: deadlineShortTimeout, midAction: deadlineCallLeaf},
		{name: "a child whose own shorter timeout passed first", callerTimeout: "1m", midLines: `timeout = "100ms"`, midAction: deadlineWait, childLine: "100ms"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			server, bodies := fanoutCaptureServer(t)
			fanout := notify.NewFanout(slog.New(slog.DiscardHandler), notify.Sink{
				Poster: notify.NewDiscordNotifierOver(server.URL, server.Transport()),
				Events: []string{config.NotifyEventRunFailed},
			})

			base := t.TempDir()
			workflowsDir := filepath.Dir(writeWorkflowFile(t, base, "mid.toml", fmt.Sprintf(deadlineMidFlow, tt.midLines, tt.midAction)))
			writeWorkflowFile(t, base, "leaf.toml", deadlineLeafFlow)

			fanoutCtx := drainFanout(t, fanout)
			eng := fanoutEngine(t, cli.WrapRunFailedFanout(fanoutCtx, func(*engine.Event) {}, fanout), nil, workflowsDir)

			flow, err := workflow.ParseInDir(fmt.Appendf(nil, deadlineCallerFlow, tt.callerTimeout), "")
			if err != nil {
				t.Fatalf("parse workflow: %v", err)
			}

			caller, err := eng.RunWorkflow(t.Context(), flow, nil, "cli")
			if err != nil {
				t.Fatalf("run workflow: %v", err)
			}

			if tt.childLine != "" {
				got := nextLine(t, bodies, "the child's own timeout")
				if strings.Contains(got, caller.ID) || !strings.Contains(got, engine.CodeRunTimeout+": the run exceeded its "+tt.childLine) {
					t.Fatalf("first line %q, want the child's own %s timeout", got, tt.childLine)
				}
			}

			got := nextLine(t, bodies, "caller run "+caller.ID)
			if want := "run " + caller.ID + " failed: " + engine.CodeRunTimeout + ":"; !strings.Contains(got, want) {
				t.Fatalf("caller line %q, want it to contain %q", got, want)
			}

			if tt.childLine == "" && !strings.Contains(got, tt.callerTimeout) {
				t.Fatalf("caller line %q, want it to name the caller's %s timeout", got, tt.callerTimeout)
			}

			requireNoMoreLines(fanoutCtx, t, fanout, bodies)
		})
	}
}
