//go:build !windows

package builtins_test

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/chadit/CairnOS/internal/runner/builtins"
	"github.com/chadit/CairnOS/pkg/runner"
)

// Timing for the wrapper tests below. Each bound is half of how long a
// surviving child holds a pipe, so a run that returns inside it was ended by
// the mechanism under test rather than by that child exiting. strayChildHold
// is long enough that the CLI runner's 2-second WaitDelay fits under its half.
const (
	forkedChildHold = 3 * time.Second
	strayChildHold  = 10 * time.Second
)

// reapBound caps the wait for a process to be reaped, and groupEndBound the
// wait for a group to empty. A passing case stops waiting as soon as either
// happens. groupEndBound stays under strayChildHold, because a stray child
// exiting on its own would empty the group too.
const (
	reapBound     = 30 * time.Second
	groupEndBound = 5 * time.Second
)

// sleepFor is the sh command that sleeps for d, in whole seconds because POSIX
// sleep takes no fraction.
func sleepFor(d time.Duration) string {
	return "sleep " + strconv.Itoa(int(d/time.Second))
}

// forkingWrapper is a wrapper body whose CLI, played by sleep, runs as a child
// holding stdout. The echo after sleep keeps sh from exec-ing sleep as its last
// command, which would make this a single-process wrapper.
func forkingWrapper() string {
	return "echo started\n" + sleepFor(forkedChildHold) + "\necho done"
}

// executeUntilCanceled runs wrapper as the qwen CLI and cancels the run once
// the wrapper prints its first line, returning how long the run took to end
// after the cancel along with its error.
func executeUntilCanceled(t *testing.T, wrapper string) (time.Duration, error) {
	t.Helper()

	cli, err := builtins.NewCLI(builtins.QwenName, builtins.CLITool{Binary: wrapper}, nil)
	if err != nil {
		t.Fatalf("new cli: %v", err)
	}

	return executeCanceledOnFirstLine(t, cli, cliTask())
}

// requireKilledByCancel fails unless err is the permanent canceled error of a
// wrapper the cancellation killed. The exit error in the chain tells that apart
// from a run canceled before the wrapper started, which classifies the same
// way.
func requireKilledByCancel(t *testing.T, err error) {
	t.Helper()

	requireStopError(t, err, qwenCanceledCode, runner.ClassPermanent)

	exitErr, hasExit := errors.AsType[*exec.ExitError](err)
	if !hasExit {
		t.Fatalf("error = %v, want the killed wrapper's exit error in its chain", err)
	}

	// ExitCode is -1 only for a process a signal ended, so a wrapper that exited
	// on its own before the kill landed fails here.
	if code := exitErr.ExitCode(); code != -1 {
		t.Fatalf("wrapper exit code = %d, want -1 for a signal kill", code)
	}
}

// TestCLICancelKillsWrapperForkedChild covers a wrapper script that runs the
// real CLI as a child instead of exec-ing it. The child inherits stdout, so a
// kill that reached only the wrapper would leave run reading until the child
// exited on its own. Windows kills only the wrapper, hence the build tag.
func TestCLICancelKillsWrapperForkedChild(t *testing.T) {
	wrapper := writeShim(t, t.TempDir(), "forking-wrapper", forkingWrapper())

	t.Parallel()

	elapsed, err := executeUntilCanceled(t, wrapper)

	requireKilledByCancel(t, err)

	if bound := forkedChildHold / 2; elapsed > bound {
		t.Fatalf("run returned after %v, want under %v: only a group kill ends the read this soon", elapsed, bound)
	}
}

// TestCLICancelEndsRunHeldByEscapedChild covers a wrapper helper that left
// the process group through setsid and keeps stdout open. The group kill
// misses it, so only WaitDelay closing the pipes ends the read before the
// helper exits.
func TestCLICancelEndsRunHeldByEscapedChild(t *testing.T) {
	if _, err := exec.LookPath("setsid"); err != nil {
		t.Skip("setsid is not installed")
	}

	script := "setsid " + sleepFor(strayChildHold) + " &\n" + forkingWrapper()
	wrapper := writeShim(t, t.TempDir(), "escaping-wrapper", script)

	t.Parallel()

	elapsed, err := executeUntilCanceled(t, wrapper)

	requireKilledByCancel(t, err)

	if bound := strayChildHold / 2; elapsed > bound {
		t.Fatalf("run returned after %v, want under %v: the escaped child held stdout", elapsed, bound)
	}
}

