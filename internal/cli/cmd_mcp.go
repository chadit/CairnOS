package cli

import (
	"context"
	"encoding/json"
	"flag"
	"path/filepath"

	"github.com/chadit/CairnOS/internal/agentloop"
	"github.com/chadit/CairnOS/internal/api"
	"github.com/chadit/CairnOS/internal/config"
	"github.com/chadit/CairnOS/internal/engine"
	"github.com/chadit/CairnOS/internal/mcp"
	"github.com/chadit/CairnOS/internal/memory"
	"github.com/chadit/CairnOS/internal/rules"
)

const mcpUsage = `usage: cairnos mcp <serve|publish|import> [--dir D]

  serve    Run CairnOS as a stdio MCP server, so an MCP client (Claude, ChatGPT,
           others) can spawn this process and call its tools and resources over
           stdin and stdout. Auth is the process boundary here, not a token.
  publish  Register this node's MCP tools with the configured registry so other
           nodes can discover them. Needs [mcp] registry_url and advertise_url;
           the registry token comes from CAIRNOS_MCP_REGISTRY_TOKEN. Use
           --dry-run to print the record without contacting the registry.
  import   Pull registry records and print mcp_client runner config blocks on
           stdout to paste into your config. Needs [mcp] registry_url.
`

// mcpRegistryAuthEnv holds the bearer token for the MCP registry. It is a
// secret, so it rides the environment rather than the config file, the same
// convention runner API keys and the store DSN follow.
const mcpRegistryAuthEnv = "CAIRNOS_MCP_REGISTRY_TOKEN"

// cmdMCP dispatches the MCP subcommands. Its serve runs the stdio transport
// only; the http transport mounts on the serve process's API mux.
func (a *App) cmdMCP(ctx context.Context, args []string) int {
	if len(args) == 0 {
		a.printErrf("%s", mcpUsage)

		return ExitUsage
	}

	switch args[0] {
	case subcmdServe:
		return a.cmdMCPServe(ctx, args[1:])
	case subcmdPublish:
		return a.cmdMCPPublish(ctx, args[1:])
	case subcmdImport:
		return a.cmdMCPImport(ctx, args[1:])
	default:
		a.printErrf("unknown mcp subcommand %q\n", args[0])
		a.printErrf("%s", mcpUsage)

		return ExitUsage
	}
}

// cmdMCPServe runs the stdio MCP server until the client disconnects or the
// process is interrupted, wiring the same store, memory, registry, and engine
// the API serves over. The authenticator is deliberately nil: the client spawns
// this server as a local subprocess, so the process boundary is the access
// control, and there is no HTTP header to carry a token.
func (a *App) cmdMCPServe(ctx context.Context, args []string) int {
	flags := flag.NewFlagSet("mcp serve", flag.ContinueOnError)
	flags.SetOutput(a.stderr)

	dirFlag := flags.String(flagDir, "", flagDirUsage)

	if code, proceed := parseFlags(flags, args); !proceed {
		return code
	}

	if flags.NArg() > 0 {
		a.printErrf("%s", mcpUsage)

		return ExitUsage
	}

	dir, err := resolveDir(*dirFlag, a.envLookup())
	if err != nil {
		a.printErrf("mcp serve: %v\n", err)

		return ExitFailure
	}

	cmd := storeCommand{label: "mcp serve", dir: *dirFlag}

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

	rulesSvc, _, code, proceed := openAt(ctx, a, cmd, rulesBackends())
	if !proceed {
		return code
	}
	defer a.closeStore(rulesSvc)

	return a.runMCPStdio(ctx, &cfg, dir, mcpStores{db: db, mem: mem, rules: rulesSvc})
}

// mcpStores are the stores a stdio MCP server opens under its home: runs,
// memory, and rules.
type mcpStores struct {
	db    *runStores
	mem   memory.Store
	rules rules.Service
}

