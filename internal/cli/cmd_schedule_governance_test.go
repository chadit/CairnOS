package cli_test

import (
	"bytes"
	"context"
	"testing"
	"time"

	"github.com/chadit/CairnOS/internal/cli"
	"github.com/chadit/CairnOS/internal/environ"
	"github.com/chadit/CairnOS/internal/store"
)

// governedScheduleName is the workflow the schedule run governance cases fire.
const governedScheduleName = "metered"

// governedScheduleFlow fires every ten seconds, the floor a schedule may use, so
// a schedule run daemon fires it inside one case. One run's cost passes the
// pause-mode limit, so the second run of the month is over budget.
const governedScheduleFlow = `
[workflow]
name     = "metered"
schedule = "*/10 * * * * *"

[workflow.budget]
period    = "month"
limit_usd = 0.10
on_exceed = "pause"

[action.work]
runner = "mock"
params = { cost_usd = 0.25 }
`

// deferredFireMarker is the line the queue worker logs when a claimed item's
// run fails and goes back for a retry, the signal that the fire was handled.
const deferredFireMarker = "work item deferred for retry"

// scheduledFireBound covers the ten-second cadence plus the worker's poll.
const scheduledFireBound = 30 * time.Second

// interruptExitBound is how long a command gets to exit once a timed-out case
// cancels it. One that ignores the cancel fails the case here instead of
// hanging until go test kills the binary.
const interruptExitBound = 10 * time.Second

// TestScheduleRunRefusesAWorkflowOverItsBudget proves a scheduled fire meets the
// same budget gate a run does: once spend passes a pause-mode limit, run is
// refused before any record exists, and so is the fire schedule run makes.
func TestScheduleRunRefusesAWorkflowOverItsBudget(t *testing.T) {
	t.Parallel()

	dir := initDir(t)
	path := writeWorkflow(t, dir, governedScheduleFlow)

	if code, _, stderr := runCLI(t, runCmd, path, flagDirArg, dir); code != cli.ExitOK {
		t.Fatalf("seed run exit = %d, want %d\nstderr: %s", code, cli.ExitOK, stderr)
	}

	assertRunRefused(t, dir, path, 1)
	addSchedule(t, dir, path)
	fireScheduleOnce(t, dir)

	if got := countRuns(t, dir); got != 1 {
		t.Fatalf("runs after the scheduled fire = %d, want only the 1 seed run", got)
	}
}

// TestScheduleRunHoldsAPausedWorkflow proves a scheduled fire meets the same
// pause gate a run does: a paused workflow's run is refused before any record
// exists, and so is the fire schedule run makes.
func TestScheduleRunHoldsAPausedWorkflow(t *testing.T) {
	t.Parallel()

	dir := initDir(t)
	path := writeWorkflow(t, dir, governedScheduleFlow)

	if code, _, stderr := runCLI(t, pauseCmd, governedScheduleName, flagDirArg, dir); code != cli.ExitOK {
		t.Fatalf("pause exit = %d, want %d\nstderr: %s", code, cli.ExitOK, stderr)
	}

	assertRunRefused(t, dir, path, 0)
	addSchedule(t, dir, path)
	fireScheduleOnce(t, dir)

	if got := countRuns(t, dir); got != 0 {
		t.Fatalf("runs after the scheduled fire = %d, want 0 while the workflow is paused", got)
	}
}

// assertRunRefused pins the run command's side of the comparison: the refusal
// exits failed and leaves the run count where it was.
func assertRunRefused(t *testing.T, dir, path string, runsBefore int) {
	t.Helper()

	if code, _, stderr := runCLI(t, runCmd, path, flagDirArg, dir); code != cli.ExitFailure {
		t.Fatalf("governed run exit = %d, want the refusal's %d\nstderr: %s", code, cli.ExitFailure, stderr)
	}

	if got := countRuns(t, dir); got != runsBefore {
		t.Fatalf("runs after the refused run = %d, want %d", got, runsBefore)
	}
}

// fireScheduleOnce runs schedule run until the worker defers its first claimed
// item, then interrupts it. The process environment stays out, so a notify
// webhook exported in the shell cannot send this case's lines anywhere.
func fireScheduleOnce(t *testing.T, dir string) {
	t.Helper()

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	// stdout is read only after the exit drain, once the command stopped writing.
	stdout := &bytes.Buffer{}
	stderr := newSignalWriter(deferredFireMarker)
	exit := make(chan int, oneShotChanSize)

	go func() {
		exit <- cli.New(stdout, stderr).WithEnv(environ.Map(nil)).Run(ctx, []string{scheduleCmd, runCmd, flagDirArg, dir})
	}()

	select {
	case <-stderr.ready:
	case code := <-exit:
		t.Fatalf("schedule run exited %d before its fire was handled\nstdout: %s\nstderr: %s", code, stdout.String(), stderr.String())
	case <-time.After(scheduledFireBound):
		cancel()

		select {
		case code := <-exit:
			t.Fatalf("schedule run never deferred its fire (exit %d, %d runs stored)\nstdout: %s\nstderr: %s",
				code, countRuns(t, dir), stdout.String(), stderr.String())
		case <-time.After(interruptExitBound):
			// The command may still be writing both buffers, so neither is read.
			t.Fatalf("schedule run never deferred its fire and did not exit within %s of the interrupt", interruptExitBound)
		}
	}

	cancel()

	if code := <-exit; code != cli.ExitOK {
		t.Fatalf("schedule run exit = %d, want %d\nstderr: %s", code, cli.ExitOK, stderr.String())
	}
}

// countRuns reads how many runs the home's store holds.
func countRuns(t *testing.T, dir string) int {
	t.Helper()

	runs, err := openRunStore(t, dir).ListRuns(t.Context(), store.ListFilter{})
	if err != nil {
		t.Fatalf("list runs: %v", err)
	}

	return len(runs)
}
