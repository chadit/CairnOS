package cli

import (
	"context"
	"errors"
	"flag"
	"path/filepath"

	"github.com/chadit/CairnOS/internal/agentloop"
	"github.com/chadit/CairnOS/internal/api"
	"github.com/chadit/CairnOS/internal/cairnerr"
	"github.com/chadit/CairnOS/internal/config"
	"github.com/chadit/CairnOS/internal/engine"
	"github.com/chadit/CairnOS/internal/memory"
	"github.com/chadit/CairnOS/internal/store"
	"github.com/chadit/CairnOS/internal/telemetry"
	"github.com/chadit/CairnOS/internal/workflow"
	"github.com/chadit/CairnOS/pkg/runner"
)

const runUsage = "usage: cairnos run <workflow.toml> [--input k=v ...] [--dir D]\n"

func (a *App) cmdRun(ctx context.Context, args []string) int {
	flags := flag.NewFlagSet(subcmdRun, flag.ContinueOnError)
	flags.SetOutput(a.stderr)

	var inputs inputFlags

	flags.Var(&inputs, "input", "workflow input as key=value (repeatable)")

	dirFlag := flags.String(flagDir, "", flagDirUsage)

	path, code, proceed := parsePositional(flags, args)
	if !proceed {
		return code
	}

	if path == "" {
		a.printErrf("%s", runUsage)

		return ExitUsage
	}

	flow, err := workflow.Load(path)
	if err != nil {
		a.printWorkflowErrors(err)

		return ExitUsage
	}

	values, err := CoerceInputs(flow.Inputs, inputs)
	if err != nil {
		a.printErrf("run: %v\n", err)

		return ExitUsage
	}

	cmd := storeCommand{label: subcmdRun, dir: *dirFlag}

	db, cfg, code, proceed := openAt(ctx, a, cmd, runStoreBackends())
	if !proceed {
		return code
	}
	defer a.closeStore(db)

	mem, _, code, proceed := openAt(ctx, a, cmd, memoryBackends())
	if !proceed {
		return code
	}
	defer a.closeStore(mem)

	dir, err := resolveDir(*dirFlag, a.envLookup())
	if err != nil {
		a.printErrf("run: %v\n", err)

		return ExitFailure
	}

	env := localEngine{cfg: &cfg, db: db, mem: mem, workflowsDir: filepath.Join(dir, workflowsDirName)}

	return a.executeRun(ctx, env, flow, values)
}

// executeRun reconciles interrupted work, wires the engine (agent loop and
// telemetry included), runs the flow, and renders the outcome. A held run parked
// on an approval exits OK, because the operator decides it later with
// `cairnos runs approve`.
func (a *App) executeRun(ctx context.Context, env localEngine, flow *workflow.Workflow, values map[string]any) int {
	reconciled, err := env.db.upkeep.ReconcileInterrupted(ctx)
	if err != nil {
		a.printErrf("run: reconcile interrupted runs: %v\n", err)

		return ExitFailure
	}

	if reconciled > 0 {
		a.logger.Info("reconciled interrupted runs", "count", reconciled)
	}

	eng, _, cleanup, code, proceed := a.buildEngine(ctx, subcmdRun, env)
	if !proceed {
		return code
	}
	defer cleanup()

	run, err := eng.RunWorkflow(ctx, flow, values, triggerCLI)
	if err != nil {
		if rejectedBeforeAnyRecord(err) {
			a.printWorkflowErrors(err)

			return ExitUsage
		}

		a.printErrf("run: %v\n", err)

		return ExitFailure
	}

	a.printRunSummary(ctx, env.db.reader, run)

	if run.Status == store.RunSucceeded || run.Status == store.RunHeld {
		return ExitOK
	}

	return ExitFailure
}

// localEngine is what a command that runs workflows in its own process builds
// its engine over: the loaded config, the run and memory stores, and the
// workflows directory, which resolves sub-workflows and whose parent is the
// CairnOS home.
type localEngine struct {
	cfg          *config.Config
	db           *runStores
	mem          memory.Store
	workflowsDir string
}

