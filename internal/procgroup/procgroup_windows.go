//go:build windows

package procgroup

import "os/exec"

func endRemaining(*exec.Cmd) {
	// Windows has no process group to signal, and the reaped leader was the
	// only process Wait knew about, so nothing is left to end.
}
