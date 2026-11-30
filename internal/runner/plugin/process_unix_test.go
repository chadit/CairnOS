//go:build !windows

package plugin_test

import (
	"errors"
	"syscall"
	"testing"

	"github.com/chadit/CairnOS/pkg/runner"
)

// killProcessTree SIGKILLs the whole group the plugin leads. New starts the
// child with Setpgid, so the group id equals the pid the caller passes.
func killProcessTree(t *testing.T, pid int) {
	t.Helper()

	if err := syscall.Kill(-pid, syscall.SIGKILL); err != nil {
		t.Fatalf("kill plugin process group %d: %v", pid, err)
	}
}

// requireProcessGone fails unless the process has been reaped. Close waits for
// the reap before returning, so signal 0 must report ESRCH with no polling.
func requireProcessGone(t *testing.T, pid int) {
	t.Helper()

	if err := syscall.Kill(pid, 0); !errors.Is(err, syscall.ESRCH) {
		t.Fatalf("plugin process %d still findable after Close (kill err = %v)", pid, err)
	}
}

// TestPluginValidatePastItsOwnLimitIsATransientTimeout covers a plugin that
// stops answering during Validate. That round trip runs under the runner's own
// limit, not a caller's, so the runner names the ending: a transient
// echo.timeout, which a retry under a fresh limit can clear. The case waits out
// the whole ten-second limit.
func TestPluginValidatePastItsOwnLimitIsATransientTimeout(t *testing.T) {
	t.Parallel()

	plug := newEchoPlugin(t)
	pid := pluginPID(t, plug)

	// A stopped process keeps its socket open and answers nothing. The cleanup
	// resumes it before Close needs it to exit.
	if err := syscall.Kill(pid, syscall.SIGSTOP); err != nil {
		t.Fatalf("stop plugin process %d: %v", pid, err)
	}

	t.Cleanup(func() {
		if err := syscall.Kill(pid, syscall.SIGCONT); err != nil {
			t.Errorf("resume plugin process %d: %v", pid, err)
		}
	})

	err := plug.Validate(echoTask(map[string]any{messageKey: greeting}))

	classified, isClassified := errors.AsType[*runner.Error](err)
	if !isClassified || classified.Class != runner.ClassTransient || classified.Code != echoName+".timeout" {
		t.Fatalf("error = %v, want a transient %s.timeout", err, echoName)
	}
}
