//go:build !windows

package engine_test

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/chadit/CairnOS/internal/engine"
	"github.com/chadit/CairnOS/internal/runner/builtins"
	"github.com/chadit/CairnOS/internal/store"
	"github.com/chadit/CairnOS/internal/workflow"
	"github.com/chadit/CairnOS/pkg/runner"
)

// execStopTOML runs one exec step that touches a marker once its command runs
// and then sleeps far longer than any case waits. The first slot takes the
// workflow's own lines, the second the step's, and the third the marker path.
const execStopTOML = `
[workflow]
name = "exec_stop"
%s

[action.nap]
runner = "exec"
%s
params = { command = "/bin/sh", args = ["-c", 'touch "$1" && exec /bin/sleep 30', "sh", '%s'] }
`

// stopLimit is the run or step timeout the deadline cases set. The step sleeps
// for 30 seconds, so only the limit can end it.
const stopLimit = `timeout = "200ms"`

// TestExecStepStopsTheRunWithTheEngineCode drives the exec runner through each
// way a running step can stop. The runner sets its own deadline to the step's,
// so its timer can fire before the engine's, and the run and the step must
// still carry the engine's code for that ending.
func TestExecStepStopsTheRunWithTheEngineCode(t *testing.T) {
	t.Parallel()

	for _, tt := range []struct {
		name       string
		runLines   string
		stepLines  string
		wantStatus store.RunStatus
		wantCode   string
		cancel     bool
	}{
		{name: "an operator cancel", cancel: true, wantStatus: store.RunCanceled, wantCode: engine.CodeCanceled},
		{name: "a run past its timeout", runLines: stopLimit, wantStatus: store.RunFailed, wantCode: engine.CodeRunTimeout},
		{name: "a step past its own timeout", stepLines: stopLimit, wantStatus: store.RunFailed, wantCode: engine.CodeActionTimeout},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			dir := t.TempDir()
			marker := filepath.Join(dir, "started")

			// Loaded from a file, since allow_actions admits nothing an inline
			// definition names.
			path := filepath.Join(dir, "exec_stop.toml")
			if err := os.WriteFile(path, fmt.Appendf(nil, execStopTOML, tt.runLines, tt.stepLines, marker), 0o600); err != nil {
				t.Fatalf("write workflow: %v", err)
			}

			flow, err := workflow.Load(path)
			if err != nil {
				t.Fatalf("load workflow: %v", err)
			}

			eng, db := newEngineWithRunners(t, baseConfig(), map[string]runner.Factory{builtins.ExecName: execFactory(t, "nap")})

			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()

			if tt.cancel {
				go cancelOnceTouched(ctx, cancel, marker)
			}

			run, err := eng.RunWorkflow(ctx, flow, nil, triggerCLI)
			if err != nil {
				t.Fatalf("RunWorkflow: %v", err)
			}

			wantRunStatus(t, run, tt.wantStatus)
			wantErrCode(t, run.Error, tt.wantCode)

			nap := db.wantActionStatus(t, run.ID, "nap", store.ActionFailed)
			wantErrCode(t, nap.Error, tt.wantCode)
		})
	}
}

// cancelOnceTouched cancels the run once marker exists, so the cancel always
// meets a command that is running. It gives up when ctx ends first, which
// leaves a step that never ran to fail the case on its status.
func cancelOnceTouched(ctx context.Context, cancel context.CancelFunc, marker string) {
	ticker := time.NewTicker(time.Millisecond)
	defer ticker.Stop()

	for {
		if _, err := os.Stat(marker); !errors.Is(err, os.ErrNotExist) {
			cancel()

			return
		}

		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}
