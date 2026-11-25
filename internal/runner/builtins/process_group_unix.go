//go:build !windows

package builtins

import (
	"os/exec"
	"syscall"

	"github.com/chadit/CairnOS/internal/procgroup"
)

// groupProcess gives a child its own process group and kills that group on
// cancel, since every caller may run a script that forks its real work.
// Neither launchd's job-exit sweep nor a terminal hangup reaches the new group,
// so cmd/cairnos turns SIGTERM and SIGHUP into a cancel. A SIGKILL to the
// parent still leaves the group running.
func groupProcess(cmd *exec.Cmd) {
	procgroup.KillOnCancel(cmd, syscall.SIGKILL)
}
