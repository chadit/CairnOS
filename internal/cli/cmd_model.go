package cli

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/chadit/CairnOS/internal/environ"
	"github.com/chadit/CairnOS/internal/localmodel"
	"github.com/chadit/CairnOS/internal/service"
)

const modelUsage = `usage: cairnos model <setup|status|check|upgrade|uninstall> [flags]

  setup      Download the pinned llama.cpp server and model, write a
             [runner.local] config block, and register the model server as a
             supervised sidecar. --no-service installs the files only;
             --dry-run prints the plan and touches nothing.
  status     Report installed versus pinned versions and whether the server
             answers. --json prints it as one object.
  check      Compare the compiled-in pins against upstream. Exits 0 whether or
             not anything is behind; non-zero only when a lookup fails.
  upgrade    Re-download anything whose pin moved, restart the sidecar, and
             keep the previous runtime until the new one answers.
  uninstall  Stop and deregister the sidecar. Downloads stay unless --purge.

The model runs on CPU. The default download is about 5 GB and the server
holds roughly 7-9 GB of memory at a 32K context.
`

// Flag names shared by the model subcommands. The other commands that register
// a flag of the same name use these too, so one flag is spelled one way.
const (
	flagModel     = "model"
	flagPort      = "port"
	flagThreads   = "threads"
	flagCtxSize   = "ctx-size"
	flagForce     = "force"
	flagOffline   = "offline"
	flagNoService = "no-service"
	flagDryRun    = "dry-run"
	flagJSON      = "json"
	flagPurge     = "purge"
	flagStatus    = "status"
)

// Bounds for the numeric flags. A port must be a real TCP port, and the two
// server knobs must be positive for llama-server to start on them.
const (
	minPort = 1
	maxPort = 65535
)

// stateNotInstalled is what status prints for a component that was never set
// up, on the same line the supervisor state would otherwise occupy.
const stateNotInstalled = "not installed"

// stateUnknown is what status prints for the sidecar when this host has no
// supervisor the service package can detect.
const stateUnknown = "unknown"

// threadHeadroom is how many CPU threads the default leaves for everything
// else. A model server that claims every core starves the engine, the store,
// and whatever else shares the machine, and the tokens-per-second it buys back
// are not worth a node that stops answering while it generates.
const threadHeadroom = 2

// upgradeProbeBudget is how long an upgrade waits for the replaced server to
// answer before rolling back. A cold start maps several gigabytes of weights,
// so the budget is measured in tens of seconds rather than in seconds.
const upgradeProbeBudget = 2 * time.Minute

// localRunnerBlock is the config setup appends. type = "openai" is not a
// claim about who serves the request: llama-server speaks the same
// chat-completions API, so the built-in runner needs only the base_url to
// reach it. The model string is passed through verbatim and llama-server
// accepts any value, so it names the catalog entry for the reader's benefit.
const localRunnerBlock = `
[runner.local]
type = "openai"
model = "%s"
base_url = "%s"
`

// localRunnerHeader is the section header setup looks for before appending, so
// a second run leaves an operator's edited block alone.
const localRunnerHeader = "[runner.local]"

// ModelOptions collects every model subcommand flag; each subcommand
// registers only the ones it honors.
type ModelOptions struct {
	dir       string
	model     string
	port      int
	threads   int
	ctxSize   int
	force     bool
	offline   bool
	noService bool
	dryRun    bool
	jsonOut   bool
	purge     bool

	// upgrade is set by the upgrade subcommand, not a flag: the install then
	// proves the new server answers before discarding the runtime it replaced.
	upgrade bool
}

// cmdModel dispatches the local-model subcommands.
func (a *App) cmdModel(ctx context.Context, args []string) int {
	if len(args) == 0 {
		a.printErrf("%s", modelUsage)

		return ExitUsage
	}

	switch args[0] {
	case subcmdSetup:
		return a.cmdModelInstall(ctx, "model setup", args[1:], false)
	case "upgrade":
		return a.cmdModelInstall(ctx, "model upgrade", args[1:], true)
	case subcmdStatus:
		return a.cmdModelStatus(ctx, args[1:])
	case "check":
		return a.cmdModelCheck(ctx, args[1:])
	case subcmdUninstall:
		return a.cmdModelUninstall(ctx, args[1:])
	case helpShortFlag, helpLongFlag, helpWord:
		// Asking for help is not a typo, so it skips the "unknown subcommand"
		// line the default arm leads with.
		a.printErrf("%s", modelUsage)

		return ExitUsage
	default:
		a.printErrf("unknown model subcommand %q\n", args[0])
		a.printErrf("%s", modelUsage)

		return ExitUsage
	}
}

