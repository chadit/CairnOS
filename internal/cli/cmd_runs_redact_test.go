package cli_test

import (
	"encoding/json"
	"maps"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/chadit/CairnOS/internal/cairnerr"
	"github.com/chadit/CairnOS/internal/cli"
	"github.com/chadit/CairnOS/internal/engine"
	"github.com/chadit/CairnOS/internal/environ"
	"github.com/chadit/CairnOS/internal/redact"
	"github.com/chadit/CairnOS/internal/secrets"
	"github.com/chadit/CairnOS/internal/store"
)

// fakeSecretValue stands in for a resolved secret. It is not a credential and
// reaches the process only through the staged environment.
const fakeSecretValue = "fake-value-for-tests"

// redactedMark is what a stored row holds in place of a known value.
const redactedMark = redact.Placeholder

// The names the redaction cases seed under.
const (
	redactRunID    = "redact-run"
	redactAction   = "brain"
	redactSession  = "redact-session"
	leakAction     = "emit"
	runsSubcommand = "runs"
	showSubcommand = "show"
)

// secretEnv stages the fake value as secrets.api_token for one CLI run.
func secretEnv() map[string]string {
	return map[string]string{secrets.EnvPrefix + "API_TOKEN": fakeSecretValue}
}

// leakWorkflow interpolates the secret into an action's output.
const leakWorkflow = `
[workflow]
name = "leak"

[action.emit]
runner = "mock"
params = { output = "token=${{ secrets.api_token }}" }
`

// TestRunsShowRedactsASecretAnActionOutput runs a workflow whose output holds a
// resolved secret, then reads it back through runs show the way an operator
// would.
func TestRunsShowRedactsASecretAnActionOutput(t *testing.T) {
	t.Parallel()

	dir := initDir(t)
	path := writeWorkflow(t, dir, leakWorkflow)

	if code, _, stderr := runEnvCLI(t, secretEnv(), runCmd, path, flagDirArg, dir); code != cli.ExitOK {
		t.Fatalf("run exited %d: %s", code, stderr)
	}

	runs, err := openRunStore(t, dir).ListRuns(t.Context(), store.ListFilter{})
	if err != nil || len(runs) != 1 {
		t.Fatalf("list runs: %v (%d rows)", err, len(runs))
	}

	code, stdout, stderr := runCLI(t, runsSubcommand, showSubcommand, runs[0].ID, flagDirArg, dir)
	if code != cli.ExitOK {
		t.Fatalf("runs show exited %d: %s", code, stderr)
	}

	if strings.Contains(stdout, fakeSecretValue) || !strings.Contains(stdout, "token="+redactedMark) {
		t.Fatalf("runs show output = %q, want token=%s and no secret value", stdout, redactedMark)
	}
}

// serveRedactConfig turns webhook ingress on with auth off, so one POST starts
// a run inside serve.
const serveRedactConfig = `
[api]
grpc = "127.0.0.1:0"
http = "127.0.0.1:0"

[telemetry]
enabled = false

[webhook]
enabled = true
`

// TestServeStoresAWebhookRunsSecretRedacted proves serve wraps its run store:
// a webhook starts leakWorkflow inside a running serve, and the stored output
// holds the placeholder.
func TestServeStoresAWebhookRunsSecretRedacted(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, cli.ConfigFileName), []byte(serveRedactConfig), 0o600); err != nil {
		t.Fatalf("write config: %v", err)
	}

	prod, _ := addWebhook(t, dir, writeWorkflowFile(t, dir, "leak.toml", leakWorkflow))
	network, httpAddr, _ := bootServe(t, dir, secretEnv())

	statusCode, body := postWebhook(t, network.Client(), httpAddr, prod)
	if statusCode != http.StatusAccepted {
		t.Fatalf("webhook POST = %d, want 202\nbody: %s", statusCode, body)
	}

	var accepted struct {
		RunID string `json:"run_id"`
	}
	if err := json.Unmarshal(body, &accepted); err != nil || accepted.RunID == "" {
		t.Fatalf("decode 202 body %q: %v", body, err)
	}

	result := waitForActionResult(t, dir, accepted.RunID, leakAction)
	if result.Output != "token="+redactedMark {
		t.Fatalf("serve stored output %#v, want token=%s", result.Output, redactedMark)
	}
}

