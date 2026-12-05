package cli

import (
	"errors"
	"fmt"
	"maps"
	"path/filepath"
	"slices"
	"strings"

	"github.com/chadit/CairnOS/internal/config"
	"github.com/chadit/CairnOS/internal/engine"
	"github.com/chadit/CairnOS/internal/environ"
	"github.com/chadit/CairnOS/internal/runner/builtins"
	"github.com/chadit/CairnOS/internal/workflow"
	"github.com/chadit/CairnOS/pkg/runner"
)

// checkGatedExec runs the exec gate over every action whose fallback chain
// reaches exec, so registering refuses what every fire would. Only exec is
// built, since the others need secrets and plugins. The string warns of an
// unfinished check, such as a git read that fails for this user but may work
// for serve's, and the add goes ahead.
func checkGatedExec(cfg *config.Config, dirFlag string, lookup environ.Lookup, flow *workflow.Workflow) (string, error) {
	home, err := resolveDir(dirFlag, lookup)
	if err != nil {
		return "", fmt.Errorf("resolve the CairnOS home: %w", err)
	}

	trust := execTrust(cfg.Sources, []string{filepath.Join(home, workflowsDirName)})

	gate, err := builtins.ExecFactoryWithHostEnv(nil, nil, trust)(cfg.Runners[builtins.ExecName])
	if err != nil {
		return "", fmt.Errorf("build the exec runner: %w", err)
	}

	var unfinished []string

	for _, name := range slices.Sorted(maps.Keys(flow.Actions)) {
		action := flow.Actions[name]
		if action.Kind != workflow.KindTask || !slices.Contains(engine.FallbackChain(action, cfg.Engine.Fallback), builtins.ExecName) {
			continue
		}

		answer := gate.Validate(&runner.Task{ActionName: name, Definition: action.Definition, Params: action.Params})
		denial, classified := errors.AsType[*runner.Error](answer)

		switch {
		case answer == nil:
		case classified && denial.Class == runner.ClassPermanent && (action.Runner == builtins.ExecName || denial.Code == builtins.CodeExecDenied):
			return "", fmt.Errorf("action %q: %w", name, answer)
		case classified && denial.Class == runner.ClassPermanent:
			// A params problem on a fallback only shows if the fallback runs,
			// and serve does not refuse the workflow for it at load either.
		default:
			unfinished = append(unfinished, fmt.Sprintf("action %q: %v", name, answer))
		}
	}

	if len(unfinished) == 0 {
		return "", nil
	}

	return "the exec gate could not finish its check, so serve decides when the action runs: " + strings.Join(unfinished, "; "), nil
}
