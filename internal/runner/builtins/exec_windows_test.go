//go:build windows

package builtins_test

import (
	"os"
	"os/exec"
	"slices"
	"strings"
	"testing"

	"github.com/chadit/CairnOS/internal/runner/builtins"
)

// TestExecLeavesPWDAloneOnWindows covers the os/exec rule that a Windows child
// gets no PWD from its workdir. The given environment carries no PWD of its
// own, so a PWD the child sees could only come from the runner.
func TestExecLeavesPWDAloneOnWindows(t *testing.T) {
	t.Parallel()

	shell, err := exec.LookPath("cmd.exe")
	if err != nil {
		t.Skip("cmd.exe is not on PATH")
	}

	inherited := slices.DeleteFunc(os.Environ(), func(entry string) bool {
		return strings.HasPrefix(strings.ToUpper(entry), pwdName+"=")
	})

	built, err := builtins.ExecFactoryWithHostEnv(nil, inherited, builtins.ExecTrust{})(execConfig(nil))
	if err != nil {
		t.Fatalf("build exec: %v", err)
	}

	result, err := built.Execute(t.Context(), execTask(map[string]any{
		cmdKey:  shell,
		argsKey: []any{"/c", "if defined PWD (echo set) else (echo unset)"},
		wdKey:   t.TempDir(),
	}))
	if err != nil {
		t.Fatalf("execute: %v", err)
	}

	if result.Output != "unset" {
		t.Fatalf("output = %#v, want unset: the runner gave a Windows child a PWD", result.Output)
	}
}
