package cli

import (
	"context"
	"flag"
	"fmt"
	"log/slog"
	"path/filepath"
	"time"

	"github.com/chadit/CairnOS/internal/agentloop"
	"github.com/chadit/CairnOS/internal/api"
	"github.com/chadit/CairnOS/internal/auth"
	"github.com/chadit/CairnOS/internal/config"
	"github.com/chadit/CairnOS/internal/engine"
	"github.com/chadit/CairnOS/internal/environ"
	"github.com/chadit/CairnOS/internal/hive"
	"github.com/chadit/CairnOS/internal/memory"
	"github.com/chadit/CairnOS/internal/messaging"
	"github.com/chadit/CairnOS/internal/notify"
	"github.com/chadit/CairnOS/internal/poll"
	"github.com/chadit/CairnOS/internal/reliability"
	"github.com/chadit/CairnOS/internal/rules"
	"github.com/chadit/CairnOS/internal/runner/builtins"
	"github.com/chadit/CairnOS/internal/scheduler"
	"github.com/chadit/CairnOS/internal/secrets"
	"github.com/chadit/CairnOS/internal/store"
	"github.com/chadit/CairnOS/internal/sweep"
	"github.com/chadit/CairnOS/internal/telemetry"
	"github.com/chadit/CairnOS/internal/vault"
	"github.com/chadit/CairnOS/pkg/runner"
)

const serveUsage = "usage: cairnos serve [--dir D]\n"

// serveShutdownTimeout bounds the graceful drain: the HTTP listener, the
// canceled runs, and the gRPC GracefulStop all have to finish inside it
// before the hard stop fires.
const serveShutdownTimeout = 10 * time.Second

// cmdServe is the long-lived process: the gRPC and HTTP API plus
// the scheduler daemon in one process, stopping cleanly on interrupt, SIGTERM,
// or SIGHUP. The auth store opens only with auth on, and the tenancy store only
// with OAuth login on, so a nil store keeps that whole path out of the process.
func (a *App) cmdServe(ctx context.Context, args []string) int {
	flags := flag.NewFlagSet(subcmdServe, flag.ContinueOnError)
	flags.SetOutput(a.stderr)

	dirFlag := flags.String(flagDir, "", flagDirUsage)

	if code, proceed := parseFlags(flags, args); !proceed {
		return code
	}

	if flags.NArg() > 0 {
		a.printErrf("%s", serveUsage)

		return ExitUsage
	}

	dir, err := resolveDir(*dirFlag, a.envLookup())
	if err != nil {
		a.printErrf("serve: %v\n", err)

		return ExitFailure
	}

	cmd := storeCommand{label: subcmdServe, dir: *dirFlag}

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

	vaultDB, _, code, proceed := openAt(ctx, a, cmd, vaultBackends())
	if !proceed {
		return code
	}
	defer a.closeStore(vaultDB)

	rulesSvc, _, code, proceed := openAt(ctx, a, cmd, rulesBackends())
	if !proceed {
		return code
	}
	defer a.closeStore(rulesSvc)

	scheds, _, code, proceed := openAt(ctx, a, cmd, scheduleBackends())
	if !proceed {
		return code
	}
	defer a.closeStore(scheds)

	var keyStore authStore

	if cfg.Auth.Enabled {
		keyStore, _, code, proceed = openAt(ctx, a, cmd, authBackends())
		if !proceed {
			return code
		}
		defer a.closeStore(keyStore)
	}

	var tenants tenancyStore

	if cfg.OAuth.Enabled {
		tenants, _, code, proceed = openAt(ctx, a, cmd, tenancyBackends())
		if !proceed {
			return code
		}
		defer a.closeStore(tenants)
	}

	// The secret source opens here, beside the stores, so a key or store failure
	// reports before any listener binds.
	source, closeSource, err := a.buildSecretSource(ctx, dir, &cfg)
	if err != nil {
		a.printErrf("serve: %v\n", err)

		return ExitFailure
	}
	defer a.runCloser("secret source", closeSource)

	db.redactWith(source.Known())

	return a.runServe(ctx, &cfg, dir, &serveStores{
		db:       db,
		mem:      mem,
		vault:    vaultDB,
		rules:    rulesSvc,
		scheds:   scheds,
		keyStore: keyStore,
		tenants:  tenants,
		secrets:  source,
	})
}

