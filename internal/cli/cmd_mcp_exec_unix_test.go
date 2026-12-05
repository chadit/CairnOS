//go:build !windows

package cli_test

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/chadit/CairnOS/internal/cli"
	"github.com/chadit/CairnOS/internal/outputtest"
)

// mcpExecName names the workflow kept in the MCP workflows directory.
const mcpExecName = "mcp_exec"

// mcpExecFlow runs the listed reconcile action, which touches the marker path
// in the %s slot if the gate lets it run.
const mcpExecFlow = `
[workflow]
name = "mcp_exec"

[action.reconcile]
runner = "exec"
params = { command = "/bin/sh", args = ["-c", 'touch "$1"', "sh", '%s'] }
`

// TestMCPServeProtectsItsOwnWorkflowsDir covers `cairnos mcp serve` with
// [mcp].workflows_dir pointing somewhere other than the home's workflows
// directory. MCP resolves names there, so the exec gate must protect it too: a
// listed action from a file in it is refused and its command never runs.
func TestMCPServeProtectsItsOwnWorkflowsDir(t *testing.T) {
	t.Parallel()

	dir := initDir(t)
	appendExecBlock(t, dir)

	mcpDir := t.TempDir()
	appendConfig(t, dir, fmt.Sprintf("\n[mcp]\nworkflows_dir = %q\n", mcpDir))

	marker := filepath.Join(t.TempDir(), "ran")
	if err := os.WriteFile(filepath.Join(mcpDir, mcpExecName+".toml"), fmt.Appendf(nil, mcpExecFlow, marker), 0o600); err != nil {
		t.Fatalf("write the MCP workflow: %v", err)
	}

	serverLog := &outputtest.SyncBuffer{}
	command := exec.CommandContext(t.Context(), linkedCairnos(t), "mcp", "serve", flagDirArg, dir)
	command.Env = []string{cli.HomeEnvName() + "=" + t.TempDir(), bwAppDataKey + "=" + t.TempDir()}
	command.Stderr = serverLog

	session, err := mcp.NewClient(mcpTestPeer(), nil).Connect(t.Context(), &mcp.CommandTransport{Command: command}, nil)
	if err != nil {
		t.Fatalf("connect to mcp serve: %v\nserver log: %s", err, serverLog.String())
	}

	result, callErr := session.CallTool(t.Context(), &mcp.CallToolParams{
		Name:      mcpRunWorkflowTool,
		Arguments: map[string]any{mcpWorkflowArg: mcpExecName},
	})

	if closeErr := session.Close(); closeErr != nil {
		t.Errorf("close the mcp session: %v", closeErr)
	}

	if callErr == nil && !result.IsError {
		t.Fatalf("run_workflow answered %+v, want a refusal\nserver log: %s", result.StructuredContent, serverLog.String())
	}

	if _, statErr := os.Stat(marker); !errors.Is(statErr, fs.ErrNotExist) {
		t.Fatalf("stat marker = %v, want it absent because the command never ran", statErr)
	}
}