// installFlags registers the flags setup and upgrade share.
func installFlags(flags *flag.FlagSet, opts *ModelOptions) {
	flags.StringVar(&opts.dir, flagDir, "", flagDirUsage)
	flags.StringVar(&opts.model, flagModel, localmodel.DefaultModel, "catalog model to install")
	flags.IntVar(&opts.port, flagPort, localmodel.DefaultPort, "loopback port the model server listens on")
	flags.IntVar(&opts.threads, flagThreads, DefaultThreads(), "CPU threads the model server may use")
	flags.IntVar(&opts.ctxSize, flagCtxSize, localmodel.DefaultContextSize, "context window in tokens")
	flags.BoolVar(&opts.force, flagForce, false, "re-download and re-extract even when the pins already match")
	flags.BoolVar(&opts.offline, flagOffline, false, "never reach the network; fail when something is not cached")
	flags.BoolVar(&opts.noService, flagNoService, false, "install the files but register no supervised service")
	flags.BoolVar(&opts.dryRun, flagDryRun, false, "print the plan without touching anything")
}

// DefaultThreads leaves threadHeadroom cores for the rest of the machine,
// floored at one so a single-core or dual-core host still gets a server.
func DefaultThreads() int {
	threads := runtime.NumCPU() - threadHeadroom
	if threads < 1 {
		return 1
	}

	return threads
}

// cmdModelInstall runs setup and upgrade, which walk the same path: bring the
// runtime and weights to the pins, write the config block, and put the server
// under supervision. upgrade also proves the new server answers before
// discarding the runtime it replaced.
func (a *App) cmdModelInstall(ctx context.Context, prefix string, args []string, upgrade bool) int {
	flags := flag.NewFlagSet(prefix, flag.ContinueOnError)
	flags.SetOutput(a.stderr)

	var opts ModelOptions

	installFlags(flags, &opts)

	opts.upgrade = upgrade

	if code, proceed := parseFlags(flags, args); !proceed {
		return code
	}

	if err := validateServerFlags(&opts); err != nil {
		a.printErrf("%s: %v\n", prefix, err)

		return ExitFailure
	}

	target, err := ResolveModelTarget(&opts, a.envLookup())
	if err != nil {
		a.printErrf("%s: %v\n", prefix, err)

		return ExitFailure
	}

	if opts.dryRun {
		a.printInstallPlan(prefix, target, &opts)

		return ExitOK
	}

	return a.applyInstall(ctx, prefix, target, &opts)
}

// ModelTarget is everything an install pass needs that comes from flags and
// the catalog rather than from the network.
type ModelTarget struct {
	home   string
	layout localmodel.Layout
	model  localmodel.Model
	build  localmodel.Build
}

// ResolveModelTarget turns the flags into the home, catalog entry, and
// platform build an install pass works against.
func ResolveModelTarget(opts *ModelOptions, lookup environ.Lookup) (*ModelTarget, error) {
	// Only the port is checked here. Every subcommand that resolves a target
	// carries one, while the two server knobs exist on setup and upgrade alone
	// and are checked where they are registered.
	if err := validatePortFlag(opts.port); err != nil {
		return nil, err
	}

	home, err := resolveDir(opts.dir, lookup)
	if err != nil {
		return nil, err
	}

	model, err := localmodel.Lookup(opts.model)
	if err != nil {
		return nil, fmt.Errorf("resolve model: %w", err)
	}

	build, err := localmodel.HostBuild()
	if err != nil {
		return nil, fmt.Errorf("resolve runtime build: %w", err)
	}

	return &ModelTarget{home: home, layout: localmodel.NewLayout(home), model: model, build: build}, nil
}

// validatePortFlag rejects a port the server cannot listen on or the probe
// cannot reach.
func validatePortFlag(port int) error {
	if port < minPort || port > maxPort {
		return fmt.Errorf("%w: --%s must be between %d and %d, got %d",
			errFlagValue, flagPort, minPort, maxPort, port)
	}

	return nil
}

