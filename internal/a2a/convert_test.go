package a2a_test

import (
	"context"
	"testing"
	"time"

	"github.com/chadit/CairnOS/internal/a2a"
	a2av1 "github.com/chadit/CairnOS/internal/api/gen/cairnos/a2a/v1"
	"github.com/chadit/CairnOS/internal/store"
)

// actionReader is a store.RunReader holding one run and its action rows. It
// hands GetTask an action output that no real store would persist.
type actionReader struct {
	run     *store.Run
	results []*store.ActionResult
}

func (r actionReader) GetRun(context.Context, string) (*store.Run, error) {
	return r.run, nil
}

func (r actionReader) ListRuns(context.Context, store.ListFilter) ([]*store.Run, error) {
	return []*store.Run{r.run}, nil
}

func (r actionReader) ListActionResults(context.Context, string) ([]*store.ActionResult, error) {
	return r.results, nil
}

// TestGetTaskRendersNonJSONOutputAsText pins the conversion A2A shares with the
// native API: an action output that structpb cannot hold comes back as its
// text rather than as an empty output.
func TestGetTaskRendersNonJSONOutputAsText(t *testing.T) {
	t.Parallel()

	const runID = "run-non-json"

	output := 1500 * time.Millisecond
	reader := actionReader{
		run: &store.Run{ID: runID, WorkflowName: helloSkill, Status: store.RunSucceeded},
		results: []*store.ActionResult{
			{RunID: runID, ActionName: "greet", Status: store.ActionSucceeded, Output: output},
		},
	}

	got, err := a2a.NewService(&a2a.ServiceConfig{Store: reader}).GetTask(t.Context(), &a2av1.GetTaskRequest{TaskId: runID})
	if err != nil {
		t.Fatalf("GetTask: %v", err)
	}

	actions := got.GetActions()
	if len(actions) != 1 {
		t.Fatalf("GetTask returned %d actions, want 1", len(actions))
	}

	if text := actions[0].GetOutput().GetStringValue(); text != output.String() {
		t.Errorf("action output = %q, want %q", text, output.String())
	}
}