// runMCPStdio builds the engine and the MCP service, then serves over stdio
// until ctx cancels. It mirrors the serve wiring's run-side spine (manager,
// engine, registry, sub-workflow resolver) without the telemetry, scheduler, and
// API listeners a stdio MCP server has no use for. The secret source comes
// before the registry, so the credential manager and the runners share one chain.
func (a *App) runMCPStdio(ctx context.Context, cfg *config.Config, dir string, stores mcpStores) int {
	source, closeSource, err := a.buildSecretSource(ctx, dir, cfg)
	if err != nil {
		a.printErrf("mcp serve: %v\n", err)

		return ExitFailure
	}
	defer a.runCloser("secret source", closeSource)

	stores.db.redactWith(source.Known())

	credManager, err := buildCredentialManager(ctx, cfg, source)
	if err != nil {
		a.printErrf("mcp serve: %v\n", err)

		return ExitFailure
	}

	deps := a.registryDeps(cfg, []string{filepath.Join(dir, workflowsDirName), mcpWorkflowsDir(cfg, dir)}, a.logger)
	deps.mem, deps.rulesSvc, deps.credLookup = stores.mem, stores.rules, credManager

	registry, err := newRegistry(ctx, cfg, deps)
	if err != nil {
		a.printErrf("mcp serve: %v\n", err)

		return ExitFailure
	}
	defer a.closeRegistry(registry)

	manager := api.NewManager(a.logger)

	// One resolver serves both the names a client asks to run and the workflow
	// calls inside those runs, so a call resolves in the directory its parent
	// came from, [mcp].workflows_dir included.
	workflowsDir := mcpWorkflowsDir(cfg, dir)
	resolver := api.NewWorkflowResolver(workflowsDir, a.logger)

	engCfg := engineConfig(cfg, source)
	engCfg.NewID = manager.NewID
	engCfg.OnEvent = manager.Dispatch
	engCfg.AgentExecutor = agentloop.New(registry, agentloop.Options{Memory: stores.mem, Steps: stores.db.steps})
	engCfg.Budget = stores.db.spend
	engCfg.Pause = stores.db.pauses
	engCfg.Workflows = resolver

	manager.Bind(engine.New(&engCfg, registry, engine.Stores{RunWriter: stores.db.writer, RunReader: stores.db.reader, ApprovalStore: stores.db.approvals}))

	service, err := mcp.NewService(&mcp.Config{
		Manager:      manager,
		Resolver:     resolver,
		Store:        stores.db.reader,
		Memory:       stores.mem,
		Rules:        newRulesLookup(stores.rules),
		WorkflowsDir: workflowsDir,
		Logger:       a.logger,
	})
	if err != nil {
		a.printErrf("mcp serve: %v\n", err)

		return ExitFailure
	}

	if err := service.ServeStdio(ctx); err != nil {
		a.printErrf("mcp serve: %v\n", err)

		return ExitFailure
	}

	return ExitOK
}

