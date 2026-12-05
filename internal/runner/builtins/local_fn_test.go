package builtins_test

import (
	"testing"

	"github.com/chadit/CairnOS/internal/runner/builtins"
	"github.com/chadit/CairnOS/pkg/runner"
)

// TestLocalFnRejectsAMissingOrNonStringFn covers a task whose fn param is
// absent or not a string. Validate and Execute both refuse it as a permanent
// param error with the same code and message.
func TestLocalFnRejectsAMissingOrNonStringFn(t *testing.T) {
	t.Parallel()

	cases := []struct {
		params      map[string]any
		name        string
		wantCode    string
		wantMessage string
	}{
		{
			name: "missing fn", params: map[string]any{},
			wantCode: builtins.LocalFnName + ".missing_fn", wantMessage: "params must include fn",
		},
		{
			name: "non-string fn", params: map[string]any{paramFn: int64(7)},
			wantCode: builtins.LocalFnName + ".bad_fn", wantMessage: "fn must be a string",
		},
	}

	for _, tt := range cases {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			localFn := builtins.NewLocalFn(nil)
			task := &runner.Task{RunID: testRunID, ActionName: actionCalc, Params: tt.params, Resolved: true}

			requirePermanentParamError(t, localFn.Validate(task), tt.wantCode, tt.wantMessage)

			_, err := localFn.Execute(t.Context(), task)
			requirePermanentParamError(t, err, tt.wantCode, tt.wantMessage)
		})
	}
}

// TestLocalFnExecuteRefusesAnUnresolvedFnReference covers a task that reaches
// Execute with fn still holding a reference. Validate lets it through for
// launch time, so Execute must refuse it instead of calling a function that is
// not registered.
func TestLocalFnExecuteRefusesAnUnresolvedFnReference(t *testing.T) {
	t.Parallel()

	localFn := builtins.NewLocalFn(nil)
	task := &runner.Task{RunID: testRunID, ActionName: actionCalc, Params: map[string]any{paramFn: unresolved}, Resolved: false}

	_, err := localFn.Execute(t.Context(), task)

	requirePermanentParamError(t, err, builtins.LocalFnName+".bad_fn", `fn must name a registered function, got "`+unresolved+`"`)
}

// requirePermanentParamError fails unless err is a permanent runner error with
// the wanted code and message. The message is what a workflow author reads, so
// the tests read its text.
func requirePermanentParamError(t *testing.T, err error, wantCode, wantMessage string) {
	t.Helper()

	classified := classifiedError(t, err)
	if classified.Class != runner.ClassPermanent || classified.Code != wantCode || classified.Message != wantMessage {
		t.Fatalf("class/code/message = %v/%q/%q, want permanent/%q/%q", classified.Class, classified.Code, classified.Message, wantCode, wantMessage)
	}
}