// TestCLICleanExitIgnoresHelperHoldingStderr covers a tool that exits 0 while a
// background helper keeps stderr open. stdout is complete, so the run succeeds
// once WaitDelay passes rather than failing or waiting out the helper.
func TestCLICleanExitIgnoresHelperHoldingStderr(t *testing.T) {
	script := sleepFor(strayChildHold) + " >/dev/null &\necho ok"
	wrapper := writeShim(t, t.TempDir(), "stderr-holder", script)

	t.Parallel()

	cli, err := builtins.NewCLI(builtins.QwenName, builtins.CLITool{Binary: wrapper}, nil)
	if err != nil {
		t.Fatalf("new cli: %v", err)
	}

	start := time.Now()

	result, err := cli.Execute(t.Context(), cliTask())
	elapsed := time.Since(start)

	if err != nil {
		t.Fatalf("execute: %v", err)
	}

	if bound := strayChildHold / 2; elapsed > bound {
		t.Fatalf("run returned after %v, want under %v: the helper held stderr", elapsed, bound)
	}

	if output, isString := result.Output.(string); !isString || output != "ok" {
		t.Fatalf("output = %#v, want ok", result.Output)
	}
}

// TestCLICancelKillsEveryChildAWrapperForks covers a wrapper that keeps forking
// while the cancel lands. One group signal can miss a child that is mid-fork,
// and that child holds stdout, so the run returns this soon only if the kill
// reaches every child the wrapper started.
func TestCLICancelKillsEveryChildAWrapperForks(t *testing.T) {
	script := "echo started\ni=0\nwhile [ $i -lt 200 ]; do " + sleepFor(strayChildHold) + " & i=$((i+1)); done\nwait"
	wrapper := writeShim(t, t.TempDir(), "fork-loop-wrapper", script)

	t.Parallel()

	elapsed, err := executeUntilCanceled(t, wrapper)

	requireKilledByCancel(t, err)

	if bound := forkedChildHold / 2; elapsed > bound {
		t.Fatalf("run returned after %v, want under %v: a child forked during the cancel held stdout", elapsed, bound)
	}
}

// TestCLICancelLeavesAnotherJobRunning covers two jobs running at once. The
// canceled job's processes sit in a group of their own, apart from this
// process's group, so the kill reaches neither this process nor the other job.
// The surviving job waits for a release file written after the cancel, so it
// cannot finish before the cancel and pass by luck.
func TestCLICancelLeavesAnotherJobRunning(t *testing.T) {
	dir := t.TempDir()
	canceledWrapper := writeShim(t, dir, "canceled-job", "echo $$ > \"$0.pid\"\n"+forkingWrapper())
	survivingWrapper := writeShim(t, dir, "surviving-job",
		"echo started > \"$0.running\"\nwhile [ ! -e \"$0.release\" ]; do sleep 1; done\necho finished")

	t.Parallel()

	canceledJob, err := builtins.NewCLI(builtins.QwenName, builtins.CLITool{Binary: canceledWrapper}, nil)
	if err != nil {
		t.Fatalf("new canceled cli: %v", err)
	}

	survivingJob, err := builtins.NewCLI(builtins.QwenName, builtins.CLITool{Binary: survivingWrapper}, nil)
	if err != nil {
		t.Fatalf("new surviving cli: %v", err)
	}

	type outcome struct {
		err    error
		result runner.Result
	}

	survived := make(chan outcome, oneShotBufferSize)

	go func() {
		result, runErr := survivingJob.Execute(t.Context(), cliTask())
		survived <- outcome{result: result, err: runErr}
	}()

	waitForFile(t, survivingWrapper+".running")

	requireKilledByCancel(t, cancelInOwnGroup(t, canceledJob, canceledWrapper+".pid"))

	if err := os.WriteFile(survivingWrapper+".release", nil, 0o600); err != nil {
		t.Fatalf("release the surviving job: %v", err)
	}

	var got outcome

	select {
	case got = <-survived:
	case <-time.After(strayChildHold):
		t.Fatalf("surviving job did not finish within %v of its release", strayChildHold)
	}

	if got.err != nil {
		t.Fatalf("surviving job error = %v, want it to finish untouched by the other job's cancel", got.err)
	}

	if output, isString := got.result.Output.(string); !isString || !strings.HasSuffix(output, "finished") {
		t.Fatalf("surviving job output = %#v, want it to end with finished", got.result.Output)
	}
}

