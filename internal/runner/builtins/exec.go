package builtins

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/chadit/CairnOS/internal/procgroup"
	"github.com/chadit/CairnOS/pkg/runner"
)

// ExecName is the registry name of the host exec runner.
const ExecName = "exec"

// cfgKeyEnv names the optional table added to the inherited environment. Values
// are read straight from the config file and never resolved from the secret
// source: an operator who needs a secret here exports it into the serve process
// instead, which keeps this runner out of the credential path entirely.
const cfgKeyEnv = "env"

// paramArgs names the argv list a task supplies. The CLI runners spell the same
// word as a config key (cfgKeyArgs) because their argv is operator-owned; here
// the workflow chooses it, so the two are separate contracts.
const paramArgs = "args"

// paramStdin names the text handed to the command's standard input. A webhook
// receiver reads its payload from stdin, so the same script keeps one contract
// whether a scheduler or an HTTP hop feeds it, and the payload stays out of
// argv where a process listing would expose it.
const paramStdin = "stdin"

// Classified error codes this runner returns. The param codes (missing_command,
// bad_command, bad_workdir, bad_stdin) come from requireStringParam and
// optionalStringParam with the ExecName prefix. exec.timeout is a run past the
// config timeout. A run that the caller's Task.Deadline or context ended comes
// back unclassified, because that caller already knows why.
const (
	codeExecBadArgs  = ExecName + ".bad_" + paramArgs
	codeExecExit     = ExecName + ".exit"
	codeExecStart    = ExecName + ".start"
	codeExecNotFound = ExecName + ".not_found"
	codeExecOutput   = ExecName + ".output"
	codeExecTimeout  = ExecName + ".timeout"
)

// CodeExecDenied is the code of the gate's refusal, permanent or transient.
// Exported so a check made before any run can tell the gate's answer apart from
// a params problem that only matters once the action runs.
const CodeExecDenied = ExecName + ".denied"

// Exec runs one host command per task with the inherited environment and no
// isolation, because the operator's model CLIs and gh hold their logins here.
//
// The action gate is the only control, and an allowed action runs as the serve
// user. allow_actions admits a name only in a file outside the workflows
// directories, which an API caller cannot write.
type Exec struct {
	allowActions map[string]struct{}

	// trusted admits actions from files a trusted source committed; its zero
	// value trusts nothing.
	trusted ExecTrust
	env     []string // "KEY=VALUE" entries appended to the inherited environment

	// inherited is the environment children start from. Nil leaves cmd.Env
	// unset, so the child inherits this process's environment the way it always
	// has; wiring passes os.Environ() and a test passes a fixed slice.
	inherited []string
	timeout   time.Duration
}

// NewExec decodes the runner config block. An absent or empty block builds a
// runner that denies every action, which is what keeps BuildAll green on a host
// that never configured exec. A block the operator actually wrote must carry a
// positive timeout, so a configured runner can never launch without a bound.
func NewExec(cfg map[string]any) (*Exec, error) {
	allowList, err := configStrings(cfg, cfgKeyAllowActions)
	if err != nil {
		return nil, fmt.Errorf(configFailureFormat, ExecName, err)
	}

	timeout, err := decodeExecTimeout(cfg)
	if err != nil {
		return nil, fmt.Errorf(configFailureFormat, ExecName, err)
	}

	env, err := decodeExecEnv(cfg)
	if err != nil {
		return nil, fmt.Errorf(configFailureFormat, ExecName, err)
	}

	return &Exec{allowActions: toSet(allowList), timeout: timeout, env: env}, nil
}

// ExecFactoryWithHostEnv adapts the runner to the registry contract and hands
// every child the rendered host table after the config env table. They cannot
// collide: decodeExecEnv refuses a key with the reserved prefix, so only the
// rendered table writes those names.
// trust names the workflows directory and the trusted sources the gate reads.
func ExecFactoryWithHostEnv(hostEnv, inherited []string, trust ExecTrust) runner.Factory {
	return func(cfg map[string]any) (runner.Runner, error) {
		built, err := NewExec(cfg)
		if err != nil {
			return nil, err
		}

		built.env = append(built.env, hostEnv...)
		built.inherited = inherited
		built.trusted = trust

		return built, nil
	}
}