// waitForActionResult polls the run store until action has finished, since a
// webhook answers 202 before its run does. The ticker and the timeout bound the
// wait without a bare sleep.
func waitForActionResult(t *testing.T, dir, runID, action string) *store.ActionResult {
	t.Helper()

	db := openRunStore(t, dir)

	ticker := time.NewTicker(20 * time.Millisecond)
	defer ticker.Stop()

	timeout := time.After(10 * time.Second)

	for {
		results, err := db.ListActionResults(t.Context(), runID)
		if index := slices.IndexFunc(results, func(result *store.ActionResult) bool {
			return result.ActionName == action && result.Status == store.ActionSucceeded
		}); err == nil && index >= 0 {
			return results[index]
		}

		select {
		case <-ticker.C:
		case <-timeout:
			t.Fatalf("action %s of run %s never succeeded in the store: %v", action, runID, err)
		}
	}
}

// sameRunFlow hands the secret from one action to the next inside one run. The
// second action runs only when it sees something other than the placeholder.
const sameRunFlow = `
[workflow]
name = "same_run"

[action.emit]
runner = "mock"
params = { output = "${{ secrets.api_token }}" }

[action.saw_value]
runner     = "mock"
depends_on = ["emit"]
condition  = "${{ emit.output }} != '[redacted]'"
`

// TestDownstreamActionInTheSameRunSeesTheRealValue proves the redaction stays
// on the stored copy: the engine keeps the real output in memory, so a later
// action in the same run reads the value rather than the placeholder.
func TestDownstreamActionInTheSameRunSeesTheRealValue(t *testing.T) {
	t.Parallel()

	dir := initDir(t)
	path := writeWorkflow(t, dir, sameRunFlow)

	if code, _, stderr := runEnvCLI(t, secretEnv(), runCmd, path, flagDirArg, dir); code != cli.ExitOK {
		t.Fatalf("run exited %d: %s", code, stderr)
	}

	db := openRunStore(t, dir)

	runs, err := db.ListRuns(t.Context(), store.ListFilter{})
	if err != nil || len(runs) != 1 {
		t.Fatalf("list runs: %v (%d rows)", err, len(runs))
	}

	results, err := db.ListActionResults(t.Context(), runs[0].ID)
	if err != nil {
		t.Fatalf("list results: %v", err)
	}

	for _, result := range results {
		if result.ActionName == "saw_value" && result.Status == store.ActionSucceeded {
			return
		}
	}

	t.Fatalf("results = %v, want saw_value to run because the live output held the real value", results)
}

// The child resolves the secret into its output, and the parent's second
// action runs only when the call hands it the placeholder.
const (
	leakChildFlow = `
[workflow]
name = "leak_child"

[action.leak]
runner = "mock"
params = { output = "${{ secrets.api_token }}" }
`

	leakParentFlow = `
[workflow]
name = "leak_parent"

[action.call]
kind     = "workflow"
workflow = "leak_child"

[action.saw_placeholder]
runner     = "mock"
depends_on = ["call"]
condition  = "${{ call.output.outputs.leak }} == '[redacted]'"
`
)

// TestParentReadsTheRedactedPlaceholderFromAChildOutput pins the trade-off the
// write-time redaction makes: a parent reads its child's outputs from the
// store, so an output equal to a resolved secret reaches the parent as the
// placeholder, not the value.
func TestParentReadsTheRedactedPlaceholderFromAChildOutput(t *testing.T) {
	t.Parallel()

	dir := initDir(t)
	writeWorkflowFile(t, dir, "leak_child.toml", leakChildFlow)
	parent := writeWorkflowFile(t, dir, "leak_parent.toml", leakParentFlow)

	if code, _, stderr := runEnvCLI(t, secretEnv(), runCmd, parent, flagDirArg, dir); code != cli.ExitOK {
		t.Fatalf("run exited %d: %s", code, stderr)
	}

	db := openRunStore(t, dir)

	runs, err := db.ListRuns(t.Context(), store.ListFilter{})
	if err != nil {
		t.Fatalf("list runs: %v", err)
	}

	var parentID string

	for _, run := range runs {
		if run.WorkflowName == "leak_parent" {
			parentID = run.ID
		}
	}

	results, err := db.ListActionResults(t.Context(), parentID)
	if err != nil {
		t.Fatalf("list parent results: %v", err)
	}

	for _, result := range results {
		if result.ActionName == "saw_placeholder" && result.Status == store.ActionSucceeded {
			return
		}
	}

	t.Fatalf("parent results = %v, want saw_placeholder to run because the call output read %s", results, redactedMark)
}