// buildEngine wires the runner registry, telemetry, agent loop, governance, and
// sub-workflow resolver onto an engine for a command outside serve, and returns
// the registry with a cleanup that flushes telemetry and closes it. run,
// replay, approve, and schedule run all build through it, so none drifts. A
// local command honors budgets and pauses: governance is an engine feature.
func (a *App) buildEngine(ctx context.Context, label string, env localEngine) (*engine.Engine, *runner.Registry, func(), int, bool) {
	cfg, db, mem, workflowsDir := env.cfg, env.db, env.mem, env.workflowsDir

	tel, err := telemetry.Setup(ctx, localTelemetry(cfg.Telemetry), appVersion(), nil)
	if err != nil {
		a.printErrf("%s: telemetry: %v\n", label, err)

		return nil, nil, nil, ExitFailure, false
	}

	// The secrets store resolves its path against the CairnOS home, which is the
	// parent of the workflows directory.
	source, closeSource, err := a.buildSecretSource(ctx, filepath.Dir(workflowsDir), cfg)
	if err != nil {
		a.closeTelemetry(ctx, tel)
		a.printErrf("%s: %v\n", label, err)

		return nil, nil, nil, ExitFailure, false
	}

	db.redactWith(source.Known())

	credManager, err := buildCredentialManager(ctx, cfg, source)
	if err != nil {
		a.closeTelemetry(ctx, tel)
		a.runCloser("secret source", closeSource)
		a.printErrf("%s: %v\n", label, err)

		return nil, nil, nil, ExitFailure, false
	}

	deps := a.registryDeps(cfg, []string{workflowsDir}, a.logger)
	deps.mem, deps.credLookup = mem, credManager

	registry, err := newRegistry(ctx, cfg, deps)
	if err != nil {
		a.closeTelemetry(ctx, tel)
		a.runCloser("secret source", closeSource)
		a.printErrf("%s: %v\n", label, err)

		return nil, nil, nil, ExitFailure, false
	}

	engCfg := engineConfig(cfg, source)
	engCfg.Instrumentation = tel.Recorder()
	engCfg.AgentExecutor = agentloop.New(registry, agentloop.Options{Memory: mem, Steps: db.steps, Instrumentation: tel.Recorder()})
	engCfg.Budget = db.spend
	engCfg.Pause = db.pauses
	engCfg.Workflows = api.NewWorkflowResolver(workflowsDir, a.logger)

	eng := engine.New(&engCfg, registry, engine.Stores{RunWriter: db.writer, RunReader: db.reader, ApprovalStore: db.approvals})

	cleanup := func() {
		a.closeTelemetry(ctx, tel)
		a.closeRegistry(registry)
		a.runCloser("secret source", closeSource)
	}

	if err := wireBreakerTelemetry(ctx, eng, tel.Recorder()); err != nil {
		cleanup()
		a.printErrf("%s: telemetry: %v\n", label, err)

		return nil, nil, nil, ExitFailure, false
	}

	return eng, registry, cleanup, ExitOK, true
}

// rejectedBeforeAnyRecord reports whether the engine refused before any run
// record existed. Input, registration, and governance problems are
// validation-shaped; store failures are not, and neither is a list naming no
// problem.
func rejectedBeforeAnyRecord(err error) bool {
	problems, isValidation := errors.AsType[cairnerr.Errors](err)

	return isValidation && len(problems) > 0
}

// localTelemetry drops the Prometheus listener from a telemetry config. Only
// serve exposes a scrape endpoint, and another command binding the port would
// collide with a serve process on the same machine. With an OTLP endpoint,
// metrics still push on the periodic reader's interval and at the shutdown
// flush; without one the hooks cost nearly nothing while trace IDs reach logs.
func localTelemetry(cfg config.Telemetry) config.Telemetry {
	cfg.Prometheus = ""

	return cfg
}

// executeReplay wires the engine and replays a prior run, seeding its
// succeeded actions and re-executing the rest, then renders the outcome. The
// prior run, its results, and the current workflow arrive already resolved and
// hash-checked by the caller.
func (a *App) executeReplay(ctx context.Context, env localEngine, sources *replaySources) int {
	eng, _, cleanup, code, proceed := a.buildEngine(ctx, "runs replay", env)
	if !proceed {
		return code
	}
	defer cleanup()

	run, err := eng.ReplayRun(ctx, sources.prior, sources.results, sources.flow)
	if err != nil {
		if rejectedBeforeAnyRecord(err) {
			a.printWorkflowErrors(err)

			return ExitUsage
		}

		a.printErrf("runs replay: %v\n", err)

		return ExitFailure
	}

	a.printOutf("replaying run %s as %s\n", sources.prior.ID, run.ID)
	a.printRunSummary(ctx, env.db.reader, run)

	if run.Status == store.RunSucceeded {
		return ExitOK
	}

	return ExitFailure
}

// printRunSummary renders per-action status and cost lines plus the run
// outcome.
func (a *App) printRunSummary(ctx context.Context, db store.RunReader, run *store.Run) {
	results, err := db.ListActionResults(ctx, run.ID)
	if err != nil {
		a.logger.Warn("list action results", logKeyRun, run.ID, "error", err)
	}

	a.writeActionTable(results)

	a.printOutf("\nrun %s (%s): %s\n", run.ID, run.WorkflowName, run.Status)

	if run.Error != nil {
		a.printOutf("error: %s: %s\n", run.Error.Code, run.Error.Message)
	}
}