// validateServerFlags rejects thread and context values llama-server cannot
// start on, before anything is downloaded or any supervisor file is written.
func validateServerFlags(opts *ModelOptions) error {
	if opts.threads < 1 {
		return fmt.Errorf("%w: --%s must be at least 1, got %d", errFlagValue, flagThreads, opts.threads)
	}

	if opts.ctxSize < 1 {
		return fmt.Errorf("%w: --%s must be at least 1, got %d", errFlagValue, flagCtxSize, opts.ctxSize)
	}

	return nil
}

// printInstallPlan renders what setup or upgrade would do without doing it.
func (a *App) printInstallPlan(prefix string, target *ModelTarget, opts *ModelOptions) {
	a.printOutf("plan: %s\n", prefix)
	a.printOutf("runtime: %s %s (%s) %s -> %s\n",
		localmodel.RuntimeName, localmodel.PinnedVersion, localmodel.PinnedBuild,
		target.build.Asset, target.layout.RuntimeDir())
	a.printOutf("model:   %s %s (%d bytes) -> %s\n",
		target.model.Name, target.model.File, target.model.Bytes, target.layout.ModelPath(&target.model))
	a.printOutf("config:  %s\n", configBlockPlan(target.home, opts.port))

	if opts.noService {
		a.printOutf("service: skipped (--no-service)\n")

		return
	}

	plan, err := sidecarPlan(target, opts)
	if err != nil {
		a.printOutf("service: %v\n", err)

		return
	}

	a.printOutf("%s", service.Describe(plan))
}

// configBlockPlan describes what the config step would do, so a dry run says
// whether an existing block would be left alone.
func configBlockPlan(home string, port int) string {
	path := filepath.Join(home, configFileName)

	present, err := hasLocalRunnerBlock(home)
	if err != nil {
		return fmt.Sprintf("cannot read %s: %v", path, err)
	}

	if present {
		return localRunnerHeader + " already present in " + path
	}

	return "append " + localRunnerHeader + " (base_url " + fmt.Sprintf(localmodel.BaseURLFormat, port) + ") to " + path
}

// applyInstall performs the install, writes the config block, and puts the
// server under supervision.
func (a *App) applyInstall(ctx context.Context, prefix string, target *ModelTarget, opts *ModelOptions) int {
	result, err := localmodel.Install(ctx, &localmodel.InstallOptions{
		Layout: target.layout,
		Model:  target.model,
		Fetch:  localmodel.FetchOptions{Force: opts.force, Offline: opts.offline, Progress: a.stderr},
	})
	if err != nil {
		a.printErrf("%s: %v\n", prefix, err)

		return ExitFailure
	}

	a.printInstallResult(target, &result)

	if err := a.WriteConfigBlock(target.home, target.model.Name, opts.port); err != nil {
		a.printErrf("%s: %v\n", prefix, err)

		return ExitFailure
	}

	if opts.noService {
		a.printOutf("service: skipped (--no-service); start it with: %s\n", ManualStartHint(target, opts))

		return a.settleRuntime(target, &result, nil)
	}

	if !a.installSidecar(ctx, prefix, target, opts) {
		return ExitFailure
	}

	if !opts.upgrade {
		a.printOutf("check it: cairnos model status\n")

		return a.settleRuntime(target, &result, nil)
	}

	return a.settleRuntime(target, &result, a.verifyUpgrade(ctx, opts.port))
}

// printInstallResult reports what the pass changed, so a re-run that
// downloaded nothing reads differently from a fresh install.
func (a *App) printInstallResult(target *ModelTarget, result *localmodel.InstallResult) {
	a.printOutf("runtime: %s %s (%s) %s -> %s\n",
		localmodel.RuntimeName, localmodel.PinnedVersion, localmodel.PinnedBuild,
		changeWord(result.RuntimeInstalled), result.ServerPath)
	a.printOutf("model:   %s %s -> %s\n", target.model.Name, changeWord(result.ModelInstalled), result.ModelPath)
}

// changeWord says whether a component was fetched or was already in place.
func changeWord(installed bool) string {
	if installed {
		return "installed"
	}

	return "already installed"
}