// cancelInOwnGroup runs streamer until its first line, checks that the process
// that recorded its pid in pidFile leads a group other than this process's, and
// then cancels the run and returns its error.
func cancelInOwnGroup(t *testing.T, streamer runner.Streamer, pidFile string) error {
	t.Helper()

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	stream := make(chan runner.Chunk)
	done := make(chan error, oneShotBufferSize)

	go func() {
		_, err := streamer.ExecuteStream(ctx, cliTask(), stream)
		done <- err
	}()

	select {
	case <-stream:
	case err := <-done:
		t.Fatalf("run ended before printing a line: %v", err)
	}

	pid := readChildPID(t, pidFile)

	group, err := syscall.Getpgid(pid)
	if err != nil {
		t.Fatalf("read the job's process group: %v", err)
	}

	if group != pid || group == syscall.Getpgrp() {
		t.Fatalf("job %d runs in group %d, want a group of its own apart from this process's group %d",
			pid, group, syscall.Getpgrp())
	}

	cancel()

	return <-done
}

// TestCLICancelAfterTheWrapperExitsEndsAChildHoldingStderr covers a cancel that
// lands after the wrapper exited while a child it started still holds stderr.
// os/exec stops watching the context once the wrapper is reaped, so its cancel
// never fires, and the run must still end that child.
func TestCLICancelAfterTheWrapperExitsEndsAChildHoldingStderr(t *testing.T) {
	wrapper := writeShim(t, t.TempDir(), "stderr-holding-wrapper",
		"echo $$ > \"$0.pid\"\n"+sleepFor(strayChildHold)+" >/dev/null &\necho started")

	t.Parallel()

	cli, err := builtins.NewCLI(builtins.QwenName, builtins.CLITool{Binary: wrapper}, nil)
	if err != nil {
		t.Fatalf("new cli: %v", err)
	}

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	stream := make(chan runner.Chunk)
	done := make(chan error, oneShotBufferSize)

	go func() {
		_, runErr := cli.ExecuteStream(ctx, cliTask(), stream)
		done <- runErr
	}()

	select {
	case <-stream:
	case runErr := <-done:
		t.Fatalf("run ended before printing a line: %v", runErr)
	}

	group := readChildPID(t, wrapper+".pid")

	// The wrapper's pid stops answering once Wait has reaped it, which is the
	// point where os/exec stops watching the context.
	waitForReap(t, group)

	cancel()

	requireStopError(t, <-done, qwenCanceledCode, runner.ClassPermanent)

	requireGroupGone(t, group)
}

// waitForReap blocks until pid no longer exists, zombie included.
func waitForReap(t *testing.T, pid int) {
	t.Helper()

	ticker := time.NewTicker(time.Millisecond)
	defer ticker.Stop()

	deadline := time.After(reapBound)

	for !errors.Is(syscall.Kill(pid, 0), syscall.ESRCH) {
		select {
		case <-deadline:
			t.Fatalf("process %d was not reaped within %v", pid, reapBound)
		case <-ticker.C:
		}
	}
}

// requireGroupGone fails unless the process group with id group empties soon
// after the run returned, and kills any survivor so it cannot outlive the test.
func requireGroupGone(t *testing.T, group int) {
	t.Helper()

	ticker := time.NewTicker(10 * time.Millisecond)
	defer ticker.Stop()

	deadline := time.After(groupEndBound)

	for !errors.Is(syscall.Kill(-group, 0), syscall.ESRCH) {
		select {
		case <-deadline:
			killSurvivors(t, group)
			t.Fatalf("process group %d still has members after the canceled run returned", group)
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

// TestCLIParentCancelWithAStepDeadlineSaysCanceled covers a parent that cancels
// a step which still has time left on its own deadline. The run context carries
// both, and the message must name the cancel that ended it.
func TestCLIParentCancelWithAStepDeadlineSaysCanceled(t *testing.T) {
	wrapper := writeShim(t, t.TempDir(), "deadline-wrapper", forkingWrapper())

	t.Parallel()

	cli, err := builtins.NewCLI(builtins.QwenName, builtins.CLITool{Binary: wrapper}, nil)
	if err != nil {
		t.Fatalf("new cli: %v", err)
	}

	task := cliTask()
	task.Deadline = time.Now().Add(time.Minute)

	_, err = executeCanceledOnFirstLine(t, cli, task)

	requireKilledByCancel(t, err)
}
