package cli_test

import (
	"fmt"
	"strings"
	"testing"

	"github.com/chadit/CairnOS/internal/store"
)

// The scheduled parent and the child it calls by name from the home's
// workflows directory.
const (
	scheduledParentName = "nightly_parent"
	scheduledChildName  = "nightly_child"
)

// scheduledParentFlow calls the child, then fails on purpose once the call is
// done. The failure is what makes the queue worker log a deferral, which is
// the case's signal that the fire was handled.
const scheduledParentFlow = `
[workflow]
name     = "nightly_parent"
schedule = "*/10 * * * * *"

[action.call]
kind     = "workflow"
workflow = "nightly_child"

[action.after]
runner     = "mock"
depends_on = ["call"]
params     = { fail_class = "permanent" }
`

const scheduledChildFlow = `
[workflow]
name = "nightly_child"

[action.work]
runner = "mock"
`

// TestScheduleRunRunsTheSubWorkflowAParentCalls proves a scheduled fire
// resolves a workflow call the way run does: the child named in the parent's
// call action runs to success as the parent's own child run.
func TestScheduleRunRunsTheSubWorkflowAParentCalls(t *testing.T) {
	t.Parallel()

	dir := initDir(t)
	writeWorkflowFile(t, dir, scheduledChildName+".toml", scheduledChildFlow)
	addSchedule(t, dir, writeWorkflowFile(t, dir, scheduledParentName+".toml", scheduledParentFlow))
	fireScheduleOnce(t, dir)

	runs, err := openRunStore(t, dir).ListRuns(t.Context(), store.ListFilter{})
	if err != nil {
		t.Fatalf("list runs: %v", err)
	}

	parents := make(map[string]bool, len(runs))

	for _, run := range runs {
		if run.WorkflowName == scheduledParentName {
			parents[run.ID] = true
		}
	}

	for _, run := range runs {
		if run.WorkflowName == scheduledChildName && run.Status == store.RunSucceeded && parents[run.ParentRunID] {
			return
		}
	}

	t.Fatalf("runs after the scheduled fire = %s, want a succeeded %s run whose parent is a %s run",
		describeRuns(runs), scheduledChildName, scheduledParentName)
}

// describeRuns names each run's workflow, status, and parent for a failure
// message.
func describeRuns(runs []*store.Run) string {
	described := make([]string, 0, len(runs))

	for _, run := range runs {
		described = append(described, fmt.Sprintf("%s %s parent=%q", run.WorkflowName, run.Status, run.ParentRunID))
	}

	return strings.Join(described, "; ")
}
