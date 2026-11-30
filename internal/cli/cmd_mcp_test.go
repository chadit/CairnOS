package cli_test

import (
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/chadit/CairnOS/internal/cli"
)

// mcpRunWorkflowTool is the tool the MCP server starts a run through, and one
// the published record must list.
const mcpRunWorkflowTool = "run_workflow"

// writeMCPConfig drops a config.toml carrying an [mcp] block into a fresh temp
// home and returns the directory, so the registry commands have settings to read
// without scaffolding a whole node.
func writeMCPConfig(t *testing.T, body string) string {
	t.Helper()

	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "config.toml"), []byte(body), 0o600); err != nil {
		t.Fatalf("write config: %v", err)
	}

	return dir
}

func TestMCPNoSubcommandIsUsageError(t *testing.T) {
	t.Parallel()

	code, _, stderr := runCLI(t, "mcp")
	if code != cli.ExitUsage {
		t.Fatalf("mcp with no subcommand exited %d, want %d", code, cli.ExitUsage)
	}

	if !strings.Contains(stderr, "serve") {
		t.Errorf("usage text should mention the serve subcommand; got %q", stderr)
	}
}

func TestMCPUnknownSubcommandIsUsageError(t *testing.T) {
	t.Parallel()

	code, _, stderr := runCLI(t, "mcp", "wat")
	if code != cli.ExitUsage {
		t.Fatalf("mcp wat exited %d, want %d", code, cli.ExitUsage)
	}

	if !strings.Contains(stderr, "wat") {
		t.Errorf("error should name the unknown subcommand; got %q", stderr)
	}
}

func TestMCPServeHelpExitsClean(t *testing.T) {
	t.Parallel()

	code, _, _ := runCLI(t, "mcp", "serve", "-h")
	if code != cli.ExitOK {
		t.Fatalf("mcp serve -h exited %d, want %d", code, cli.ExitOK)
	}
}

func TestMCPPublishWithoutAdvertiseURLIsUsageError(t *testing.T) {
	t.Parallel()

	dir := writeMCPConfig(t, "[mcp]\nregistry_url = \"https://registry.example/v0\"\n")

	code, _, stderr := runCLI(t, "mcp", "publish", "--dir", dir)
	if code != cli.ExitUsage {
		t.Fatalf("publish without advertise_url exited %d, want %d", code, cli.ExitUsage)
	}

	if !strings.Contains(stderr, "advertise_url") {
		t.Errorf("error should name the missing advertise_url; got %q", stderr)
	}
}

func TestMCPPublishDryRunPrintsRecord(t *testing.T) {
	t.Parallel()

	dir := writeMCPConfig(t, "[mcp]\nadvertise_url = \"https://node.example/mcp\"\n")

	code, stdout, stderr := runCLI(t, "mcp", "publish", "--dir", dir, "--dry-run")
	if code != cli.ExitOK {
		t.Fatalf("publish --dry-run exited %d: %s", code, stderr)
	}

	for _, want := range []string{mcpRunWorkflowTool, "get_language_rules", "https://node.example/mcp"} {
		if !strings.Contains(stdout, want) {
			t.Errorf("dry-run record missing %q\n%s", want, stdout)
		}
	}
}

func TestMCPImportWithoutRegistryURLIsUsageError(t *testing.T) {
	t.Parallel()

	dir := writeMCPConfig(t, "[mcp]\nenabled = true\n")

	code, _, stderr := runCLI(t, "mcp", "import", "--dir", dir)
	if code != cli.ExitUsage {
		t.Fatalf("import without registry_url exited %d, want %d", code, cli.ExitUsage)
	}

	if !strings.Contains(stderr, "registry_url") {
		t.Errorf("error should name the missing registry_url; got %q", stderr)
	}
}

// TestMCPPublishPrintsTheRegistryRefusal proves an operator sees why a publish
// failed: the status the registry answered and its own message on one line,
// with the failure exit code.
func TestMCPPublishPrintsTheRegistryRefusal(t *testing.T) {
	t.Parallel()

	registry := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusForbidden)

		if _, err := io.WriteString(w, "token rejected"); err != nil {
			t.Errorf("write registry body: %v", err)
		}
	}))
	t.Cleanup(registry.Close)

	dir := writeMCPConfig(t, "[mcp]\nadvertise_url = \"https://node.example/mcp\"\nregistry_url = \""+registry.URL+"\"\n")

	code, _, stderr := runEnvCLI(t, nil, "mcp", "publish", flagDirArg, dir)
	if code != cli.ExitFailure {
		t.Fatalf("publish to a refusing registry exited %d, want %d\nstderr: %s", code, cli.ExitFailure, stderr)
	}

	const want = "mcp publish: registry publish: 403 Forbidden: token rejected"
	if !slices.Contains(strings.Split(stderr, "\n"), want) {
		t.Fatalf("stderr has no line %q:\n%s", want, stderr)
	}
}

// TestMCPImportPrintsAPartialRegistryAnswer proves a registry that fails and
// then drops the connection mid-body still tells the operator its status, the
// part of its message that arrived, and that the rest was lost.
func TestMCPImportPrintsAPartialRegistryAnswer(t *testing.T) {
	t.Parallel()

	registry := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		// A declared length longer than what is written makes the server cut
		// the connection, so the client's body read ends in an unexpected EOF.
		w.Header().Set("Content-Length", "1024")
		w.WriteHeader(http.StatusServiceUnavailable)

		if _, err := io.WriteString(w, "registry overloaded"); err != nil {
			t.Errorf("write partial registry body: %v", err)
		}
	}))
	t.Cleanup(registry.Close)

	dir := writeMCPConfig(t, "[mcp]\nregistry_url = \""+registry.URL+"\"\n")

	code, stdout, stderr := runEnvCLI(t, nil, "mcp", "import", flagDirArg, dir)
	if code != cli.ExitFailure {
		t.Fatalf("import from a failing registry exited %d, want %d\nstderr: %s", code, cli.ExitFailure, stderr)
	}

	const want = "mcp import: registry list: 503 Service Unavailable: registry overloaded [reading the body failed: unexpected EOF]"
	if !slices.Contains(strings.Split(stderr, "\n"), want) {
		t.Fatalf("stderr has no line %q:\n%s", want, stderr)
	}

	if stdout != "" {
		t.Errorf("a failed import printed config on stdout:\n%s", stdout)
	}
}