// The parent resolves the secret into an output and passes that output to the
// child as an input, which is how a stored input comes to hold the placeholder.
// failingChildFlow fails so it can be replayed; heldChildFlow parks on an
// approval so it can be approved.
const (
	handoffParentFlow = `
[workflow]
name = "handoff_parent"

[action.leak]
runner = "mock"
params = { output = "${{ secrets.api_token }}" }

[action.call]
kind       = "workflow"
workflow   = "handoff_child"
depends_on = ["leak"]

[action.call.inputs]
token = "${{ leak.output }}"
`

	failingChildFlow = `
[workflow]
name = "handoff_child"

[workflow.inputs.token]
type     = "string"
required = true

[action.use]
runner = "mock"
params = { output = "${{ inputs.token }}", fail_class = "permanent" }
`

	heldChildFlow = `
[workflow]
name = "handoff_child"

[workflow.inputs.token]
type     = "string"
required = true

[action.gate]
kind    = "approval"
message = "send it?"

[action.use]
runner     = "mock"
depends_on = ["gate"]
params     = { output = "${{ inputs.token }}" }
`
)

// handoffChild runs the parent with the secret staged and returns the child run
// the call created, whose stored token input the writer redacted.
func handoffChild(t *testing.T, childFlow string) (string, *store.Run) {
	t.Helper()

	dir := initDir(t)
	writeWorkflowFile(t, dir, "handoff_child.toml", childFlow)
	parent := writeWorkflowFile(t, dir, "handoff_parent.toml", handoffParentFlow)

	// The parent fails or holds with its child, so only the child is checked.
	runEnvCLI(t, secretEnv(), runCmd, parent, flagDirArg, dir)

	runs, err := openRunStore(t, dir).ListRuns(t.Context(), store.ListFilter{})
	if err != nil {
		t.Fatalf("list runs: %v", err)
	}

	for _, run := range runs {
		if run.WorkflowName == "handoff_child" && run.Inputs[tokenInput] == redactedMark && run.InputsRedacted {
			return dir, run
		}
	}

	t.Fatalf("runs = %s, want a handoff_child run whose token input was redacted to %s", describeRuns(runs), redactedMark)

	return "", nil
}

// TestRunsReplayRefusesARunWithARedactedInput proves a replay will not run an
// action with the placeholder as its token: it is refused before any run is
// created, and the message names the input and the fix.
func TestRunsReplayRefusesARunWithARedactedInput(t *testing.T) {
	t.Parallel()

	dir, child := handoffChild(t, failingChildFlow)
	db := openRunStore(t, dir)

	before, err := db.ListRuns(t.Context(), store.ListFilter{})
	if err != nil {
		t.Fatalf("list runs: %v", err)
	}

	code, _, stderr := runEnvCLI(t, secretEnv(), runsSubcommand, "replay", child.ID, flagDirArg, dir)
	if code != cli.ExitFailure {
		t.Fatalf("replay exited %d, want %d (stderr: %s)", code, cli.ExitFailure, stderr)
	}

	if !strings.Contains(stderr, redactedRefusal) || !strings.Contains(stderr, "${{ secrets.NAME }}") {
		t.Fatalf("replay refusal = %q, want it to say a secret in the inputs was replaced and give the fix", stderr)
	}

	after, err := db.ListRuns(t.Context(), store.ListFilter{})
	if err != nil || len(after) != len(before) {
		t.Fatalf("runs after the refused replay = %d (%v), want %d: nothing may run", len(after), err, len(before))
	}
}

// TestRunsApproveRefusesARunWithARedactedInput proves approving a held run whose
// stored input holds the placeholder is refused before the decision is written,
// so the gate stays pending and the downstream action never runs.
func TestRunsApproveRefusesARunWithARedactedInput(t *testing.T) {
	t.Parallel()

	dir, child := handoffChild(t, heldChildFlow)
	if child.Status != store.RunHeld {
		t.Fatalf("child run is %s, want held on its approval", child.Status)
	}

	db := openRunStore(t, dir)
	before := actionStatuses(t, db, child.ID)

	code, _, stderr := runEnvCLI(t, secretEnv(), runsSubcommand, "approve", child.ID, flagDirArg, dir)
	if code != cli.ExitFailure {
		t.Fatalf("approve exited %d, want %d (stderr: %s)", code, cli.ExitFailure, stderr)
	}

	if !strings.Contains(stderr, redactedRefusal) || !strings.Contains(stderr, "${{ secrets.NAME }}") {
		t.Fatalf("approve refusal = %q, want it to say a secret in the inputs was replaced and give the fix", stderr)
	}

	approval, err := db.GetApproval(t.Context(), child.ID, "gate")
	if err != nil || approval.Status != store.ApprovalPending {
		t.Fatalf("gate after the refused approve = %+v (%v), want still pending", approval, err)
	}

	if after := actionStatuses(t, db, child.ID); !maps.Equal(after, before) {
		t.Fatalf("action statuses after the refused approve = %v, want unchanged %v", after, before)
	}
}

