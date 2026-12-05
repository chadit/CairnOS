//go:build !windows

package cli_test

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/chadit/CairnOS/internal/cli"
	"github.com/chadit/CairnOS/internal/environ"
	"github.com/chadit/CairnOS/internal/rootfile"
)

// buildEndBound covers the build's five-second WaitDelay, the longest a build
// may outlast its exit while something holds its output, plus slack for a
// loaded machine.
const buildEndBound = 30 * time.Second

// groupEndBound caps the wait for a group to empty. A passing case stops
// waiting as soon as it does, so the bound costs nothing then.
const groupEndBound = 10 * time.Second

// buildResultSlots gives the build's result channel one slot, so the goroutine
// running UpdateBuild exits even when the case fails before reading it.
const buildResultSlots = 1

// TestUpdateBuildCancelAfterMakeExitsEndsAChildHoldingItsOutput covers a cancel
// that lands after make exited while a child it started still holds the output
// pipe. os/exec stops watching the context once make is reaped, so its cancel
// never fires, and the build must still end that child.
func TestUpdateBuildCancelAfterMakeExitsEndsAChildHoldingItsOutput(t *testing.T) {
	t.Parallel()

	goDir := t.TempDir()
	writeExecutable(t, filepath.Join(goDir, "go"), "#!/bin/sh\nexit 0\n")

	// The child starts before the pid file lands, so the group already holds it
	// when the test reads the pid. The build's PATH holds only the stubs, so the
	// script names its tools by absolute path.
	makeDir := t.TempDir()
	makeBin := filepath.Join(makeDir, "make")
	writeExecutable(t, makeBin,
		"#!/bin/sh\n/bin/sleep 30 >/dev/null &\necho $$ > \"$0.tmp\" && /bin/mv \"$0.tmp\" \"$0.pid\"\necho built\n")

	app := cli.New(&bytes.Buffer{}, &bytes.Buffer{}).
		WithEnv(environ.Map(map[string]string{pathEnvKey: makeDir + string(os.PathListSeparator) + goDir}))

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	done := make(chan error, buildResultSlots)

	go func() { done <- app.UpdateBuild(ctx, t.TempDir()) }()

	group := readPIDOnceWritten(t, makeBin+".pid", done)

	// make's pid stops answering once Wait has reaped it, which is the point
	// where os/exec stops watching the context.
	waitUntilGone(t, group)
	cancel()

	select {
	case err := <-done:
		if err == nil {
			t.Fatal("UpdateBuild() error = nil, want the canceled build's failure")
		}
	case <-time.After(buildEndBound):
		t.Fatalf("UpdateBuild did not return within %v of the cancel", buildEndBound)
	}

	requireGroupEnded(t, group)
}

// readPIDOnceWritten waits for path, which a script moves into place whole, and
// returns the pid it holds. A build that ends first fails the case with its
// error instead of a timeout.
func readPIDOnceWritten(t *testing.T, path string, done <-chan error) int {
	t.Helper()

	ticker := time.NewTicker(time.Millisecond)
	defer ticker.Stop()

	deadline := time.After(buildEndBound)

	for {
		if raw, err := os.ReadFile(path); err == nil {
			return parsePID(t, raw)
		}

		select {
		case err := <-done:
			t.Fatalf("UpdateBuild ended before make wrote its pid: %v", err)
		case <-deadline:
			t.Fatalf("no pid at %s within %v", path, buildEndBound)
		case <-ticker.C:
		}
	}
}

// parsePID reads the pid a script wrote. A value of 1 or less is refused,
// because the case signals the group with that id, and 0 or 1 would reach this
// process's own group or every process the user owns.
func parsePID(t *testing.T, raw []byte) int {
	t.Helper()

	pid, err := strconv.Atoi(strings.TrimSpace(string(raw)))
	if err != nil || pid <= 1 {
		t.Fatalf("parse pid %q: %v, want a pid above 1", raw, err)
	}

	return pid
}

// waitUntilGone blocks until pid no longer exists, zombie included.
func waitUntilGone(t *testing.T, pid int) {
	t.Helper()

	ticker := time.NewTicker(time.Millisecond)
	defer ticker.Stop()

	deadline := time.After(buildEndBound)

	for !errors.Is(syscall.Kill(pid, 0), syscall.ESRCH) {
		select {
		case <-deadline:
			t.Fatalf("process %d was not reaped within %v", pid, buildEndBound)
		case <-ticker.C:
		}
	}
}

// requireGroupEnded fails unless the process group with id group empties soon
// after the build returned. A survivor is killed so it ends with the case.
func requireGroupEnded(t *testing.T, group int) {
	t.Helper()

	ticker := time.NewTicker(10 * time.Millisecond)
	defer ticker.Stop()

	deadline := time.After(groupEndBound)

	for !errors.Is(syscall.Kill(-group, 0), syscall.ESRCH) {
		select {
		case <-deadline:
			killGroupSurvivors(t, group)
			t.Fatalf("process group %d still has members after the canceled build returned", group)
		case <-ticker.C:
		}
	}
}

// killGroupSurvivors ends whatever is left of group after a failed case.
func killGroupSurvivors(t *testing.T, group int) {
	t.Helper()

	if err := syscall.Kill(-group, syscall.SIGKILL); err != nil {
		t.Logf("kill the surviving group: %v", err)
	}
}

// fifoRefusalBound is how long the FIFO pull case waits for the refusal. It
// comes back in milliseconds, and a blocked open would never come back.
const fifoRefusalBound = 30 * time.Second

// TestUpdatePullRefusesAFIFOSecretsFile covers a FIFO with no writer where the
// generated secrets file should be. Hashing it would hang the update, so the
// pull step fails at once, before it runs the new build.
func TestUpdatePullRefusesAFIFOSecretsFile(t *testing.T) {
	t.Parallel()

	home := t.TempDir()
	ran := filepath.Join(t.TempDir(), "ran")
	binary := filepath.Join(t.TempDir(), updateLinkName)
	writeExecutable(t, binary, "#!/bin/sh\n: > "+ran+"\n")

	if err := syscall.Mkfifo(filepath.Join(home, "secrets.env"), 0o600); err != nil {
		t.Fatalf("mkfifo: %v", err)
	}

	pull := cli.New(&bytes.Buffer{}, &bytes.Buffer{}).DefaultUpdateSteps(&cli.UpdateRun{Home: home}).Pull
	done := make(chan error, oneShotChanSize)

	go func() {
		_, err := pull(t.Context(), binary, home)
		done <- err
	}()

	select {
	case err := <-done:
		if !errors.Is(err, rootfile.ErrNotRegular) {
			t.Fatalf("pull error = %v, want %v", err, rootfile.ErrNotRegular)
		}
	case <-time.After(fifoRefusalBound):
		t.Fatalf("the pull step was still blocked on a FIFO after %s", fifoRefusalBound)
	}

	if _, err := os.Stat(ran); err == nil {
		t.Error("the stand-in build ran although the secrets file was refused")
	}
}
