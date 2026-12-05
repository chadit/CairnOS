package builtins

import (
	"context"
	"fmt"
	"strings"

	"github.com/chadit/CairnOS/pkg/runner"
)

// LocalFnName is the registry name of the in-process function runner.
const LocalFnName = "local_fn"

// Func is one registered Go function callable from a workflow. The bridge for
// in-process logic: scoring, parsing, glue that needs no external service.
type Func func(ctx context.Context, task *runner.Task) (any, error)

// LocalFn calls a registered Go function by name. Functions are supplied at
// wiring time (not from config, which cannot carry code), so the instance
// holds its own table and no package state exists.
type LocalFn struct {
	funcs map[string]Func
}

// NewLocalFn builds the runner over a function table.
func NewLocalFn(funcs map[string]Func) *LocalFn {
	return &LocalFn{funcs: funcs}
}

// LocalFnFactory adapts a function table to the registry contract.
func LocalFnFactory(funcs map[string]Func) runner.Factory {
	return func(_ map[string]any) (runner.Runner, error) {
		return NewLocalFn(funcs), nil
	}
}

// Name implements runner.Runner.
func (*LocalFn) Name() string {
	return LocalFnName
}

// Validate implements runner.Runner: the fn param must name a registered
// function. The check runs even at load time because fn is a literal in
// practice; an unresolved reference in fn defers the check to launch.
func (l *LocalFn) Validate(task *runner.Task) error {
	_, err := l.functionName(task)

	return err
}

// Execute implements runner.Runner.
func (l *LocalFn) Execute(ctx context.Context, task *runner.Task) (runner.Result, error) {
	name, err := l.functionName(task)
	if err != nil {
		return runner.Result{}, err
	}

	// Validate lets an unresolved reference through for launch time, so a task
	// that still holds one here names no registered function.
	function, known := l.funcs[name]
	if !known {
		return runner.Result{}, &runner.Error{
			Class: runner.ClassPermanent, Code: LocalFnName + ".bad_fn",
			Message: fmt.Sprintf("fn must name a registered function, got %q", name),
		}
	}

	output, err := function(ctx, task)
	if err != nil {
		return runner.Result{}, fmt.Errorf("function %q: %w", name, err)
	}

	return runner.Result{Output: output}, nil
}

// functionName runs Validate's checks and returns the fn param they accepted,
// so Execute uses that name instead of checking the param a second time.
func (l *LocalFn) functionName(task *runner.Task) (string, error) {
	name, exists := task.Params["fn"]
	if !exists {
		return "", &runner.Error{
			Class: runner.ClassPermanent, Code: "local_fn.missing_fn",
			Message: "params must include fn",
		}
	}

	text, isString := name.(string)
	if !isString {
		return "", &runner.Error{
			Class: runner.ClassPermanent, Code: LocalFnName + ".bad_fn",
			Message: "fn must be a string",
		}
	}

	if !task.Resolved && strings.Contains(text, refOpen) {
		return text, nil
	}

	if _, known := l.funcs[text]; !known {
		return "", &runner.Error{
			Class: runner.ClassPermanent, Code: "local_fn.unknown",
			Message: fmt.Sprintf("no registered function %q", text),
		}
	}

	return text, nil
}
