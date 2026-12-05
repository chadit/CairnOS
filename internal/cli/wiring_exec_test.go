package cli_test

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/chadit/CairnOS/internal/cli"
)

// execWorkflow names the exec runner and an action the config block allows, so
// a pass proves the wiring registered the built-in and the gate let the action
// through. The command echoes a variable only the config env table sets.
const execWorkflow = `
[workflow]
name = "exec_wired"

[action.reconcile]
runner = "exec"
params = { command = "/bin/sh", args = ["-c", "printf '%s' \"$CAIRNOS_EXEC_MARKER\""] }
`

// deniedExecWorkflow names an action the config block does not allow.
const deniedExecWorkflow = `
[workflow]
name = "exec_denied"

[action.not_listed]
runner = "exec"
params = { command = "/bin/true" }
`

// appendExecBlock adds a [runner.exec] block to the scaffolded config.
func appendExecBlock(t *testing.T, dir string) {
	t.Helper()

	block := "\n[runner.exec]\n" +
		"allow_actions = [\"reconcile\"]\n" +
		"timeout       = 30\n" +
		"env           = { CAIRNOS_EXEC_MARKER = \"from-config\" }\n"

	appendConfig(t, dir, block)
}

func TestRunExecutesHostExecRunnerFromConfig(t *testing.T) {
	t.Parallel()

	dir := initDir(t)
	appendExecBlock(t, dir)
	path := writeOperatorWorkflow(t, execWorkflow)

	code, stdout, stderr := runCLI(t, runCmd, path, flagDirArg, dir)
	if code != cli.ExitOK {
		t.Fatalf("run exited %d: %s", code, stderr)
	}

	if !strings.Contains(stdout, "succeeded") {
		t.Fatalf("summary missing success:\n%s", stdout)
	}

	if got := onlyActionOutput(t, dir); got != "from-config" {
		t.Fatalf("stored output = %#v, want the config env value", got)
	}
}

// TestRunRefusesAnExecActionOutsideAllowActions proves the gate reaches the
// workflow load pass, so a denied action never launches anything.
func TestRunRefusesAnExecActionOutsideAllowActions(t *testing.T) {
	t.Parallel()

	dir := initDir(t)
	appendExecBlock(t, dir)
	path := writeWorkflow(t, dir, deniedExecWorkflow)

	code, _, stderr := runCLI(t, runCmd, path, flagDirArg, dir)
	if code != cli.ExitUsage {
		t.Fatalf("run exited %d, want %d (stderr: %s)", code, cli.ExitUsage, stderr)
	}

	if !strings.Contains(stderr, "is not in exec allow_actions") {
		t.Fatalf("stderr does not name the gate:\n%s", stderr)
	}
}

// TestRunRefusesAListedExecActionFromTheWorkflowsDir proves allow_actions does
// not count for a file in the home's workflows directory, which the API can
// write, so a listed action there fails the load pass and never launches.
func TestRunRefusesAListedExecActionFromTheWorkflowsDir(t *testing.T) {
	t.Parallel()

	dir := initDir(t)
	appendExecBlock(t, dir)
	path := writeWorkflow(t, dir, execWorkflow)

	code, _, stderr := runCLI(t, runCmd, path, flagDirArg, dir)
	if code != cli.ExitUsage {
		t.Fatalf("run exited %d, want %d (stderr: %s)", code, cli.ExitUsage, stderr)
	}

	if !strings.Contains(stderr, "action reconcile is in exec allow_actions, but allow_actions admits only a workflow read from a file outside") {
		t.Fatalf("stderr does not name the workflows-directory rule:\n%s", stderr)
	}
}

// registeredExecWorkflow carries a schedule so both registration commands
// accept its shape, and runs the exec action the config block lists.
const registeredExecWorkflow = `
[workflow]
name     = "exec_registered"
schedule = "@hourly"

[action.reconcile]
runner = "exec"
params = { command = "/bin/true" }
`

// workflowsDirRefusal is how the gate's refusal of a listed action read from
// the workflows directory starts.
const workflowsDirRefusal = "action reconcile is in exec allow_actions, but allow_actions admits only a workflow read from a file outside"

