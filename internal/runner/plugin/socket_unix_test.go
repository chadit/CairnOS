//go:build !windows

package plugin_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestPluginStartsUnderADeepTMPDIR covers a TMPDIR deep enough that a socket
// under it would pass the platform's socket path limit. Bind used to fail
// there with EINVAL; the plugin now starts with its socket folder elsewhere
// and answers a call.
func TestPluginStartsUnderADeepTMPDIR(t *testing.T) {
	deep := filepath.Join(t.TempDir(), strings.Repeat("d", 120))
	if err := os.Mkdir(deep, 0o700); err != nil {
		t.Fatalf("make the deep folder: %v", err)
	}

	t.Setenv("TMPDIR", deep)

	plug := newEchoPlugin(t)

	if strings.HasPrefix(plug.SocketDir(), deep) {
		t.Fatalf("socket folder %s sits under the deep TMPDIR", plug.SocketDir())
	}

	result, err := plug.Execute(t.Context(), echoTask(map[string]any{messageKey: greeting}))
	if err != nil {
		t.Fatalf("execute: %v", err)
	}

	output, isMap := result.Output.(map[string]any)
	if !isMap || output[messageKey] != greeting {
		t.Fatalf("output = %#v, want the %q message echoed", result.Output, greeting)
	}
}