// installSidecar registers and starts the model server under the host's
// supervisor. It reports whether the server is supervised; on false the
// failure is already printed.
func (a *App) installSidecar(ctx context.Context, prefix string, target *ModelTarget, opts *ModelOptions) bool {
	plan, err := sidecarPlan(target, opts)
	if err != nil {
		a.printErrf("%s: %v\n", prefix, err)
		a.printErrf("%s: the runtime and model are installed; re-run with --%s to skip this step\n",
			prefix, flagNoService)
		a.printErrf("%s: start the server yourself with: %s\n", prefix, ManualStartHint(target, opts))

		return false
	}

	notices, err := service.Apply(ctx, plan, service.ExecCommand)
	if err != nil {
		a.printErrf("%s: %v\n", prefix, err)

		return false
	}

	a.printOutf("service: %s\n", plan.Label)

	for _, notice := range notices {
		a.printOutf("%s\n", notice)
	}

	return true
}

// sidecarPlan builds the supervisor plan for the model server on this host.
func sidecarPlan(target *ModelTarget, opts *ModelOptions) (*service.Plan, error) {
	host, err := service.DetectHost()
	if err != nil {
		return nil, fmt.Errorf("detect host: %w", err)
	}

	plan, err := service.PlanSidecarSetup(host, service.SidecarOptions{
		Home:        target.home,
		Server:      target.layout.ServerPath(),
		Model:       target.layout.ModelPath(&target.model),
		Port:        opts.port,
		Threads:     opts.threads,
		ContextSize: opts.ctxSize,
	})
	if err != nil {
		return nil, fmt.Errorf("plan the local model service: %w", err)
	}

	return &plan, nil
}

// verifyUpgrade waits for the freshly restarted server to answer its models
// endpoint. A nil result means the new runtime earned the right to replace the
// old one.
func (a *App) verifyUpgrade(ctx context.Context, port int) error {
	baseURL := fmt.Sprintf(localmodel.BaseURLFormat, port)
	a.printOutf("waiting for %s to answer\n", baseURL)

	if err := localmodel.WaitHealthy(ctx, nil, baseURL, upgradeProbeBudget); err != nil {
		return fmt.Errorf("verify the upgraded server: %w", err)
	}

	return nil
}

// settleRuntime decides the fate of a displaced runtime: discard it when the
// pass succeeded, restore it when the new server never answered. Rollback
// restores the install record with the binary, so status and the next pass
// agree with disk. A rollback failure joins the original error rather than
// replacing it; the first error is what the operator acts on.
func (a *App) settleRuntime(target *ModelTarget, result *localmodel.InstallResult, cause error) int {
	if cause == nil {
		if err := target.layout.CommitRuntime(); err != nil {
			a.printErrf("model: %v\n", err)
		}

		return ExitOK
	}

	a.printErrf("model upgrade: %v\n", cause)

	if err := localmodel.Rollback(target.layout, result); err != nil {
		a.printErrf("model upgrade: restoring the previous runtime failed: %v\n", err)

		return ExitFailure
	}

	a.printErrf("model upgrade: restored the previous runtime; restart it with: cairnos model setup\n")

	return ExitFailure
}

// ManualStartHint is the command that starts the server by hand. Both callers
// need it: --no-service asked for no supervisor, and a host this package
// cannot supervise, Windows today, has no other way to run what it just
// downloaded.
func ManualStartHint(target *ModelTarget, opts *ModelOptions) string {
	return fmt.Sprintf("%s -m %s --host 127.0.0.1 --port %d --threads %d --ctx-size %d --jinja",
		target.layout.ServerPath(), target.layout.ModelPath(&target.model),
		opts.port, opts.threads, opts.ctxSize)
}

