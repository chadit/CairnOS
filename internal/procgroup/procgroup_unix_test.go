//go:build !windows

package procgroup_test

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/chadit/CairnOS/internal/procgroup"
)

// forkLoop prints a line and then forks sleeps in a tight loop, so a cancel
// sent once the line arrives lands while sh is forking. Each sleep holds stdout
// far longer than the test waits.
const forkLoop = "echo started\ni=0\nwhile [ $i -lt 200 ]; do sleep 30 & i=$((i+1)); done\nwait"

// waitDelay bounds the read after a cancel, the way the app's callers bound
// theirs. A run that ends inside half of it was ended by the group signal, and
// a passing run never waits it out, so it can be generous.
const waitDelay = 10 * time.Second

// groupEndBound is how long a case waits for a group to empty. A passing case
// stops waiting as soon as it does, so the bound costs nothing then.
const groupEndBound = 10 * time.Second

// startTimeout bounds the wait for a command's first line, so a command that
// never starts fails the test instead of hanging it.
const startTimeout = 30 * time.Second

// firstWrite reports the command's first output, and through Wait's copy
// goroutine it makes Wait hold until every holder of stdout has let go.
type firstWrite struct {
	written chan struct{}
	once    sync.Once
}

func (w *firstWrite) Write(p []byte) (int, error) {
	w.once.Do(func() { close(w.written) })

	return len(p), nil
}

// startCanceled starts script under KillOnCancel with sig and delay, waits for
// its first line, cancels it, and returns the command after Wait together with
// how long Wait took after the cancel.
func startCanceled(t *testing.T, script string, sig syscall.Signal, delay time.Duration) (*exec.Cmd, time.Duration) {
	t.Helper()

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	output := &firstWrite{written: make(chan struct{})}

	cmd := exec.CommandContext(ctx, "/bin/sh", "-c", script)
	cmd.Stdout = output
	cmd.WaitDelay = delay
	procgroup.KillOnCancel(cmd, sig)

	if err := cmd.Start(); err != nil {
		t.Fatalf("start: %v", err)
	}

	select {
	case <-output.written:
	case <-time.After(startTimeout):
		cancel()
		t.Fatalf("no output within %v", startTimeout)
	}

	canceled := time.Now()

	cancel()

	if err := procgroup.Wait(ctx, cmd); err == nil {
		t.Fatal("wait error = nil, want the signaled command's failure")
	}

	return cmd, time.Since(canceled)
}

// TestKillOnCancelEndsChildrenForkedDuringTheCancel covers the runners' signal.
// One SIGKILL can miss a child that is mid-fork, and that child holds stdout,
// so Wait returns this soon only if the repeats reach every child.
func TestKillOnCancelEndsChildrenForkedDuringTheCancel(t *testing.T) {
	t.Parallel()

	cmd, elapsed := startCanceled(t, forkLoop, syscall.SIGKILL, waitDelay)

	if bound := waitDelay / 2; elapsed > bound {
		t.Errorf("wait returned after %v, want under %v: a forked child held stdout", elapsed, bound)
	}

	requireGroupEmpties(t, cmd.Process.Pid)
}

// TestTerminateOnCancelLetsATrapFinishItsCleanup covers the update build's
// signal. The trap runs a child of its own, and a second SIGTERM would kill it,
// which skips the cleanup that follows it.
func TestTerminateOnCancelLetsATrapFinishItsCleanup(t *testing.T) {
	t.Parallel()

	// The background sleep outlives SIGTERM under macOS sh, so this case waits
	// for the SIGKILL that follows at the delay, which only has to outlast the
	// 0.2 second cleanup.
	const delay = 2 * time.Second

	marker := filepath.Join(t.TempDir(), "cleaned")
	script := "trap 'sleep 0.2 && echo cleaned > \"" + marker + "\"; exit 0' TERM\necho started\nsleep 30 &\nwait"

	cmd, _ := startCanceled(t, script, syscall.SIGTERM, delay)

	requireCleanedUp(t, marker)

	requireGroupEmpties(t, cmd.Process.Pid)
}

// TestTerminateOnCancelKillsAChildThatIgnoresIt covers a child that ignores
// SIGTERM and holds stdout. The child prints the first line only after its
// trap is set, so the cancel always meets a child that ignores it.
func TestTerminateOnCancelKillsAChildThatIgnoresIt(t *testing.T) {
	t.Parallel()

	const delay = 500 * time.Millisecond

	script := "sh -c 'trap \"\" TERM; echo started; exec sleep 30' &\nwait"

	cmd, _ := startCanceled(t, script, syscall.SIGTERM, delay)

	requireGroupEmpties(t, cmd.Process.Pid)
}