// serveStores groups the stores the serve process opens, so runServe takes one
// argument instead of a long parameter list (gocritic paramTypeCombine,
// varnamelen on a wide signature).
type serveStores struct {
	db       *runStores
	mem      memory.Store
	vault    vault.Store
	rules    rules.Service
	scheds   scheduleStore
	keyStore authStore
	tenants  tenancyStore
	// secrets is the shared secret source for the whole serve process: the
	// engine and the webhook ingress both resolve through it, so a store secret
	// is not visible to one and hidden from the other.
	secrets secrets.Source
	// authn is the authenticator attachServeAuth builds from keyStore. It stays
	// nil when auth is off, which keeps the API serving without token checks.
	authn *auth.Authenticator
}

// runServe wires telemetry, the manager, the engine, the API server, the
// retention sweep, and the scheduler daemon, then blocks until ctx cancels
// and drains everything. A non-nil authStore turns on token
// enforcement; signing material loads from the environment before anything
// heavier starts, so a missing secret fails fast.
func (a *App) runServe(ctx context.Context, cfg *config.Config, dir string, stores *serveStores) int {
	db, mem, scheds := stores.db, stores.mem, stores.scheds

	a.serveFail = newServeFailNotifier(cfg, dir, a.envLookup(), a.bridgeTransport, a.logger)

	if code, authReady := a.attachServeAuth(cfg, stores); !authReady {
		return code
	}

	credManager, proceed := a.buildServeCredentials(ctx, cfg, stores.secrets)
	if !proceed {
		return ExitFailure
	}

	reconciled, err := db.upkeep.ReconcileInterrupted(ctx)
	if err != nil {
		a.printErrf("serve: reconcile interrupted runs: %v\n", err)

		return ExitFailure
	}

	if reconciled > 0 {
		a.logger.Info("reconciled interrupted runs", "count", reconciled)
	}

	tel, err := telemetry.Setup(ctx, cfg.Telemetry, appVersion(), a.metricsListen())
	if err != nil {
		a.printErrf("serve: telemetry: %v\n", err)

		return ExitFailure
	}

	specs, code, proceed := a.prepareSources(ctx, cfg, tel)
	if !proceed {
		return code
	}

	queue, err := workQueueBackends(scheds).open(ctx, dir, cfg)
	if err != nil {
		return a.failServe(ctx, tel, "work queue", err)
	}
	defer a.runCloser("work queue", ownedCloser(queue))

	logger := slog.New(telemetry.NewLogHandler(a.logger.Handler()))

	reconcile := sourceReconciler(cfg.Sources, scheds, logger)
	reconcileSources(ctx, specs, reconcile)

	msgRegistry := messaging.NewRegistry()

	workflowsDir := filepath.Join(dir, workflowsDirName)

	runnerDeps := a.registryDeps(cfg, []string{workflowsDir}, logger)
	runnerDeps.mem, runnerDeps.rulesSvc, runnerDeps.credLookup = mem, stores.rules, credManager
	runnerDeps.msgSender, runnerDeps.msgThreads = NewMessageSender(msgRegistry, logger), db.threads

	registry, sourceNotifier, err := newServeRegistry(ctx, cfg, reconcile, runnerDeps)
	if err != nil {
		return a.failServe(ctx, tel, "runners", err)
	}
	defer a.closeRegistry(registry)

	manager := api.NewManager(logger)
	drain := api.NewDrain()

	fanout := BuildFanout(cfg, msgRegistry, a.envLookup(), logger, nil)
	sourceNotifier.SetFanout(fanout)

	eng, err := buildServeEngine(ctx, cfg, &serveEngineDeps{
		manager:      manager,
		tel:          tel,
		registry:     registry,
		db:           db,
		mem:          mem,
		workflowsDir: workflowsDir,
		fanout:       fanout,
		secrets:      stores.secrets,
		logger:       logger,
	})
	if err != nil {
		return a.failServe(ctx, tel, "engine", err)
	}

	apiCfg := newServeAPIConfig(cfg, stores, &serveAPIDeps{
		registry:     registry,
		breakers:     eng.Breakers(),
		manager:      manager,
		drain:        drain,
		workflowsDir: workflowsDir,
		logger:       logger,
		transport:    a.serveTransport,
	})

	mount := &serveMount{cfg: cfg, tel: tel, apiCfg: apiCfg}

	chatAgent, personalities, code, mounted := a.attachChat(ctx, mount, &chatDeps{
		store:        db.chat,
		memory:       mem,
		vault:        stores.vault,
		registry:     registry,
		manager:      manager,
		workflowsDir: workflowsDir,
		skillsDir:    filepath.Join(dir, skillsDirName),
		contextDir:   filepath.Join(dir, contextDirName),
		logger:       logger,
	})
	if !mounted {
		return code
	}

	bridges, code, bridgesMounted := a.buildServeBridges(ctx, cfg, tel, &bridgeDeps{
		chat:     chatAgent,
		store:    db.bridges,
		metrics:  &bridgeMetricsAdapter{rec: tel.Recorder()},
		registry: msgRegistry,
		logger:   logger,
	})
	if !bridgesMounted {
		return code
	}

	a.clearServeFailure()

	attachMessagingServe(apiCfg, msgRegistry, tel)

	applyServeAuth(apiCfg, cfg, stores.authn)

	if attachA2AServeErr, a2aMounted := a.attachA2AServe(ctx, mount, &a2aServeDeps{
		manager:      manager,
		store:        db.reader,
		core:         bridges.core,
		identities:   msgRegistry,
		workflowsDir: workflowsDir,
		logger:       logger,
	}); !a2aMounted {
		return attachA2AServeErr
	}

	if attachOAuthServeErr, oauthMounted := a.attachOAuthServe(ctx, mount, stores.authn, stores.tenants, logger); !oauthMounted {
		return attachOAuthServeErr
	}

	closeHooks, code, hooksMounted := a.attachWebhookServe(ctx, mount, dir, &webhookDeps{
		scheds:  scheds,
		manager: manager,
		pauses:  db.pauses,
		secrets: stores.secrets,
		logger:  logger,
	})
	if !hooksMounted {
		return code
	}
	defer a.runCloser("webhook store", closeHooks)

	if code, mcpMounted := a.attachMCPServe(ctx, mount, &mcpServeDeps{
		manager:      manager,
		store:        db.reader,
		memory:       mem,
		rules:        stores.rules,
		workflowsDir: workflowsDir,
		authn:        stores.authn,
		logger:       logger,
	}); !mcpMounted {
		return code
	}

	if code, compatMounted := a.attachOpenAICompatServe(ctx, mount, &openaiCompatDeps{
		agent:         chatAgent,
		personalities: personalities,
		store:         db.chat,
		authn:         stores.authn,
		logger:        logger,
	}); !compatMounted {
		return code
	}

	server := api.NewServer(apiCfg)

	if err := server.Start(ctx); err != nil {
		a.printErrf("serve: %v\n", err)
		a.closeTelemetry(ctx, tel)

		return ExitFailure
	}

	a.printOutf("gRPC listening on %s\n", server.GRPCAddr())
	a.printOutf("HTTP listening on %s\n", server.HTTPAddr())
	a.printOutf("messaging endpoint at http://%s%s\n", server.HTTPAddr(), messagingRoute)

	if addr := tel.PrometheusAddr(); addr != "" {
		a.printOutf("metrics listening on %s\n", addr)
	}

	return a.serveAndDrain(ctx, cfg, stores, logger, &serveRuntime{
		server:   server,
		manager:  manager,
		drain:    drain,
		queue:    queue,
		bridges:  bridges,
		registry: registry,
		tel:      tel,
		fanout:   fanout,
		secrets:  stores.secrets,
		dir:      dir,
	})
}