// WriteConfigBlock appends the [runner.local] block unless the config already
// carries one, keeping every byte already there because config.toml belongs to
// the operator: an edited base_url or an added key survives a re-run. The file
// is replaced atomically, the way `cairnos config` edits it, so a reader never
// sees half a block, and a symlinked config keeps its link.
func (a *App) WriteConfigBlock(home, modelName string, port int) error {
	shown := filepath.Join(home, configFileName)

	path, src, mode, err := readConfigIn(home)

	missing := errors.Is(err, fs.ErrNotExist)
	if err != nil && !missing {
		return err
	}

	if missing {
		if danglingErr := refuseDanglingLink(shown); danglingErr != nil {
			return danglingErr
		}
	}

	if declaresLocalRunner(src) {
		a.printOutf("config:  %s already present in %s\n", localRunnerHeader, shown)

		return nil
	}

	if mkdirErr := os.MkdirAll(home, dirPerm); mkdirErr != nil {
		return fmt.Errorf("create %s: %w", home, mkdirErr)
	}

	block := fmt.Sprintf(localRunnerBlock, modelName, fmt.Sprintf(localmodel.BaseURLFormat, port))

	if missing {
		path, mode = shown, filePerm
	}

	if writeErr := a.writeFileAtomic(path, append(src, block...), mode); writeErr != nil {
		return writeErr
	}

	a.printOutf("config:  added %s to %s\n", localRunnerHeader, shown)

	return nil
}

// refuseDanglingLink refuses a config path that is a symlink to a file that
// does not exist. Writing the block there would replace the link with a plain
// file and lose where the operator meant the config to live.
func refuseDanglingLink(path string) error {
	info, err := os.Lstat(path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}

	if err != nil {
		return fmt.Errorf("inspect the config: %w", err)
	}

	if info.Mode()&fs.ModeSymlink == 0 {
		return nil
	}

	target, err := os.Readlink(path)
	if err != nil {
		return fmt.Errorf("read the config link: %w", err)
	}

	return fmt.Errorf("%w: %s points at %s, which does not exist; create the target or remove the link",
		errDanglingConfig, path, target)
}

// hasLocalRunnerBlock reports whether the config under home already declares
// the local runner. A missing file is not an error: there is simply no block
// yet.
func hasLocalRunnerBlock(home string) (bool, error) {
	_, src, _, err := readConfigIn(home)
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}

	if err != nil {
		return false, err
	}

	return declaresLocalRunner(src), nil
}

// declaresLocalRunner reports whether config text carries the local runner's
// table header on a line of its own.
func declaresLocalRunner(src []byte) bool {
	for line := range strings.Lines(string(src)) {
		if strings.TrimSpace(line) == localRunnerHeader {
			return true
		}
	}

	return false
}

// cmdModelCheck compares the compiled-in pins against upstream. It exits
// non-zero only when a lookup fails: "an update exists" is information, not a
// failure, and the CI job that reads this decides what to do with it.
func (a *App) cmdModelCheck(ctx context.Context, args []string) int {
	const prefix = "model check"

	flags := flag.NewFlagSet(prefix, flag.ContinueOnError)
	flags.SetOutput(a.stderr)

	jsonOut := flags.Bool(flagJSON, false, "print the report as JSON")

	if code, proceed := parseFlags(flags, args); !proceed {
		return code
	}

	report, err := localmodel.Check(ctx, localmodel.NewUpstream(localmodel.UpstreamOptions{}))
	if err != nil {
		a.printErrf("%s: %v\n", prefix, err)

		return ExitFailure
	}

	if !*jsonOut {
		for _, line := range report.Lines() {
			a.printOutf("%s\n", line)
		}

		return ExitOK
	}

	encoded, err := report.JSON()
	if err != nil {
		a.printErrf("%s: %v\n", prefix, err)

		return ExitFailure
	}

	a.printOutf("%s", encoded)

	return ExitOK
}

// modelStatus is what `model status` reports: what is installed, whether it
// matches the pins, and whether the server is answering.
type modelStatus struct {
	Service       string          `json:"service"`
	ServiceLabel  string          `json:"service_label"`
	Endpoint      string          `json:"endpoint"`
	Runtime       statusComponent `json:"runtime"`
	Model         statusComponent `json:"model"`
	ServerAnswers bool            `json:"server_answers"`
}

// statusComponent compares one installed component against its pin.
type statusComponent struct {
	Installed string `json:"installed"`
	Pinned    string `json:"pinned"`
	Matches   bool   `json:"matches"`
}