// Name implements runner.Runner.
func (*Exec) Name() string { return ExecName }

// Validate runs in both engine passes. The gate fires regardless of
// Task.Resolved, since ActionName is never a ${{ }} reference: a denied action
// fails at workflow load, before anything runs. The engine's Validate carries
// no context, so the trusted-source check is bounded by its own timeout.
func (e *Exec) Validate(task *runner.Task) error {
	return e.validateIn(context.Background(), task)
}

// Execute implements runner.Runner. A non-zero exit comes back permanent with
// its code in the message, so the engine's retry policy decides what happens
// next rather than this runner.
func (e *Exec) Execute(ctx context.Context, task *runner.Task) (runner.Result, error) {
	if err := e.validateIn(ctx, task); err != nil {
		return runner.Result{}, err
	}

	command, _ := task.Params[paramCommand].(string)

	runCtx, cancel := e.runContext(ctx, task)
	defer cancel()

	return launchExec(runCtx, func() *exec.Cmd {
		// #nosec G204 -- the gate admits only allow-listed actions from operator
		// files outside the workflows directory, or files a trusted source
		// committed. This runner has no isolation by design (see the type doc); the
		// gate is the trust boundary.
		cmd := exec.CommandContext(runCtx, command, execArgv(task)...)

		// A script can fork a child that inherits stdout, so the deadline kills the
		// whole process group, and WaitDelay bounds the wait on a child that left it.
		cmd.WaitDelay = cliWaitDelay
		groupProcess(cmd)

		cmd.Dir, _ = task.Params[keyWorkdir].(string)

		if e.inherited != nil || len(e.env) > 0 {
			cmd.Env = append(slices.Clone(e.inherited), e.env...)
		}

		cmd.Env = withWorkdirPWD(cmd.Env, cmd.Dir, e.env)

		// A nil Stdin hands the child /dev/null, so an absent param leaves a command
		// that reads stdin seeing EOF straight away instead of blocking on the
		// serve process's own terminal.
		if text, hasStdin := task.Params[paramStdin].(string); hasStdin {
			cmd.Stdin = strings.NewReader(text)
		}

		return cmd
	})
}

// validateIn is Validate under a caller's context, so Execute's cancellation
// reaches the trusted-source check's git calls.
func (e *Exec) validateIn(ctx context.Context, task *runner.Task) error {
	if err := e.gate(ctx, task); err != nil {
		return err
	}

	if err := requireStringParam(task, paramCommand, ExecName); err != nil {
		return err
	}

	if err := validateExecArgs(task); err != nil {
		return err
	}

	if err := optionalStringParam(task, keyWorkdir, ExecName); err != nil {
		return err
	}

	return optionalStringParam(task, paramStdin, ExecName)
}

// gate is the deny-by-default check and the only control this runner has. A
// listed name counts only for an action read from operator files outside the
// workflows directory: an inline or saved definition picks its own names.
// Otherwise the action's files must be committed, unchanged, under a trusted
// source.
func (e *Exec) gate(ctx context.Context, task *runner.Task) error {
	_, listed := e.allowActions[task.ActionName]

	operator, unreadable := e.trusted.operatorFile(task.Definition)
	if listed && operator {
		return nil
	}

	trusted, err := e.trusted.allows(ctx, task.Definition)
	if trusted {
		return nil
	}

	dirs := strings.Join(e.trusted.WorkflowsDirs, ", ")
	refusal := fmt.Sprintf("action %s is in %s allow_actions, but allow_actions admits only a workflow read from a file outside %s",
		task.ActionName, ExecName, dirs)

	switch {
	case !listed:
		refusal = fmt.Sprintf("action %s is not in %s allow_actions", task.ActionName, ExecName)
	case unreadable != "":
		refusal = fmt.Sprintf("action %s is in %s allow_actions, but %s could not be read, so the gate cannot tell whether the workflow lies outside %s",
			task.ActionName, ExecName, unreadable, dirs)
	}

	// A failed check the caller's cancel or deadline cut short says nothing about
	// the file, and the source package can read a cut-short git call as a missing
	// ref, so the caller's own error comes back instead of a denial. A denial
	// that needed no check stays a denial.
	if err != nil && ctx.Err() != nil {
		return fmt.Errorf("check trusted source: %w", ctx.Err())
	}

	// A failed git read says nothing about the file, and the next attempt may
	// get an answer, so it is the one denial a retry can clear.
	if err != nil {
		return &runner.Error{
			Class: runner.ClassTransient, Code: CodeExecDenied,
			Message: fmt.Sprintf("%s, and the trusted-source check failed: %v", refusal, err),
			Cause:   err,
		}
	}

	return &runner.Error{Class: runner.ClassPermanent, Code: CodeExecDenied, Message: refusal}
}