// cmdMCPPublish registers this node's MCP tool catalog with the configured
// registry so other nodes can discover and import it. It reads only the config
// and the network, opening no store: the catalog is built from the same
// constants the server registers, so publish works while serve holds the
// database. --dry-run prints the record without contacting the registry.
func (a *App) cmdMCPPublish(ctx context.Context, args []string) int {
	flags := flag.NewFlagSet("mcp publish", flag.ContinueOnError)
	flags.SetOutput(a.stderr)

	dirFlag := flags.String(flagDir, "", flagDirUsage)
	dryRun := flags.Bool(flagDryRun, false, "print the server record as JSON without contacting the registry")

	if code, proceed := parseFlags(flags, args); !proceed {
		return code
	}

	if flags.NArg() > 0 {
		a.printErrf("%s", mcpUsage)

		return ExitUsage
	}

	cfg, code, proceed := a.loadConfigAt(*dirFlag, "mcp publish")
	if !proceed {
		return code
	}

	if cfg.MCP.AdvertiseURL == "" {
		a.printErrf("mcp publish: set [mcp] advertise_url (or CAIRNOS_MCP_ADVERTISE_URL) to this node's reachable MCP endpoint\n")

		return ExitUsage
	}

	record := mcp.ServerRecord(cfg.MCP.AdvertiseURL, true)

	if *dryRun {
		return a.printMCPRecord(&record)
	}

	if cfg.MCP.RegistryURL == "" {
		a.printErrf("mcp publish: set [mcp] registry_url (or CAIRNOS_MCP_REGISTRY_URL) first, or use --dry-run\n")

		return ExitUsage
	}

	client, err := mcp.NewRegistryClient(cfg.MCP.RegistryURL, a.envLookup().Get(mcpRegistryAuthEnv), nil)
	if err != nil {
		a.printErrf("mcp publish: %v\n", err)

		return ExitFailure
	}

	if err := client.Publish(ctx, &record); err != nil {
		a.printErrf("mcp publish: %v\n", err)

		return ExitFailure
	}

	a.printOutf("published %d tools to %s\n", len(record.Tools), cfg.MCP.RegistryURL)

	return ExitOK
}

// printMCPRecord renders the server record as indented JSON for the --dry-run
// path, so an operator sees what publish would send before sending it.
func (a *App) printMCPRecord(record *mcp.ServerEntry) int {
	encoded, err := json.MarshalIndent(record, "", "  ")
	if err != nil {
		a.printErrf("mcp publish: %v\n", err)

		return ExitFailure
	}

	a.printOutf("%s\n", encoded)

	return ExitOK
}

// cmdMCPImport pulls registry records and prints mcp_client runner config blocks
// on stdout, one per remote tool, for an operator to paste into their config.
// The status line goes to stderr, so `cairnos mcp import >> config.toml`
// captures only the config.
func (a *App) cmdMCPImport(ctx context.Context, args []string) int {
	flags := flag.NewFlagSet("mcp import", flag.ContinueOnError)
	flags.SetOutput(a.stderr)

	dirFlag := flags.String(flagDir, "", flagDirUsage)

	if code, proceed := parseFlags(flags, args); !proceed {
		return code
	}

	if flags.NArg() > 0 {
		a.printErrf("%s", mcpUsage)

		return ExitUsage
	}

	cfg, code, proceed := a.loadConfigAt(*dirFlag, "mcp import")
	if !proceed {
		return code
	}

	if cfg.MCP.RegistryURL == "" {
		a.printErrf("mcp import: set [mcp] registry_url (or CAIRNOS_MCP_REGISTRY_URL) first\n")

		return ExitUsage
	}

	client, err := mcp.NewRegistryClient(cfg.MCP.RegistryURL, a.envLookup().Get(mcpRegistryAuthEnv), nil)
	if err != nil {
		a.printErrf("mcp import: %v\n", err)

		return ExitFailure
	}

	servers, err := client.List(ctx)
	if err != nil {
		a.printErrf("mcp import: %v\n", err)

		return ExitFailure
	}

	rendered, names := mcp.ImportConfig(servers, cfg.MCP.AdvertiseURL)
	a.printOutf("%s", rendered)

	if len(names) == 0 {
		a.printErrf("mcp import: registry returned no importable tools\n")

		return ExitOK
	}

	a.printErrf("imported %d runner block(s) from %s\n", len(names), cfg.MCP.RegistryURL)

	return ExitOK
}

// mcpWorkflowsDir picks the workflows directory the MCP surface lists and
// resolves names in: the [mcp].workflows_dir override when set, else the node's
// standard workflows directory under the home, the same one run and serve use.
func mcpWorkflowsDir(cfg *config.Config, dir string) string {
	if cfg.MCP.WorkflowsDir != "" {
		return cfg.MCP.WorkflowsDir
	}

	return filepath.Join(dir, workflowsDirName)
}
