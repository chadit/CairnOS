//go:build !windows

package procgroup

import (
	"errors"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"sync"
	"syscall"
	"time"
)

// pollInterval spaces the checks after the first signal. A child that a fork
// was still creating when the first SIGKILL went out has joined the group well
// within it.
const pollInterval = 5 * time.Millisecond

// KillOnCancel starts cmd in a process group of its own, whose id is cmd's
// pid, and makes cmd's cancel signal that group with sig. The cancel acts only
// the first time it runs, whether os/exec or Wait runs it, and the package
// doc lists what it sends.
func KillOnCancel(cmd *exec.Cmd, sig syscall.Signal) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}

	var (
		once   sync.Once
		result error
	)

	cmd.Cancel = func() error {
		once.Do(func() { result = signalGroup(cmd.Process, sig, cmd.WaitDelay) })

		return result
	}
}

// signalGroup sends the first signal and leaves the follow-up to a goroutine,
// so os/exec starts its WaitDelay timer without waiting on it. A group that is
// already gone reads as a finished process, which is what os/exec expects and
// what keeps Wait's error meaningful.
func signalGroup(process *os.Process, sig syscall.Signal, bound time.Duration) error {
	if process == nil {
		return os.ErrProcessDone
	}

	group := process.Pid

	if err := killGroup(group, sig); err != nil {
		if errors.Is(err, syscall.ESRCH) {
			return os.ErrProcessDone
		}

		return fmt.Errorf("signal process group %d: %w", group, err)
	}

	if bound > 0 {
		go followUp(group, sig, bound)
	}

	return nil
}

// followUp polls the group until it is empty, which a failed send shows, or
// until bound passes. For SIGKILL each poll resends it; for any other signal a
// poll only checks the group exists. Whatever is left at bound gets SIGKILL,
// which ends a member the first signal missed or one that ignores it.
func followUp(group int, sig syscall.Signal, bound time.Duration) {
	probe := syscall.Signal(0)
	if sig == syscall.SIGKILL {
		probe = syscall.SIGKILL
	}

	ticker := time.NewTicker(pollInterval)
	defer ticker.Stop()

	stop := time.After(bound)

	for {
		select {
		case <-stop:
			killRemaining(group)

			return
		case <-ticker.C:
		}

		if killGroup(group, probe) != nil {
			return
		}
	}
}

// endRemaining runs the cancel KillOnCancel gave cmd. When os/exec already ran
// it, running it again does nothing.
func endRemaining(cmd *exec.Cmd) {
	if cmd.Cancel == nil {
		return
	}

	if err := cmd.Cancel(); err != nil && !errors.Is(err, os.ErrProcessDone) {
		slog.Debug("signal the rest of a process group", "group", cmd.Process.Pid, "error", err)
	}
}

// killRemaining sends the closing SIGKILL. An empty group is the outcome it
// wants, so ESRCH is not worth a log line.
func killRemaining(group int) {
	if err := killGroup(group, syscall.SIGKILL); err != nil && !errors.Is(err, syscall.ESRCH) {
		slog.Debug("kill the rest of a process group", "group", group, "error", err)
	}
}

// killGroup is the one place the package signals a group. An id of 1 or less
// is never a group KillOnCancel made: kill(0) reaches this process's own group
// and kill(-1) every process the account owns. Such an id reads as a group
// that is already gone, the way ESRCH reports one.
func killGroup(group int, sig syscall.Signal) error {
	if group <= 1 {
		return syscall.ESRCH
	}

	//nolint:wrapcheck // callers match on syscall.ESRCH and wrap the rest themselves
	return syscall.Kill(-group, sig)
}