// serveMount is what each optional serve surface mounts onto: the loaded
// config, the telemetry a failed mount reports through, and the API config
// that takes the surface's handlers.
type serveMount struct {
	cfg    *config.Config
	tel    *telemetry.Telemetry
	apiCfg *api.Config
}

// serveRuntime bundles what serveAndDrain runs the background loops and the
// scheduler daemon over, so the helper takes one argument instead of a long
// parameter list.
type serveRuntime struct {
	server   *api.Server
	bridges  *bridgeRuntime
	manager  *api.Manager
	drain    *api.Drain
	queue    workQueue
	registry *runner.Registry
	tel      *telemetry.Telemetry
	fanout   *notify.Fanout
	secrets  secrets.Source

	// dir is the CairnOS home, which the update loop's secrets pull writes into.
	dir string
}

// serveAndDrain starts the retention sweep, hive subscribe, usage refresh, auto
// update, and chat bridge background loops, serves until ctx cancels, then
// drains every loop and flushes telemetry. Split out of runServe so that
// composition root stays under the maintainability ceiling. The local cancel is
// what a requested restart pulls, so a drain stops every loop the way a SIGTERM
// would.
func (a *App) serveAndDrain(ctx context.Context, cfg *config.Config, stores *serveStores, logger *slog.Logger, deps *serveRuntime) int {
	ctx, stop := context.WithCancel(ctx)
	defer stop()

	go watchDrain(ctx, deps.drain, deps.manager.InFlight, stop, logger)

	bridgeDone := a.startBridges(ctx, logger, deps.bridges)
	fanoutDone := StartFanout(ctx, deps.fanout)

	a.printOutf("serving; interrupt to stop\n")

	sweepDone := startSweep(ctx, cfg, stores.db.upkeep, stores.keyStore, logger)
	hiveDone := a.startHiveSubscribe(ctx, cfg, stores, logger)
	usageDone := a.startUsageRefresh(ctx, deps.registry, logger)
	updateDone := a.startAutoUpdate(ctx, &cfg.Update, deps.dir, deps.drain, logger)

	a.announceHiveSubscribe(hiveDone)

	code := a.serveUntilCanceled(ctx, deps.server, &serveSchedulerDeps{
		scheds:  stores.scheds,
		manager: deps.manager,
		drain:   deps.drain,
		pauses:  stores.db.pauses,
		queue:   deps.queue,
		sources: buildPollSources(deps.registry),
		cfg:     &cfg.Scheduler,
		metrics: &queueMetricsAdapter{rec: deps.tel.Recorder()},
		fanout:  deps.fanout,
	})

	<-sweepDone

	if hiveDone != nil {
		<-hiveDone
	}

	if usageDone != nil {
		<-usageDone
	}

	if updateDone != nil {
		<-updateDone
	}

	<-bridgeDone
	<-fanoutDone

	a.closeTelemetry(ctx, deps.tel)

	return code
}

