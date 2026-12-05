//go:build !windows

package cli_test

import (
	"encoding/json"
	"os/exec"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/chadit/CairnOS/internal/cli"
	"github.com/chadit/CairnOS/internal/outputtest"
	"github.com/chadit/CairnOS/internal/store"
)

// The workflow a client runs over MCP and the child it calls by name from the
// home's workflows directory.
const (
	mcpParentName = "mcp_parent"
	mcpChildName  = "mcp_child"
)

// mcpWorkflowArg is the run_workflow argument that names the workflow to run.
const mcpWorkflowArg = "workflow"

const mcpParentFlow = `
[workflow]
name = "mcp_parent"

[action.call]
kind     = "workflow"
workflow = "mcp_child"
`

const mcpChildFlow = `
[workflow]
name = "mcp_child"

[action.work]
runner = "mock"
`

// TestMCPServeRunsTheSubWorkflowAWorkflowCalls proves a run a client starts
// over the stdio MCP server resolves a workflow call the way run does: the
// parent succeeds and its child is stored as the parent's own child run. The
// server runs as a real child process, because it serves on the process's own
// stdin and stdout.
func TestMCPServeRunsTheSubWorkflowAWorkflowCalls(t *testing.T) {
	t.Parallel()

	dir := initDir(t)
	writeWorkflowFile(t, dir, mcpChildName+".toml", mcpChildFlow)
	writeWorkflowFile(t, dir, mcpParentName+".toml", mcpParentFlow)

	serverLog := &outputtest.SyncBuffer{}
	command := exec.CommandContext(t.Context(), linkedCairnos(t), "mcp", "serve", flagDirArg, dir)
	command.Env = []string{cli.HomeEnvName() + "=" + t.TempDir(), bwAppDataKey + "=" + t.TempDir()}
	command.Stderr = serverLog

	client := mcp.NewClient(mcpTestPeer(), nil)

	session, err := client.Connect(t.Context(), &mcp.CommandTransport{Command: command}, nil)
	if err != nil {
		t.Fatalf("connect to mcp serve: %v\nserver log: %s", err, serverLog.String())
	}

	result, err := session.CallTool(t.Context(), &mcp.CallToolParams{
		Name:      mcpRunWorkflowTool,
		Arguments: map[string]any{mcpWorkflowArg: mcpParentName},
	})
	if err != nil {
		t.Fatalf("call run_workflow: %v\nserver log: %s", err, serverLog.String())
	}

	// Closing ends the server, so the store is read after it lets go.
	if closeErr := session.Close(); closeErr != nil {
		t.Errorf("close the mcp session: %v", closeErr)
	}

	if result.IsError {
		t.Fatalf("run_workflow answered a tool error: %+v\nserver log: %s", result.Content, serverLog.String())
	}

	parent := decodeRunAnswer(t, result.StructuredContent)
	if parent.Status != string(store.RunSucceeded) {
		t.Fatalf("parent run %s finished %q, want %q", parent.RunID, parent.Status, store.RunSucceeded)
	}

	runs, err := openRunStore(t, dir).ListRuns(t.Context(), store.ListFilter{})
	if err != nil {
		t.Fatalf("list runs: %v", err)
	}

	for _, run := range runs {
		if run.WorkflowName == mcpChildName && run.Status == store.RunSucceeded && run.ParentRunID == parent.RunID {
			return
		}
	}

	t.Fatalf("runs after the mcp run = %s, want a succeeded %s run whose parent is %s",
		describeRuns(runs), mcpChildName, parent.RunID)
}

// runAnswer is the run_workflow result: the run's id and its terminal status.
type runAnswer struct {
	RunID  string `json:"run_id"`
	Status string `json:"status"`
}

// decodeRunAnswer reads run_workflow's structured result, which the client
// hands over as decoded JSON of no fixed Go type.
func decodeRunAnswer(t *testing.T, structured any) runAnswer {
	t.Helper()

	encoded, err := json.Marshal(structured)
	if err != nil {
		t.Fatalf("encode the run_workflow result: %v", err)
	}

	var answer runAnswer
	if err := json.Unmarshal(encoded, &answer); err != nil {
		t.Fatalf("decode the run_workflow result %s: %v", encoded, err)
	}

	return answer
}