// cmdModelStatus reports installed versus pinned and whether the server is up.
func (a *App) cmdModelStatus(ctx context.Context, args []string) int {
	const prefix = "model status"

	flags := flag.NewFlagSet(prefix, flag.ContinueOnError)
	flags.SetOutput(a.stderr)

	var opts ModelOptions

	flags.StringVar(&opts.dir, flagDir, "", flagDirUsage)
	flags.StringVar(&opts.model, flagModel, localmodel.DefaultModel, "catalog model to report on")
	flags.IntVar(&opts.port, flagPort, localmodel.DefaultPort, "loopback port the model server listens on")
	flags.BoolVar(&opts.jsonOut, flagJSON, false, "print the report as JSON")

	if code, proceed := parseFlags(flags, args); !proceed {
		return code
	}

	target, err := ResolveModelTarget(&opts, a.envLookup())
	if err != nil {
		a.printErrf("%s: %v\n", prefix, err)

		return ExitFailure
	}

	status, err := collectStatus(ctx, target, &opts, a.modelProbeClient())
	if err != nil {
		a.printErrf("%s: %v\n", prefix, err)

		return ExitFailure
	}

	return a.printStatus(prefix, status, opts.jsonOut)
}

// modelProbeClient is the client status probes the model server with. It rides
// the runner transport, which already stands in for the model server the
// runners call; nil is http.DefaultTransport, the probe's own default.
func (a *App) modelProbeClient() *http.Client {
	return &http.Client{Timeout: localmodel.ProbeTimeout, Transport: a.runnerTransport}
}

// collectStatus reads the manifest, asks the supervisor for the service state,
// and probes the endpoint through client.
func collectStatus(ctx context.Context, target *ModelTarget, opts *ModelOptions, client *http.Client) (*modelStatus, error) {
	manifest, _, err := localmodel.LoadManifest(target.layout.ManifestPath())
	if err != nil {
		return nil, fmt.Errorf("read the install record: %w", err)
	}

	endpoint := fmt.Sprintf(localmodel.BaseURLFormat, opts.port)
	status := &modelStatus{
		Runtime: statusComponent{
			Installed: installedRuntimeText(&manifest),
			Pinned:    localmodel.PinnedVersion + " (" + localmodel.PinnedBuild + ")",
			Matches:   manifest.RuntimeMatches(&target.build),
		},
		Model: statusComponent{
			Installed: installedModelText(&manifest),
			Pinned:    target.model.Name + " " + localmodel.ShortDigest(target.model.SHA256),
			Matches:   manifest.ModelMatches(&target.model),
		},
		Endpoint:      endpoint,
		ServerAnswers: localmodel.Probe(ctx, client, endpoint) == nil,
	}

	status.ServiceLabel, status.Service = serviceState(ctx)

	return status, nil
}

// serviceState asks the host supervisor what it thinks of the sidecar.
func serviceState(ctx context.Context) (string, string) {
	host, err := service.DetectHost()
	if err != nil {
		return "", stateUnknown
	}

	install, err := service.SidecarInstall(host)
	if err != nil {
		return "", "unsupported"
	}

	if _, statErr := os.Stat(install.UnitPath); statErr != nil {
		return install.Label, stateNotInstalled
	}

	output, runErr := service.ExecCommand(ctx, install.StatusArgv)

	return install.Label, service.SummarizeStatus(install, output, runErr)
}

// installedRuntimeText names the runtime the manifest records, or says nothing
// is installed.
func installedRuntimeText(manifest *localmodel.Manifest) string {
	if manifest.Runtime.Version == "" {
		return stateNotInstalled
	}

	return manifest.Runtime.Version + " (" + manifest.Runtime.Build + ")"
}

// installedModelText names the model the manifest records.
func installedModelText(manifest *localmodel.Manifest) string {
	if manifest.Model.Name == "" {
		return stateNotInstalled
	}

	return manifest.Model.Name + " " + localmodel.ShortDigest(manifest.Model.SHA256)
}