// serveAPIDeps bundles what newServeAPIConfig reads outside the store set, so
// the helper takes one argument instead of a long parameter list.
type serveAPIDeps struct {
	registry     *runner.Registry
	breakers     *reliability.BreakerSet
	manager      *api.Manager
	drain        *api.Drain
	logger       *slog.Logger
	transport    api.Transport
	workflowsDir string
}

// newServeAPIConfig assembles the API server's config from the stores, the
// engine, and the run manager serve already built. It is a straight literal
// lifted out of runServe, which keeps that composition root under the
// maintainability ceiling.
func newServeAPIConfig(cfg *config.Config, stores *serveStores, deps *serveAPIDeps) *api.Config {
	return &api.Config{
		GRPCAddr:     cfg.API.GRPC,
		HTTPAddr:     cfg.API.HTTP,
		WorkflowsDir: deps.workflowsDir,
		Runs:         stores.db.reader,
		Approvals:    stores.db.approvals,
		Versions:     stores.db.versions,
		Suggestions:  stores.db.suggestions,
		Pauses:       stores.db.pauses,
		Spend:        stores.db.spend,
		Audit:        stores.db.audit,
		Memory:       stores.mem,
		Vault:        stores.vault,
		Rules:        stores.rules,
		Registry:     deps.registry,
		Breakers:     deps.breakers,
		Manager:      deps.manager,
		Drain:        deps.drain,
		Logger:       deps.logger,
		Transport:    deps.transport,
		BindPolicy: api.BindPolicy{
			AuthEnabled:               cfg.Auth.Enabled,
			TLSTerminated:             cfg.Auth.TLSTerminated,
			ServeWithoutAuthOnNetwork: cfg.Auth.ServeWithoutAuthOnNetwork,
		},
		CORSOrigins:     cfg.API.CORSOrigins,
		MaxBodyBytes:    cfg.API.MaxBodyBytes,
		MaxRecvMsgBytes: cfg.API.MaxRecvMsgBytes,
	}
}

// applyServeAuth stamps the authenticator and its login guards onto the API
// config. It assigns only when authn is non-nil, because a typed-nil
// *auth.Authenticator inside the interface field would read as "auth on" to the
// server.
func applyServeAuth(apiCfg *api.Config, cfg *config.Config, authn *auth.Authenticator) {
	if authn == nil {
		return
	}

	apiCfg.Auth = authn
	apiCfg.LoginLimiter = auth.NewLoginLimiter(auth.LoginLimitConfig{
		MaxConcurrent: cfg.Auth.MaxConcurrentLogins,
		RatePerMinute: cfg.Auth.LoginRatePerMinute,
	})
	apiCfg.StreamRecheck = cfg.Auth.StreamRecheck
}

