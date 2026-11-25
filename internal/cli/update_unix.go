//go:build linux || darwin

package cli

import (
	"os/exec"
	"syscall"

	"github.com/chadit/CairnOS/internal/procgroup"
)

// killGroupOnCancel starts the command in a process group of its own and
// signals the whole group on cancel. Otherwise canceling kills make alone, and
// the go processes it started keep building after serve has let go. SIGTERM
// instead of SIGKILL gives make the chance to remove a half-written target.
func killGroupOnCancel(command *exec.Cmd) {
	procgroup.KillOnCancel(command, syscall.SIGTERM)
}
