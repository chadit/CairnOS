//go:build !windows

package cli_test

import (
	"os/exec"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/chadit/CairnOS/internal/cli"
	"github.com/chadit/CairnOS/internal/outputtest"
	"github.com/chadit/CairnOS/internal/secrets"
)

// TestMCPServeStoresARunsSecretRedacted proves the stdio MCP server wraps its
// run store: a client runs leakWorkflow, and the stored output holds the
// placeholder. The server runs as a child process because it serves on its own
// stdin and stdout, so the fake secret reaches it through the child's
// environment.
func TestMCPServeStoresARunsSecretRedacted(t *testing.T) {
	t.Parallel()

	dir := initDir(t)
	writeWorkflowFile(t, dir, "leak.toml", leakWorkflow)

	serverLog := &outputtest.SyncBuffer{}
	command := exec.CommandContext(t.Context(), linkedCairnos(t), "mcp", "serve", flagDirArg, dir)
	command.Env = []string{
		cli.HomeEnvName() + "=" + t.TempDir(),
		bwAppDataKey + "=" + t.TempDir(),
		secrets.EnvPrefix + "API_TOKEN=" + fakeSecretValue,
	}
	command.Stderr = serverLog

	session, err := mcp.NewClient(mcpTestPeer(), nil).Connect(t.Context(), &mcp.CommandTransport{Command: command}, nil)
	if err != nil {
		t.Fatalf("connect to mcp serve: %v\nserver log: %s", err, serverLog.String())
	}

	result, err := session.CallTool(t.Context(), &mcp.CallToolParams{
		Name:      mcpRunWorkflowTool,
		Arguments: map[string]any{"workflow": "leak"},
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

	stored, err := openRunStore(t, dir).ListActionResults(t.Context(), decodeRunAnswer(t, result.StructuredContent).RunID)
	if err != nil || len(stored) != 1 {
		t.Fatalf("list results: %v (%d rows)", err, len(stored))
	}

	if stored[0].Output != "token="+redactedMark {
		t.Fatalf("mcp serve stored output %#v, want token=%s", stored[0].Output, redactedMark)
	}
}