// The approval heldChildFlow parks on and the action after it.
const (
	heldChildGate = "gate"
	heldChildUse  = "use"
)

// tokenInput is the input handoff_child declares.
const tokenInput = "token"

// TestRunsApproveDenySettlesARunWithARedactedInput proves a deny still closes a
// held run whose stored input holds the placeholder: the gate is decided, the
// run fails under the denial as any denied run does, and use, which would read
// the token, never executes.
func TestRunsApproveDenySettlesARunWithARedactedInput(t *testing.T) {
	t.Parallel()

	dir, child := handoffChild(t, heldChildFlow)
	if child.Status != store.RunHeld {
		t.Fatalf("child run is %s, want held on its approval", child.Status)
	}

	code, stdout, stderr := runEnvCLI(t, secretEnv(), runsSubcommand, "approve", child.ID, "--deny", flagDirArg, dir)
	if code != cli.ExitFailure || !strings.Contains(stdout, "denied gate") {
		t.Fatalf("deny exited %d with %q, want the decision and failure for the denied run (stderr: %s)", code, stdout, stderr)
	}

	db := openRunStore(t, dir)

	run, err := db.GetRun(t.Context(), child.ID)
	if err != nil || run.Status != store.RunFailed || run.Error == nil || run.Error.Code != engine.CodeApprovalDenied {
		t.Fatalf("denied run = %+v (%v), want failed with %s", run, err, engine.CodeApprovalDenied)
	}

	approval, err := db.GetApproval(t.Context(), child.ID, heldChildGate)
	if err != nil || approval.Status != store.ApprovalDenied {
		t.Fatalf("gate after the deny = %+v (%v), want denied", approval, err)
	}

	want := map[string]store.ActionStatus{heldChildGate: store.ActionFailed, heldChildUse: store.ActionSkipped}
	if got := actionStatuses(t, db, child.ID); !maps.Equal(got, want) {
		t.Fatalf("action statuses after the deny = %v, want %v", got, want)
	}
}

// redactedRefusal is the part of the refusal message the redacted-input cases
// check for: it says why the run is refused.
const redactedRefusal = "a secret in its inputs replaced"

// typedPlaceholderInput passes the placeholder text as the token, the way a
// person typing it would, with no secret behind it.
const typedPlaceholderInput = tokenInput + "=" + redactedMark

// typedPlaceholderRun runs childFlow directly with typedPlaceholderInput and
// returns the directory and the stored run, whose inputs nothing redacted.
func typedPlaceholderRun(t *testing.T, childFlow string) (string, *store.Run) {
	t.Helper()

	dir := initDir(t)
	path := writeWorkflowFile(t, dir, "handoff_child.toml", childFlow)

	runEnvCLI(t, secretEnv(), runCmd, path, flagInputArg, typedPlaceholderInput, flagDirArg, dir)

	runs, err := openRunStore(t, dir).ListRuns(t.Context(), store.ListFilter{})
	if err != nil || len(runs) != 1 {
		t.Fatalf("runs = %d (%v), want the one typed-text run", len(runs), err)
	}

	if run := runs[0]; run.Inputs[tokenInput] != redactedMark || run.InputsRedacted {
		t.Fatalf("typed run inputs = %v redacted = %v, want the typed text and no redaction", run.Inputs, run.InputsRedacted)
	}

	return dir, runs[0]
}