// TestRegistrationRefusesAWorkflowTheExecGateRefuses covers `schedule add` and
// `webhook add`: a listed exec action in the workflows directory is refused when
// it is registered, with the gate's own message, while the same workflow kept
// in an operator's file registers.
func TestRegistrationRefusesAWorkflowTheExecGateRefuses(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name     string
		command  []string
		accepted bool
	}{
		{name: "schedule add, workflows directory", command: []string{scheduleCmd, scheduleArgAdd}},
		{name: "webhook add, workflows directory", command: []string{webhookCmd, webhookArgAdd}},
		{name: "schedule add, operator file", command: []string{scheduleCmd, scheduleArgAdd}, accepted: true},
		{name: "webhook add, operator file", command: []string{webhookCmd, webhookArgAdd}, accepted: true},
	}

	for _, tt := range cases {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			dir := initDir(t)
			appendExecBlock(t, dir)
			path := writeOperatorWorkflow(t, registeredExecWorkflow)

			if !tt.accepted {
				path = writeWorkflow(t, dir, registeredExecWorkflow)
			}

			code, _, stderr := runCLI(t, append(tt.command, path, flagDirArg, dir)...)

			if tt.accepted {
				if code != cli.ExitOK {
					t.Fatalf("exited %d, want %d for an operator file (stderr: %s)", code, cli.ExitOK, stderr)
				}

				return
			}

			if code != cli.ExitUsage || !strings.Contains(stderr, workflowsDirRefusal) {
				t.Fatalf("exited %d with stderr %q, want %d and the gate's refusal", code, stderr, cli.ExitUsage)
			}
		})
	}
}

// fallbackExecWorkflow runs the listed action on mock, with exec as a
// fallback. The %s slot is empty or the action's own fallback line, so one body
// serves both the per-action list and the engine-wide one.
const fallbackExecWorkflow = `
[workflow]
name     = "exec_fallback"
schedule = "@hourly"

[action.reconcile]
runner = "mock"
%s
params = { command = "/bin/true" }
`

// TestRegistrationFollowsTheFallbackChain covers an action that reaches exec
// only as a fallback, through its own list or through [engine.fallback]. A run
// hands it to the gate as soon as mock fails, so registering it from the
// workflows directory is refused the same way.
func TestRegistrationFollowsTheFallbackChain(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name         string
		actionLine   string
		engineConfig string
	}{
		{name: "fallback listed on the action", actionLine: `fallback = ["exec"]`},
		{name: "fallback from [engine.fallback]", engineConfig: "\n[engine.fallback]\nmock = [\"exec\"]\n"},
	}

	for _, tt := range cases {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			dir := initDir(t)
			appendExecBlock(t, dir)
			appendConfig(t, dir, tt.engineConfig)
			path := writeWorkflow(t, dir, fmt.Sprintf(fallbackExecWorkflow, tt.actionLine))

			code, _, stderr := runCLI(t, scheduleCmd, scheduleArgAdd, path, flagDirArg, dir)
			if code != cli.ExitUsage || !strings.Contains(stderr, workflowsDirRefusal) {
				t.Fatalf("exited %d with stderr %q, want %d and the gate's refusal", code, stderr, cli.ExitUsage)
			}
		})
	}
}

// unfinishedCheckWarning is how the add-time warning starts when the gate
// could not finish its check.
const unfinishedCheckWarning = "warning: the exec gate could not finish its check"

// TestRegistrationWarnsWhenTheTrustCheckCannotFinish covers a trusted-source
// check whose git read fails, as it does when the command runs as a user git
// will not serve. That answer says nothing about the file, so the add goes
// ahead with a warning and serve decides when the action runs.
func TestRegistrationWarnsWhenTheTrustCheckCannotFinish(t *testing.T) {
	t.Parallel()

	for _, command := range [][]string{{scheduleCmd, scheduleArgAdd}, {webhookCmd, webhookArgAdd}} {
		t.Run(strings.Join(command, " "), func(t *testing.T) {
			t.Parallel()

			dir := initDir(t)
			appendExecBlock(t, dir)

			// The trusted source's dest is a plain directory, so every git read
			// in it fails.
			dest := t.TempDir()
			appendConfig(t, dir, fmt.Sprintf("\n[source.automation]\nrepo    = %q\ndest    = %q\ntrusted = true\n",
				"https://example.invalid/automation.git", dest))

			body := strings.Replace(registeredExecWorkflow, "[action.reconcile]", "[action.deploy]", 1)

			path := filepath.Join(dest, "deploy.toml")
			if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
				t.Fatalf("write the trusted-source workflow: %v", err)
			}

			code, _, stderr := runCLI(t, append(command, path, flagDirArg, dir)...)
			if code != cli.ExitOK || !strings.Contains(stderr, unfinishedCheckWarning) {
				t.Fatalf("exited %d with stderr %q, want %d and a warning that the check did not finish", code, stderr, cli.ExitOK)
			}
		})
	}
}