// serveEngineDeps bundles what buildServeEngine wires onto the serve-mode
// engine, so the helper takes one argument instead of a long parameter list.
type serveEngineDeps struct {
	db           *runStores
	mem          memory.Store
	secrets      secrets.Source
	manager      *api.Manager
	tel          *telemetry.Telemetry
	registry     *runner.Registry
	fanout       *notify.Fanout
	logger       *slog.Logger
	workflowsDir string
}

// buildServeEngine assembles and wires the serve-mode engine: the file-config
// tuning plus the manager hooks, telemetry, agent loop, governance, and the
// directory-backed workflow resolver a workflow-call action resolves its child
// through. It binds the engine to the manager and wires breaker telemetry,
// returning an error so runServe can drain and exit on a wiring failure.
func buildServeEngine(ctx context.Context, cfg *config.Config, deps *serveEngineDeps) (*engine.Engine, error) {
	engCfg := engineConfig(cfg, deps.secrets)
	engCfg.NewID = deps.manager.NewID
	engCfg.OnEvent = WrapRunFailedFanout(ctx, deps.manager.Dispatch, deps.fanout)
	engCfg.Instrumentation = deps.tel.Recorder()
	engCfg.AgentExecutor = agentloop.New(deps.registry, agentloop.Options{Memory: deps.mem, Steps: deps.db.steps, Instrumentation: deps.tel.Recorder()})
	engCfg.Workflows = api.NewWorkflowResolver(deps.workflowsDir, deps.logger)

	if notifier := NewBudgetFanoutNotifier(deps.fanout, deps.logger); notifier != nil {
		engCfg.Notifier = notifier
	}

	engCfg.Budget = deps.db.spend
	engCfg.Pause = deps.db.pauses

	eng := engine.New(&engCfg, deps.registry, engine.Stores{RunWriter: deps.db.writer, RunReader: deps.db.reader, ApprovalStore: deps.db.approvals})
	deps.manager.Bind(eng)

	if err := wireBreakerTelemetry(ctx, eng, deps.tel.Recorder()); err != nil {
		return nil, fmt.Errorf("telemetry: %w", err)
	}

	return eng, nil
}

// announceHiveSubscribe prints the hive-subscribe banner when the loop is
// running (a non-nil done channel), staying quiet when hive is off.
func (a *App) announceHiveSubscribe(hiveDone <-chan struct{}) {
	if hiveDone != nil {
		a.printOutf("hive subscribe loop running every %s\n", hiveSubscribeInterval)
	}
}

// hiveSubscribeInterval is how often the serve process pulls hive tips into the
// suggestion queue. It is a quiet background pull, so the cadence is slow.
const hiveSubscribeInterval = time.Hour

// startHiveSubscribe runs a periodic hive subscribe on its own goroutine when
// [hive] is enabled, landing tips in the suggestion queue so they flow through
// the same human review as local suggestions. It returns nil and starts nothing
// when the hive is disabled. Subscribing is receive-only and never publishes,
// so the loop is safe regardless of the publish gate.
func (a *App) startHiveSubscribe(ctx context.Context, cfg *config.Config, stores *serveStores, logger *slog.Logger) <-chan struct{} {
	if !cfg.Hive.Enabled {
		return nil
	}

	if cfg.HiveNeedsPostgres() {
		logger.Warn("hive subscribe loop not started: the hive requires the postgres store backend",
			"store_backend", cfg.Store.Backend)

		return nil
	}

	coord := newHiveCoordinator(stores.scheds)
	if coord == nil {
		logger.Warn("hive subscribe loop not started: no postgres coordinator for the hive primary")

		return nil
	}

	client, err := a.buildHiveClient(ctx, stores.secrets, cfg)
	if err != nil {
		logger.Warn("hive subscribe loop not started", "error", err)
		closeCoordinator(ctx, coord, logger)

		return nil
	}

	ingester, err := hive.NewIngester(stores.db.suggestions, store.NewID)
	if err != nil {
		logger.Warn("hive subscribe loop not started", "error", err)
		closeCoordinator(ctx, coord, logger)

		return nil
	}

	subscription := &hiveSubscription{
		coord:      coord,
		client:     client,
		ingester:   ingester,
		categories: hiveCategories(cfg.Hive.Categories),
		logger:     logger,
	}
	done := make(chan struct{})

	go func() {
		defer close(done)
		defer closeCoordinator(ctx, coord, logger)

		subscription.run(ctx)
	}()

	return done
}