// TestRunsReplayReplaysATypedPlaceholderInput proves a run whose token is the
// placeholder text a person typed replays: nothing was redacted, so the text is
// what the run ran with.
func TestRunsReplayReplaysATypedPlaceholderInput(t *testing.T) {
	t.Parallel()

	dir, prior := typedPlaceholderRun(t, failingChildFlow)

	_, _, stderr := runEnvCLI(t, secretEnv(), runsSubcommand, "replay", prior.ID, flagDirArg, dir)
	if strings.Contains(stderr, redactedRefusal) {
		t.Fatalf("replay of typed placeholder text was refused: %s", stderr)
	}

	runs, err := openRunStore(t, dir).ListRuns(t.Context(), store.ListFilter{})
	if err != nil {
		t.Fatalf("list runs: %v", err)
	}

	if !slices.ContainsFunc(runs, func(run *store.Run) bool { return run.ParentRunID == prior.ID && run.Trigger == "replay" }) {
		t.Fatalf("runs = %s, want a replay of %s", describeRuns(runs), prior.ID)
	}
}

// TestRunsApproveApprovesATypedPlaceholderInput proves a held run whose token
// is the placeholder text a person typed approves and runs use with that text.
func TestRunsApproveApprovesATypedPlaceholderInput(t *testing.T) {
	t.Parallel()

	dir, held := typedPlaceholderRun(t, heldChildFlow)
	if held.Status != store.RunHeld {
		t.Fatalf("typed run is %s, want held on its approval", held.Status)
	}

	code, _, stderr := runEnvCLI(t, secretEnv(), runsSubcommand, "approve", held.ID, flagDirArg, dir)
	if code != cli.ExitOK {
		t.Fatalf("approve of typed placeholder text exited %d, want %d (stderr: %s)", code, cli.ExitOK, stderr)
	}

	want := map[string]store.ActionStatus{heldChildGate: store.ActionSucceeded, heldChildUse: store.ActionSucceeded}
	if got := actionStatuses(t, openRunStore(t, dir), held.ID); !maps.Equal(got, want) {
		t.Fatalf("action statuses after the approve = %v, want %v", got, want)
	}
}

// actionStatuses maps each stored action of a run to its status, so a case can
// show nothing ran between two reads.
func actionStatuses(t *testing.T, db store.RunReader, runID string) map[string]store.ActionStatus {
	t.Helper()

	results, err := db.ListActionResults(t.Context(), runID)
	if err != nil {
		t.Fatalf("list results: %v", err)
	}

	statuses := make(map[string]store.ActionStatus, len(results))
	for _, result := range results {
		statuses[result.ActionName] = result.Status
	}

	return statuses
}

// seedWarnFlow seeds fetch from the prior run and re-executes use, which reads
// it, so a replay has to hand fetch's stored output to use.
const seedWarnFlow = `
[workflow]
name = "seed_warn"

[action.fetch]
runner = "mock"
params = { output = "token=${{ secrets.api_token }}" }

[action.use]
runner     = "mock"
depends_on = ["fetch"]
params     = { output = "${{ fetch.output }}", fail_class = "permanent" }
`

// TestRunsReplayWarnsAboutARedactedSeed proves a replay names each seed that
// holds the placeholder and that a re-executed action reads.
func TestRunsReplayWarnsAboutARedactedSeed(t *testing.T) {
	t.Parallel()

	dir := initDir(t)
	path := writeWorkflow(t, dir, seedWarnFlow)
	runEnvCLI(t, secretEnv(), runCmd, path, flagDirArg, dir)

	runs, err := openRunStore(t, dir).ListRuns(t.Context(), store.ListFilter{})
	if err != nil || len(runs) != 1 {
		t.Fatalf("list runs: %v (%d rows)", err, len(runs))
	}

	_, _, stderr := runEnvCLI(t, secretEnv(), runsSubcommand, "replay", runs[0].ID, flagDirArg, dir)

	if !strings.Contains(stderr, `upstream output for "fetch" holds `+redactedMark) {
		t.Fatalf("replay stderr = %q, want a warning that fetch's seed holds %s", stderr, redactedMark)
	}
}

// knownSecret resolves the fake value through a chain the way a run does, and
// returns the set that resolution filled.
func knownSecret(t *testing.T) *redact.Known {
	t.Helper()

	chain := secrets.Chain(secrets.NewEnvWith(environ.Map(secretEnv())))
	if _, err := chain.Get(t.Context(), "api_token"); err != nil {
		t.Fatalf("resolve the fake secret: %v", err)
	}

	return chain.Known()
}