// runContext derives the effective deadline: the config timeout as the
// backstop, Task.Deadline when the engine set an earlier one. Only the config
// timeout ends the context with errConfigTimeout as its cause. The timeout is
// always positive: a written block must set one, and a host with no block,
// whose only way through the gate is a trusted source, gets
// unconfiguredExecTimeout.
func (e *Exec) runContext(ctx context.Context, task *runner.Task) (context.Context, context.CancelFunc) {
	deadline := time.Now().Add(e.timeout)

	if !task.Deadline.IsZero() && task.Deadline.Before(deadline) {
		return context.WithDeadline(ctx, task.Deadline)
	}

	return context.WithDeadlineCause(ctx, deadline, errConfigTimeout)
}

// launchExec runs the command, drains stdout under the shared 1 MiB cap, and
// classifies the outcome. build runs once per start attempt, since an exec.Cmd
// cannot be restarted after a busy executable.
func launchExec(runCtx context.Context, build func() *exec.Cmd) (runner.Result, error) {
	start := time.Now()

	piped, err := startPiped(runCtx, build)
	if err != nil {
		if errors.Is(err, errStdoutPipe) {
			return runner.Result{}, &runner.Error{Class: runner.ClassPermanent, Code: codeExecStart, Message: err.Error(), Cause: err}
		}

		return runner.Result{}, classifyExecStart(runCtx, piped.path, err)
	}

	cmd, stderr := piped.cmd, piped.stderr

	stdoutText, scanErr := collectStdout(runCtx, piped.stdout, nil)

	waitErr := dropCleanExitWaitDelay(runCtx, procgroup.Wait(runCtx, cmd))
	latency := time.Since(start)

	if waitErr != nil {
		return runner.Result{}, classifyExecWait(runCtx, waitErr, stderr.Text())
	}

	if scanErr != nil {
		return runner.Result{}, &runner.Error{
			Class: runner.ClassPermanent, Code: codeExecOutput,
			Message: fmt.Sprintf("read stdout: %v", scanErr), Cause: scanErr,
		}
	}

	return runner.Result{
		Output: stdoutText,
		Usage:  runner.Usage{Latency: latency},
		Meta: map[string]string{
			metaExitCode:   strconv.Itoa(cmd.ProcessState.ExitCode()),
			metaStderrTail: stderr.Text(),
		},
	}, nil
}

// classifyExecStart maps a launch failure. A missing command is permanent, since
// no retry installs it. The config timeout spent at launch is the same
// transient exec.timeout classifyExecWait reports mid-run, because calling it
// permanent would deny the retry a fresh limit could clear. A run the caller's
// deadline or cancel ended comes back unclassified.
func classifyExecStart(runCtx context.Context, command string, err error) error {
	if errors.Is(context.Cause(runCtx), errConfigTimeout) {
		return &runner.Error{
			Class: runner.ClassTransient, Code: codeExecTimeout,
			Message: command + " timed out", Cause: runCtx.Err(),
		}
	}

	if runCtx.Err() != nil {
		return fmt.Errorf("%s: %w", command, runCtx.Err())
	}

	if errors.Is(err, exec.ErrNotFound) || errors.Is(err, fs.ErrNotExist) {
		return &runner.Error{
			Class: runner.ClassPermanent, Code: codeExecNotFound,
			Message: fmt.Sprintf("command %q not found: %v", command, err), Cause: err,
		}
	}

	return &runner.Error{
		Class: runner.ClassPermanent, Code: codeExecStart,
		Message: fmt.Sprintf("start %s: %v", command, err), Cause: err,
	}
}