// hiveSubscription is one node's hive subscribe loop: the coordinator that
// elects the primary, the client it pulls the categories' tips from, and the
// ingester that lands them in the suggestion queue.
type hiveSubscription struct {
	coord      scheduler.Coordinator
	client     *hive.HTTPHiveClient
	ingester   *hive.Ingester
	logger     *slog.Logger
	categories []hive.Category
}

// run pulls tips on the interval until ctx cancels.
func (s *hiveSubscription) run(ctx context.Context) {
	ticker := time.NewTicker(hiveSubscribeInterval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			s.pull(ctx)
		}
	}
}

// pull runs one tick. A failed pull logs and waits for the next tick rather
// than tearing down serve: network tips are a convenience, never
// load-bearing. Only the elected primary pulls; a follower node skips the tick,
// so the cluster ingests each tip once.
func (s *hiveSubscription) pull(ctx context.Context) {
	primary, err := s.coord.Leader(ctx)
	if err != nil {
		s.logger.Warn("hive primary check", "error", err)

		return
	}

	if !primary {
		return
	}

	tips, err := s.client.Subscribe(ctx, s.categories)
	if err != nil {
		s.logger.Warn("hive subscribe", "error", err)

		return
	}

	saved, err := s.ingester.Ingest(ctx, tips)
	if err != nil {
		s.logger.Warn("hive ingest", "error", err)

		return
	}

	if saved > 0 {
		s.logger.Info("hive tips ingested into suggestion queue", "count", saved)
	}
}

// startUsageRefresh runs the [runner.usage] report script on its interval, on
// its own goroutine, closing the returned channel once the loop exits. It starts
// nothing and returns nil when the block probes launchers. The workflow
// scheduler doesn't fit: it fires stored workflows through the run queue, and
// this is one config interval with no workflow behind it.
func (a *App) startUsageRefresh(ctx context.Context, registry *runner.Registry, logger *slog.Logger) <-chan struct{} {
	built, registered := registry.Get(builtins.UsageName)
	if !registered {
		return nil
	}

	usage, isUsage := built.(*builtins.Usage)
	if !isUsage || usage.RefreshInterval() <= 0 {
		return nil
	}

	done := make(chan struct{})

	go func() {
		defer close(done)

		ticker := time.NewTicker(usage.RefreshInterval())
		defer ticker.Stop()

		usage.RunRefresh(ctx, ticker.C, logger)
	}()

	a.printOutf("usage report script running every %s\n", usage.RefreshInterval())

	return done
}

// startSweep runs the retention prune loop on its own goroutine, closing
// the returned channel once the loop exits so shutdown can wait for an
// in-flight pass to finish its writes. With auth on, the same pass clears
// expired denylist rows. The denylist is assigned only when non-nil, so sweep's
// own nil check stays meaningful.
func startSweep(ctx context.Context, cfg *config.Config, pruner sweep.Pruner, keyStore authStore, logger *slog.Logger) <-chan struct{} {
	done := make(chan struct{})

	sweepCfg := &sweep.Config{
		Store:    pruner,
		Interval: cfg.Retention.Sweep,
		Runs:     cfg.Retention.Runs,
		Outputs:  cfg.Retention.Outputs,
		Logger:   logger,
	}

	if keyStore != nil {
		sweepCfg.Denylist = keyStore
	}

	go func() {
		defer close(done)

		sweep.Run(ctx, sweepCfg)
	}()

	return done
}

// attachServeAuth builds the authenticator into stores.authn when auth is on,
// which a non-nil key store means. With auth off it leaves stores.authn nil.
// It returns the failure exit code and false only when the signing material
// does not load. runServe calls it before anything heavier starts, so a
// missing secret fails fast.
func (a *App) attachServeAuth(cfg *config.Config, stores *serveStores) (int, bool) {
	if stores.keyStore == nil {
		return ExitOK, true
	}

	authn, err := buildAuthenticator(cfg, stores.keyStore, a.envLookup(), a.keyHashCost)
	if err != nil {
		a.printErrf("serve: auth: %v\n", err)

		return ExitFailure, false
	}

	stores.authn = authn

	return ExitOK, true
}

