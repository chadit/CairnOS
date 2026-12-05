package cli_test

import (
	"strings"
	"testing"
	"time"

	"github.com/chadit/CairnOS/internal/cli"
	"github.com/chadit/CairnOS/internal/store"
	"github.com/chadit/CairnOS/pkg/runner"
)

// The run the steps tests seed: one agent action that recorded three steps and
// one plain action that recorded none.
const (
	stepsRunID       = "steps-run"
	stepsAgentAction = "brain"
	stepsPlainAction = "fetch"
	stepsSubcommand  = "steps"
	stepsTool        = "http"

	// The lines a step with no tool and no input prints.
	stepsNoTool  = "Tool:   -"
	stepsNoInput = "Input:  null"
)

// seedAgentSteps stores the steps run in dir's store. The steps go in newest
// first, so a view that kept insertion order would print them backwards.
func seedAgentSteps(t *testing.T, dir string) {
	t.Helper()

	db := openRunStore(t, dir)
	ctx := t.Context()
	created := time.Date(2026, 6, 1, 8, 0, 0, 0, time.UTC)

	run := &store.Run{ID: stepsRunID, WorkflowName: "agentic", Status: store.RunSucceeded, Trigger: cliTrigger, CreatedAt: created}
	if err := db.CreateRun(ctx, run); err != nil {
		t.Fatalf("seed run: %v", err)
	}

	for _, name := range []string{stepsAgentAction, stepsPlainAction} {
		result := &store.ActionResult{RunID: stepsRunID, ActionName: name, Status: store.ActionSucceeded}
		if err := db.UpsertActionResult(ctx, result); err != nil {
			t.Fatalf("seed action %s: %v", name, err)
		}
	}

	steps := []*store.AgentStep{
		{
			Step: 3, Kind: store.StepFinal, Output: "the answer is 42", CreatedAt: created.Add(3 * time.Second),
			Usage: runner.Usage{InputTokens: 30, OutputTokens: 5, CostUSD: 0.003, Latency: 900 * time.Millisecond},
		},
		{
			Step: 2, Kind: store.StepToolCall, Tool: stepsTool, CreatedAt: created.Add(2 * time.Second),
			Input:  map[string]any{"url": "https://example.test/q"},
			Output: map[string]any{"status_code": 200},
			Usage:  runner.Usage{Latency: 250 * time.Millisecond},
		},
		{
			Step: 1, Kind: store.StepDriverCall, Output: map[string]any{"tool": stepsTool}, CreatedAt: created.Add(time.Second),
			Usage: runner.Usage{InputTokens: 120, OutputTokens: 40, CachedTokens: 8, CostUSD: 0.0125, Latency: 1500 * time.Millisecond},
		},
	}

	for _, step := range steps {
		step.RunID, step.ActionName = stepsRunID, stepsAgentAction

		if err := db.AppendAgentStep(ctx, step); err != nil {
			t.Fatalf("seed step %d: %v", step.Step, err)
		}
	}
}

// TestRunsStepsPrintsAnAgentActionsStepsInOrder reads the seeded agent action
// back. Each step prints its number, kind, tool, time, input, output and usage,
// in step order. The printed view is the behavior under test, so the test reads
// its text.
func TestRunsStepsPrintsAnAgentActionsStepsInOrder(t *testing.T) {
	t.Parallel()

	dir := initDir(t)
	seedAgentSteps(t, dir)

	code, stdout, stderr := runCLI(t, "runs", stepsSubcommand, stepsRunID, stepsAgentAction, flagDirArg, dir)
	if code != cli.ExitOK {
		t.Fatalf("runs steps exited %d: %s", code, stderr)
	}

	want := strings.Join([]string{
		"Step:   1",
		"Kind:   driver_call",
		stepsNoTool,
		"Time:   2026-06-01 08:00:01",
		stepsNoInput,
		`Output: {"tool":"http"}`,
		"Usage:  120 in, 40 out, 8 cached tokens, $0.0125, 1.5s",
		"",
		"Step:   2",
		"Kind:   tool_call",
		"Tool:   http",
		"Time:   2026-06-01 08:00:02",
		`Input:  {"url":"https://example.test/q"}`,
		`Output: {"status_code":200}`,
		"Usage:  0 in, 0 out, 0 cached tokens, $0.0000, 250ms",
		"",
		"Step:   3",
		"Kind:   final",
		stepsNoTool,
		"Time:   2026-06-01 08:00:03",
		stepsNoInput,
		"Output: the answer is 42",
		"Usage:  30 in, 5 out, 0 cached tokens, $0.0030, 900ms",
	}, "\n") + "\n"

	if stdout != want {
		t.Fatalf("runs steps =\n%s\nwant\n%s", stdout, want)
	}
}

// TestRunsStepsAnswersARunOrActionWithoutSteps covers the cases with nothing to
// print. An unknown run or action fails and names what was missing, so a typo
// does not read as an empty transcript. An action with no steps succeeds and
// says so, and a missing action name is a usage error.
func TestRunsStepsAnswersARunOrActionWithoutSteps(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name     string
		wantOut  string
		wantErr  string
		args     []string
		wantCode int
	}{
		{
			name: "unknown run", args: []string{"no-such-run", stepsAgentAction},
			wantCode: cli.ExitFailure, wantErr: "runs steps: run not found: no-such-run",
		},
		{
			name: "unknown action", args: []string{stepsRunID, "no-such-action"},
			wantCode: cli.ExitFailure, wantErr: `runs steps: run steps-run has no action "no-such-action"`,
		},
		{
			name: "action with no steps", args: []string{stepsRunID, stepsPlainAction},
			wantCode: cli.ExitOK, wantOut: "no steps recorded for action fetch in run steps-run\n",
		},
		{
			name: "no action name", args: []string{stepsRunID},
			wantCode: cli.ExitUsage, wantErr: "usage: cairnos runs steps <run-id> <action-name>",
		},
	}

	for _, tt := range cases {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			dir := initDir(t)
			seedAgentSteps(t, dir)

			args := append([]string{"runs", stepsSubcommand}, tt.args...)

			code, stdout, stderr := runCLI(t, append(args, flagDirArg, dir)...)
			if code != tt.wantCode {
				t.Fatalf("runs steps exited %d, want %d: %s", code, tt.wantCode, stderr)
			}

			// The message is what tells the operator which part was missing, so
			// the test reads it.
			if stdout != tt.wantOut {
				t.Fatalf("stdout = %q, want %q", stdout, tt.wantOut)
			}

			if tt.wantErr == "" && stderr != "" {
				t.Fatalf("stderr = %q, want it empty", stderr)
			}

			if !strings.Contains(stderr, tt.wantErr) {
				t.Fatalf("stderr = %q, want it to contain %q", stderr, tt.wantErr)
			}
		})
	}
}