// TestRedactingRunWriterRecordsWhetherItReplacedAnInput proves the wrapped run
// writer sets InputsRedacted when redacting the inputs changed a value, and
// keeps a flag the caller already set. A number that merely contains a known
// value's digits comes back from the redaction as a decoded copy, and that
// alone must not count as a replacement.
func TestRedactingRunWriterRecordsWhetherItReplacedAnInput(t *testing.T) {
	t.Parallel()

	var digits redact.Known
	digits.Add("12345678")

	cases := []struct {
		known   *redact.Known
		inputs  map[string]any
		name    string
		flagged bool
		want    bool
	}{
		{name: "resolved secret in an input", known: knownSecret(t), inputs: map[string]any{tokenInput: "Bearer " + fakeSecretValue}, want: true},
		{name: "typed placeholder text", known: knownSecret(t), inputs: map[string]any{"note": "logs below, token " + redactedMark}},
		{name: "no inputs", known: knownSecret(t)},
		{name: "number holding a known value's digits", known: &digits, inputs: map[string]any{"id": int64(991234567800)}},
		{name: "flag an outer wrapper already set", known: knownSecret(t), inputs: map[string]any{tokenInput: redactedMark}, flagged: true, want: true},
	}

	for _, row := range cases {
		t.Run(row.name, func(t *testing.T) {
			t.Parallel()

			db := openRunStore(t, initDir(t))
			stores := cli.RedactStores(db, row.known)

			if err := stores.Writer.CreateRun(t.Context(), &store.Run{ID: redactRunID, WorkflowName: "redact_inputs", Status: store.RunRunning, Trigger: cliTrigger, Inputs: row.inputs, InputsRedacted: row.flagged}); err != nil {
				t.Fatalf("create run: %v", err)
			}

			got, err := db.GetRun(t.Context(), redactRunID)
			if err != nil || got.InputsRedacted != row.want {
				t.Fatalf("stored run = %+v (%v), want inputs_redacted %v", got, err, row.want)
			}
		})
	}
}

// TestRunsStepsRedactsASecretInAnAgentStepInput writes a tool call whose
// arguments carry a resolved secret through the wrapped step store, then reads
// it back through runs steps. The caller's step keeps the real value, because
// a live agent loop still needs it.
func TestRunsStepsRedactsASecretInAnAgentStepInput(t *testing.T) {
	t.Parallel()

	dir := initDir(t)
	stores := cli.RedactStores(openRunStore(t, dir), knownSecret(t))
	ctx := t.Context()

	if err := stores.Writer.CreateRun(ctx, &store.Run{ID: redactRunID, WorkflowName: "redact_agent", Status: store.RunRunning, Trigger: cliTrigger}); err != nil {
		t.Fatalf("seed run: %v", err)
	}

	if err := stores.Writer.UpsertActionResult(ctx, &store.ActionResult{RunID: redactRunID, ActionName: redactAction, Status: store.ActionRunning}); err != nil {
		t.Fatalf("seed action: %v", err)
	}

	step := &store.AgentStep{
		RunID: redactRunID, ActionName: redactAction, Step: 1, Kind: store.StepToolCall, Tool: stepsTool,
		CreatedAt: time.Date(2026, 6, 1, 8, 0, 0, 0, time.UTC),
		Input:     map[string]any{"headers": map[string]any{"Authorization": "Bearer " + fakeSecretValue}},
	}
	if err := stores.Steps.AppendAgentStep(ctx, step); err != nil {
		t.Fatalf("append step: %v", err)
	}

	code, stdout, stderr := runCLI(t, runsSubcommand, stepsSubcommand, redactRunID, redactAction, flagDirArg, dir)
	if code != cli.ExitOK {
		t.Fatalf("runs steps exited %d: %s", code, stderr)
	}

	if strings.Contains(stdout, fakeSecretValue) || !strings.Contains(stdout, "Bearer "+redactedMark) {
		t.Fatalf("runs steps output = %q, want Bearer %s and no secret value", stdout, redactedMark)
	}

	headers, isMap := step.Input.(map[string]any)["headers"].(map[string]any)
	if !isMap || headers["Authorization"] != "Bearer "+fakeSecretValue {
		t.Fatalf("caller's step input = %v after the write, want the real value kept", step.Input)
	}
}