// printStatus renders the status report and picks the exit code: healthy only
// when both components match their pins and the server answers.
func (a *App) printStatus(prefix string, status *modelStatus, asJSON bool) int {
	if asJSON {
		raw, err := json.MarshalIndent(status, "", "  ")
		if err != nil {
			a.printErrf("%s: %v\n", prefix, err)

			return ExitFailure
		}

		a.printOutf("%s\n", raw)

		return statusExitCode(status)
	}

	a.printOutf("runtime: %s, pinned %s %s\n",
		status.Runtime.Installed, status.Runtime.Pinned, matchWord(status.Runtime.Matches))
	a.printOutf("model:   %s, pinned %s %s\n",
		status.Model.Installed, status.Model.Pinned, matchWord(status.Model.Matches))
	a.printOutf("service: %s %s\n", status.ServiceLabel, status.Service)
	a.printOutf("server:  %s %s\n", status.Endpoint, answerWord(status.ServerAnswers))

	return statusExitCode(status)
}

// statusExitCode reports the CLI exit code for a status snapshot: failure when
// any component is out of pin or the server didn't answer, success otherwise.
func statusExitCode(status *modelStatus) int {
	if !status.Runtime.Matches || !status.Model.Matches || !status.ServerAnswers {
		return ExitFailure
	}

	return ExitOK
}

// matchWord is the trailing verdict on an installed-versus-pinned line.
func matchWord(matches bool) string {
	if matches {
		return "(match)"
	}

	return "(run: cairnos model setup)"
}

// answerWord says whether the endpoint responded.
func answerWord(answers bool) string {
	if answers {
		return "(answering)"
	}

	return "(not answering)"
}

// modelUninstallPrefix labels the uninstall command's flag set and errors.
const modelUninstallPrefix = "model uninstall"

// cmdModelUninstall stops and deregisters the sidecar, keeping the downloads
// unless --purge asks for the disk space back.
func (a *App) cmdModelUninstall(ctx context.Context, args []string) int {
	flags := flag.NewFlagSet(modelUninstallPrefix, flag.ContinueOnError)
	flags.SetOutput(a.stderr)

	var opts ModelOptions

	flags.StringVar(&opts.dir, flagDir, "", flagDirUsage)
	flags.BoolVar(&opts.dryRun, flagDryRun, false, "print the plan without touching anything")
	flags.BoolVar(&opts.purge, flagPurge, false, "also delete the downloaded runtime and model")

	if code, proceed := parseFlags(flags, args); !proceed {
		return code
	}

	home, err := resolveDir(opts.dir, a.envLookup())
	if err != nil {
		a.printErrf("%s: %v\n", modelUninstallPrefix, err)

		return ExitFailure
	}

	plan, err := uninstallPlan()
	if err != nil {
		a.printErrf("%s: %v\n", modelUninstallPrefix, err)

		return ExitFailure
	}

	if opts.dryRun {
		a.printOutf("%s", service.Describe(plan))
		a.printOutf("%s\n", purgePlan(home, opts.purge))

		return ExitOK
	}

	return a.applyUninstall(ctx, plan, home, opts.purge)
}

// uninstallPlan builds the sidecar removal plan for this host.
func uninstallPlan() (*service.Plan, error) {
	host, err := service.DetectHost()
	if err != nil {
		return nil, fmt.Errorf("detect host: %w", err)
	}

	plan, err := service.PlanSidecarUninstall(host)
	if err != nil {
		return nil, fmt.Errorf("plan the local model service removal: %w", err)
	}

	return &plan, nil
}

// purgePlan describes what --purge would delete, or what it leaves behind.
func purgePlan(home string, purge bool) string {
	root := localmodel.NewLayout(home).Root()
	if purge {
		return "rm -r: " + root
	}

	return "keep: " + root + " (pass --" + flagPurge + " to delete it)"
}

// applyUninstall removes the service and, with --purge, the downloads.
func (a *App) applyUninstall(ctx context.Context, plan *service.Plan, home string, purge bool) int {
	notices, err := service.Apply(ctx, plan, service.ExecCommand)
	if err != nil {
		a.printErrf("%s: %v\n", modelUninstallPrefix, err)

		return ExitFailure
	}

	a.printOutf("uninstalled: %s\n", plan.Label)

	for _, notice := range notices {
		a.printOutf("%s\n", notice)
	}

	layout := localmodel.NewLayout(home)

	if !purge {
		a.printOutf("kept: %s\n", layout.Root())

		return ExitOK
	}

	if err := layout.Purge(); err != nil {
		a.printErrf("%s: %v\n", modelUninstallPrefix, err)

		return ExitFailure
	}

	a.printOutf("deleted: %s\n", layout.Root())

	return ExitOK
}