// buildAuthenticator wires the authenticator from the config and the signing
// material in the environment, with cost as the decoy's. keyStore must be
// open: a caller with auth off has no store and does not call this.
func buildAuthenticator(cfg *config.Config, keyStore authStore, lookup environ.Lookup, cost auth.HashCost) (*auth.Authenticator, error) {
	material, err := auth.LoadMaterial(cfg.Auth.SigningAlgorithm, lookup.Get)
	if err != nil {
		return nil, fmt.Errorf("load signing material: %w", err)
	}

	return auth.New(keyStore, material, auth.Config{
		Issuer:     cfg.Auth.Issuer,
		Audience:   cfg.Auth.Audience,
		TTL:        cfg.Auth.AccessTokenTTL,
		ClockSkew:  cfg.Auth.ClockSkew,
		RequireExp: cfg.Auth.RequireExp,
		RequireJTI: cfg.Auth.RequireJTI,
		HashCost:   cost,
	}), nil
}

// The daemon runs in a goroutine because a scheduled fire blocks inside the
// daemon loop until its run finishes. Shutdown cancels active runs through the
// manager, which is what unblocks a daemon stuck mid-fire.

// serveUntilCanceled runs the scheduler daemon alongside the API and drains both
// on cancellation. The daemon enqueues each due fire and the worker drains the
// queue through the manager fire runner. The coordinator is the advisory-lock PostgresCoordinator on a
// Postgres backend, so only one serving node fires schedules, and the
// SoloCoordinator on sqlite.
func (a *App) serveUntilCanceled(ctx context.Context, server *api.Server, sched *serveSchedulerDeps) int {
	monitor := newReachMonitor(sched.fanout, a.logger)

	enqueue := scheduler.NewSkipOverlapping(&scheduleEnqueueRunner{queue: sched.queue, logger: a.logger}, sched.queue, a.logger)
	pollRunner := &PollAwareRunner{
		inner: enqueue, queue: sched.queue, sources: sched.sources, pauses: sched.pauses, reach: monitor, logger: a.logger,
	}

	daemonCfg := scheduler.Config{
		Store:  sched.scheds,
		Runner: NewDrainGateRunner(pollRunner, sched.drain, a.logger),
		Logger: a.logger,
	}
	if coord := newCoordinator(sched.scheds); coord != nil {
		daemonCfg.Coordinator = coord
		defer closeCoordinator(ctx, coord, a.logger)
	}

	daemon := scheduler.New(daemonCfg)

	fire := api.NewFireRunner(sched.manager, sched.pauses, a.logger)
	worker := newQueueWorker(&queueWorkerDeps{
		queue:   sched.queue,
		runner:  &QueueRunnerAdapter{fire: fire, reach: monitor},
		cfg:     sched.cfg,
		metrics: sched.metrics,
		fanout:  sched.fanout,
		monitor: monitor,
	}, a.logger)

	daemonDone := make(chan error, oneShotChanSize)
	workerDone := make(chan error, oneShotChanSize)

	go monitor.Run(ctx)
	go func() { daemonDone <- daemon.Run(ctx) }()
	go func() { workerDone <- worker.Run(ctx) }()

	<-ctx.Done()

	shutdownCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), serveShutdownTimeout)
	defer cancel()

	code := ExitOK

	if err := server.Shutdown(shutdownCtx); err != nil {
		a.printErrf("serve: shutdown: %v\n", err)

		code = ExitFailure
	}

	if err := <-daemonDone; err != nil {
		a.printErrf("serve: scheduler: %v\n", err)

		code = ExitFailure
	}

	if err := <-workerDone; err != nil {
		a.printErrf("serve: worker: %v\n", err)

		code = ExitFailure
	}

	return code
}

// serveSchedulerDeps bundles the scheduler and work-queue wiring serve runs: the
// schedule store and coordinator inputs, the manager fire path the worker runs
// jobs through, the queue both share, and the tuning plus metrics for the worker.
type serveSchedulerDeps struct {
	scheds  scheduleStore
	manager *api.Manager
	drain   *api.Drain
	pauses  api.SchedulePauseChecker
	queue   workQueue
	sources poll.Sources
	cfg     *config.Scheduler
	metrics scheduler.QueueMetrics
	fanout  *notify.Fanout
}