// classifyExecWait maps a finished-but-failed process. A dead run context wins
// over the exit status because CommandContext kills the child on cancellation,
// so the non-zero exit is an effect of the cancel or the timeout, not the
// command's verdict. The config timeout is a transient exec.timeout, and a run
// the caller's deadline or cancel ended comes back unclassified.
func classifyExecWait(runCtx context.Context, waitErr error, stderrTail string) error {
	if errors.Is(context.Cause(runCtx), errConfigTimeout) {
		return &runner.Error{
			Class: runner.ClassTransient, Code: codeExecTimeout,
			Message: "command timed out", Cause: runCtx.Err(),
		}
	}

	if runCtx.Err() != nil {
		return fmt.Errorf("command: %w", runCtx.Err())
	}

	if exitErr, isExit := errors.AsType[*exec.ExitError](waitErr); isExit {
		message := fmt.Sprintf("command exited with code %d", exitErr.ExitCode())
		if stderrTail != "" {
			message += ": " + stderrTail
		}

		return &runner.Error{Class: runner.ClassPermanent, Code: codeExecExit, Message: message, Cause: exitErr}
	}

	return &runner.Error{
		Class: runner.ClassPermanent, Code: codeExecStart,
		Message: fmt.Sprintf("wait for command: %v", waitErr), Cause: waitErr,
	}
}

// validateExecArgs checks the optional argv list. A whole-value reference is
// still a string during the load-time pass, so that shape defers to the
// launch-time pass the way a string param does.
func validateExecArgs(task *runner.Task) error {
	raw, exists := task.Params[paramArgs]
	if !exists {
		return nil
	}

	if deferred, isText := raw.(string); isText && !task.Resolved && strings.Contains(deferred, refOpen) {
		return nil
	}

	items, isList := raw.([]any)
	if !isList {
		return &runner.Error{
			Class: runner.ClassPermanent, Code: codeExecBadArgs,
			Message: paramArgs + " must be a list of strings",
		}
	}

	return checkArgvStrings(items)
}

// checkArgvStrings rejects the first non-string element, naming its position so
// a long argv points at the entry to fix.
func checkArgvStrings(items []any) error {
	for index, item := range items {
		if _, isString := item.(string); !isString {
			return &runner.Error{
				Class: runner.ClassPermanent, Code: codeExecBadArgs,
				Message: fmt.Sprintf("%s[%d] must be a string, got %T", paramArgs, index, item),
			}
		}
	}

	return nil
}

// execArgv converts the validated argv param into the slice os/exec wants.
// Validate has already proved every element is a string.
func execArgv(task *runner.Task) []string {
	items, isList := task.Params[paramArgs].([]any)
	if !isList {
		return nil
	}

	argv := make([]string, 0, len(items))

	for _, item := range items {
		text, _ := item.(string)
		argv = append(argv, text)
	}

	return argv
}

// decodeExecTimeout reads the wall-clock bound in seconds. It is optional only
// for a block nobody wrote, which builds the deny-everything runner; once a
// block exists the timeout is required, because a host command with no bound
// outlives the schedule that started it.
func decodeExecTimeout(cfg map[string]any) (time.Duration, error) {
	seconds, present, err := configInt(cfg, cfgKeyTimeout)
	if err != nil {
		return 0, err
	}

	if !present {
		return unconfiguredExecTimeout(cfg)
	}

	if seconds <= 0 {
		return 0, fmt.Errorf("%w: %s must be a positive number of seconds", ErrConfigValue, cfgKeyTimeout)
	}

	return time.Duration(seconds) * time.Second, nil
}

