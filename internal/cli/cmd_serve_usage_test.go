//go:build !windows

package cli_test

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/chadit/CairnOS/internal/cli"
)

// usageSignalPoll is how often the test looks for the file the fake report
// script writes. The file stays once written, so a look that comes late still
// finds it.
const usageSignalPoll = 20 * time.Millisecond

// usageScriptBound is how long serve gets to run the script after it is ready.
const usageScriptBound = time.Minute

func TestServeRunsTheUsageReportScriptOnStart(t *testing.T) {
	files := t.TempDir()

	// A regular file rather than a FIFO. A FIFO's write goes to whichever
	// reader has it open, and under load a reader other than this test took
	// the write, which left the test's own open waiting for a writer that
	// would not come for another 15 minutes.
	signal := filepath.Join(files, "ran")
	script := filepath.Join(files, "usage-report")

	if err := os.WriteFile(script, []byte("#!/bin/sh\nprintf 'ran\\n' > \"$(dirname \"$0\")/ran\"\n"), 0o700); err != nil {
		t.Fatalf("write script: %v", err)
	}

	block := "\n[runner.usage]\nscript = [\"" + script + "\"]\noutput = \"" + filepath.Join(files, "usage.json") +
		"\"\ninterval = 900\n"
	dir := bridgeServeDir(t, serveConfigTOML+block)

	t.Parallel()

	stdout, stderr, exit, cancel := serveUntilReady(t, dir, nil)

	poll := time.NewTicker(usageSignalPoll)
	defer poll.Stop()

	deadline := time.After(usageScriptBound)

	for !usageScriptRan(signal) {
		select {
		case code := <-exit:
			t.Fatalf("serve exited %d before running the usage script\nstdout: %s\nstderr: %s",
				code, stdout.String(), stderr.String())
		case <-deadline:
			failUsageScriptWait(t, stdout, stderr, exit, cancel)
		case <-poll.C:
		}
	}

	cancel()

	if code := <-exit; code != cli.ExitOK {
		t.Fatalf("serve exit = %d, want %d", code, cli.ExitOK)
	}

	if !strings.Contains(stdout.String(), "usage report script running every 15m0s") {
		t.Fatalf("stdout missing the usage refresh banner:\n%s", stdout.String())
	}
}

// usageScriptRan reports whether the fake report script has written its whole
// line to path.
func usageScriptRan(path string) bool {
	data, err := os.ReadFile(path)

	return err == nil && string(data) == "ran\n"
}

// failUsageScriptWait stops serve and fails the case once the script has not
// run within the bound. stderr is a plain buffer serve writes to, so it is read
// only after the exit drain shows serve has stopped writing.
func failUsageScriptWait(t *testing.T, stdout *signalWriter, stderr *bytes.Buffer, exit <-chan int, cancel context.CancelFunc) {
	t.Helper()

	cancel()

	select {
	case code := <-exit:
		t.Fatalf("serve never ran the usage script (exit %d)\nstdout: %s\nstderr: %s",
			code, stdout.String(), stderr.String())
	case <-time.After(interruptExitBound):
		t.Fatalf("serve never ran the usage script and did not exit within %s of the interrupt", interruptExitBound)
	}
}