// TestChatListMessagesRedactsASecretInAStoredMessage appends a tool row that
// quotes a resolved secret through the wrapped chat store, then lists the
// session back.
func TestChatListMessagesRedactsASecretInAStoredMessage(t *testing.T) {
	t.Parallel()

	db := openRunStore(t, initDir(t))
	stores := cli.RedactStores(db, knownSecret(t))
	ctx := t.Context()

	if err := db.CreateSession(ctx, &store.ChatSession{ID: redactSession, Personality: "default"}); err != nil {
		t.Fatalf("create session: %v", err)
	}

	message := &store.ChatMessage{SessionID: redactSession, Role: store.ChatRoleTool, Content: "lookup returned " + fakeSecretValue}
	if err := stores.Chat.AppendMessage(ctx, message); err != nil {
		t.Fatalf("append message: %v", err)
	}

	messages, err := db.ListMessages(ctx, redactSession)
	if err != nil || len(messages) != 1 {
		t.Fatalf("list messages: %v (%d rows)", err, len(messages))
	}

	if got, want := messages[0].Content, "lookup returned "+redactedMark; got != want {
		t.Fatalf("stored content = %q, want %q", got, want)
	}

	if message.Content != "lookup returned "+fakeSecretValue {
		t.Fatalf("caller's message content = %q after the write, want the real value kept", message.Content)
	}
}

// TestRunHistoryWritesRedactASecretInInputsErrorsAndApprovals covers the rest
// of the wrapped writes: run inputs, a run error, an action error and its
// details, action meta, and an approval message.
func TestRunHistoryWritesRedactASecretInInputsErrorsAndApprovals(t *testing.T) {
	t.Parallel()

	db := openRunStore(t, initDir(t))
	stores := cli.RedactStores(db, knownSecret(t))
	ctx := t.Context()
	leaked := "denied for " + fakeSecretValue

	run := &store.Run{ID: redactRunID, WorkflowName: "leaky", Status: store.RunRunning, Trigger: cliTrigger, Inputs: map[string]any{"token": fakeSecretValue}}
	if err := stores.Writer.CreateRun(ctx, run); err != nil {
		t.Fatalf("create run: %v", err)
	}

	actionErr := &cairnerr.Error{Code: "http.denied", Message: leaked, Details: map[string]any{"quoted": fakeSecretValue}}
	result := &store.ActionResult{
		RunID: redactRunID, ActionName: redactAction, Status: store.ActionFailed,
		Meta: map[string]string{"request": leaked}, Error: actionErr,
	}

	if err := stores.Writer.UpsertActionResult(ctx, result); err != nil {
		t.Fatalf("upsert action: %v", err)
	}

	if err := stores.Writer.UpdateRunStatus(ctx, redactRunID, store.RunFailed, &cairnerr.Error{Code: "run.failed", Message: leaked}); err != nil {
		t.Fatalf("update run status: %v", err)
	}

	if err := stores.Approvals.CreateApproval(ctx, &store.Approval{RunID: redactRunID, ActionName: "gate", Status: store.ApprovalPending, Message: leaked}); err != nil {
		t.Fatalf("create approval: %v", err)
	}

	assertNoSecretStored(t, db)

	if run.Inputs["token"] != fakeSecretValue || actionErr.Message != leaked {
		t.Fatalf("caller's run inputs %v and error %q changed after the write, want the real values kept", run.Inputs, actionErr.Message)
	}
}

// assertNoSecretStored reads every row the history case wrote and fails on any
// that still holds the fake value.
func assertNoSecretStored(t *testing.T, db interface {
	store.RunReader
	store.ApprovalStore
},
) {
	t.Helper()

	ctx := t.Context()

	stored, err := db.GetRun(ctx, redactRunID)
	if err != nil {
		t.Fatalf("get run: %v", err)
	}

	results, err := db.ListActionResults(ctx, redactRunID)
	if err != nil || len(results) != 1 {
		t.Fatalf("list results: %v (%d rows)", err, len(results))
	}

	approval, err := db.GetApproval(ctx, redactRunID, "gate")
	if err != nil {
		t.Fatalf("get approval: %v", err)
	}

	fields := map[string]any{
		"run inputs":     stored.Inputs["token"],
		"run error":      stored.Error.Message,
		"action error":   results[0].Error.Message,
		"action details": results[0].Error.Details["quoted"],
		"action meta":    results[0].Meta["request"],
		"approval":       approval.Message,
	}

	for field, value := range fields {
		text, isText := value.(string)
		if !isText || strings.Contains(text, fakeSecretValue) || !strings.Contains(text, redactedMark) {
			t.Errorf("stored %s = %#v, want %s and no secret value", field, value, redactedMark)
		}
	}
}