// defaultExecTimeout bounds a command on a host with no [runner.exec] block,
// which only a trusted source's action can reach. It matches the engine's stock
// action timeout, so such an action is cut off where any other would be, and an
// earlier engine deadline still wins in runContext.
const defaultExecTimeout = 5 * time.Minute

// unconfiguredExecTimeout decides what an absent timeout means. No keys at all
// is a host that never wrote the block, which gets the default; anything else
// is an operator who wrote a block and left the bound out.
func unconfiguredExecTimeout(cfg map[string]any) (time.Duration, error) {
	if len(cfg) == 0 {
		return defaultExecTimeout, nil
	}

	return 0, fmt.Errorf("%w: %s is required and must be a positive number of seconds",
		ErrConfigValue, cfgKeyTimeout)
}

// decodeExecEnv renders the optional env table into the "KEY=VALUE" form os/exec
// wants, sorted so the child sees a stable environment tail whatever order the
// map iterates in. A non-string value names its own key, since a config file
// with ten entries should not send the operator hunting for the bad one.
func decodeExecEnv(cfg map[string]any) ([]string, error) {
	raw, exists := cfg[cfgKeyEnv]
	if !exists {
		return nil, nil
	}

	table, isTable := raw.(map[string]any)
	if !isTable {
		return nil, fmt.Errorf("%w: %s must be a table of strings", ErrConfigValue, cfgKeyEnv)
	}

	entries := make([]string, 0, len(table))

	for _, name := range slices.Sorted(maps.Keys(table)) {
		if err := checkExecEnvKey(name); err != nil {
			return nil, err
		}

		text, isString := table[name].(string)
		if !isString {
			return nil, fmt.Errorf("%w: %s.%s must be a string, got %T",
				ErrConfigValue, cfgKeyEnv, name, table[name])
		}

		entries = append(entries, name+"="+text)
	}

	return entries, nil
}

// hostEnvPrefix is reserved for the rendered host table. A config env key using
// it would shadow or be shadowed by a rendered entry depending on append order,
// which is a question nobody should have to answer; refusing the key keeps the
// table's one source obvious.
const hostEnvPrefix = "CAIRNOS_HOST_"

// checkExecEnvKey rejects a name os/exec cannot carry, or one that belongs to
// the host table. An empty key, an equals sign inside one, or a NUL byte each
// produce an entry the child ignores or reads as a different variable, so the
// config file would be describing an environment the command never sees.
func checkExecEnvKey(name string) error {
	if name == "" {
		return fmt.Errorf("%w: %s has an empty key", ErrConfigValue, cfgKeyEnv)
	}

	if strings.ContainsAny(name, "=\x00") {
		return fmt.Errorf("%w: %s key %q must not contain an equals sign or a NUL byte",
			ErrConfigValue, cfgKeyEnv, name)
	}

	if strings.HasPrefix(name, hostEnvPrefix) {
		return fmt.Errorf("%w: %s key %q is reserved; %s variables come from the [host.<name>] blocks",
			ErrConfigValue, cfgKeyEnv, name, hostEnvPrefix)
	}

	return nil
}

// withWorkdirPWD appends PWD naming dir to an explicit env. os/exec sets PWD
// only when Env is nil, so an explicit env would hand the child serve's own
// PWD, and a tool that reads PWD would run in the wrong place. A PWD the
// config env table sets wins, and Windows keeps the os/exec behavior of
// leaving PWD alone.
func withWorkdirPWD(env []string, dir string, configured []string) []string {
	if env == nil || dir == "" || runtime.GOOS == "windows" {
		return env
	}

	if slices.ContainsFunc(configured, func(entry string) bool { return strings.HasPrefix(entry, "PWD=") }) {
		return env
	}

	workdir, err := filepath.Abs(dir)
	if err != nil {
		return env
	}

	return append(env, "PWD="+workdir)
}