// leaderWithChild returns a leader script and the marker path. The leader
// starts childBody without holding its output, waits for the child's ready
// file, then prints a line. The child gets the marker, ready and cleaning paths
// as $1, $2 and $3. On SIGTERM the leader exits once the cleaning file exists,
// so Wait returns while the child's cleanup still runs.
func leaderWithChild(t *testing.T, childBody string) (string, string) {
	t.Helper()

	dir := t.TempDir()
	child := filepath.Join(dir, "child")
	marker := filepath.Join(dir, "marker")
	ready := filepath.Join(dir, "ready")
	cleaning := filepath.Join(dir, "cleaning")

	if err := os.WriteFile(child, []byte("#!/bin/sh\n"+childBody), 0o700); err != nil { // #nosec G306 -- an executable fixture
		t.Fatalf("write child: %v", err)
	}

	leader := "trap 'while [ ! -e \"" + cleaning + "\" ]; do sleep 0.01; done; exit 0' TERM\n" +
		"\"" + child + "\" \"" + marker + "\" \"" + ready + "\" \"" + cleaning + "\" </dev/null >/dev/null 2>&1 &\n" +
		"while [ ! -e \"" + ready + "\" ]; do sleep 0.01; done\necho started\nwait"

	return leader, marker
}

// TestTerminateOnCancelLetsAChildFinishItsCleanupAfterTheLeaderExits covers a
// child still cleaning up after SIGTERM once the leader is gone. The child
// holds no pipe, so Wait returns while the cleanup runs, and neither a second
// SIGTERM nor an early SIGKILL may cut it short.
func TestTerminateOnCancelLetsAChildFinishItsCleanupAfterTheLeaderExits(t *testing.T) {
	t.Parallel()

	leader, marker := leaderWithChild(t,
		"trap ': > \"$3\"; sleep 0.2 && echo cleaned > \"$1\"; exit 0' TERM\n: > \"$2\"\nwhile :; do sleep 0.05; done\n")

	cmd, _ := startCanceled(t, leader, syscall.SIGTERM, waitDelay)

	requireGroupEmpties(t, cmd.Process.Pid)

	requireCleanedUp(t, marker)
}

// requireCleanedUp fails unless a trap's cleanup wrote its marker in full.
func requireCleanedUp(t *testing.T, marker string) {
	t.Helper()

	got, err := os.ReadFile(marker) // #nosec G304 -- the path is under t.TempDir.
	if err != nil || string(got) != "cleaned\n" {
		t.Fatalf("cleanup marker = %q (%v), want the trap to finish its cleanup", got, err)
	}
}

// TestTerminateOnCancelKillsAChildThatIgnoresItAfterTheLeaderExits covers a
// child that ignores SIGTERM and holds no pipe. Wait returns once the leader
// exits, and the SIGKILL that follows at WaitDelay still ends the child.
func TestTerminateOnCancelKillsAChildThatIgnoresItAfterTheLeaderExits(t *testing.T) {
	t.Parallel()

	const delay = 500 * time.Millisecond

	leader, _ := leaderWithChild(t, "trap '' TERM\n: > \"$3\"\n: > \"$2\"\nexec sleep 30\n")

	cmd, _ := startCanceled(t, leader, syscall.SIGTERM, delay)

	requireGroupEmpties(t, cmd.Process.Pid)
}

// requireGroupEmpties fails unless every process in group is gone shortly after
// the command's Wait, and kills any survivor so it cannot outlive the test.
func requireGroupEmpties(t *testing.T, group int) {
	t.Helper()

	ticker := time.NewTicker(10 * time.Millisecond)
	defer ticker.Stop()

	deadline := time.After(groupEndBound)

	for !errors.Is(syscall.Kill(-group, 0), syscall.ESRCH) {
		select {
		case <-deadline:
			killSurvivors(t, group)
			t.Fatalf("process group %d still has members after the cancel", group)
		case <-ticker.C:
		}
	}
}

// killSurvivors ends whatever is left of group, so a failed case leaves nothing
// running after the test.
func killSurvivors(t *testing.T, group int) {
	t.Helper()

	if err := syscall.Kill(-group, syscall.SIGKILL); err != nil {
		t.Logf("kill the surviving group: %v", err)
	}
}

// TestKillOnCancelNeverSignalsGroupZeroOrOne covers a process id of 0 or 1,
// which no started command has. kill(0) reaches this process's own group and
// kill(-1) every process the account owns, so the cancel sends nothing and
// reports the process as already done. The case cancels with signal 0 and no
// WaitDelay, so even a build without the guard delivers no signal.
func TestKillOnCancelNeverSignalsGroupZeroOrOne(t *testing.T) {
	t.Parallel()

	for _, pid := range []int{0, 1} {
		cmd := exec.CommandContext(t.Context(), "/bin/true")
		procgroup.KillOnCancel(cmd, syscall.Signal(0))
		cmd.Process = &os.Process{Pid: pid}

		if err := cmd.Cancel(); !errors.Is(err, os.ErrProcessDone) {
			t.Errorf("cancel of pid %d = %v, want os.ErrProcessDone and no signal sent", pid, err)
		}
	}
}
