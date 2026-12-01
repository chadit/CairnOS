package reliability

import (
	"context"
	"errors"
	"fmt"

	"github.com/chadit/CairnOS/pkg/runner"
)

// Fallback tries providers in order and returns the first success, so one
// provider's outage does not fail an action another can serve. It adds no
// label, because call's errors name the provider. When all fail, a lone
// provider's error returns as is, and several join with the first classified
// failure winning, so a primary needing re-auth still holds the job.
func Fallback(ctx context.Context, providers []string, call func(context.Context, string) (runner.Result, error)) (runner.Result, error) {
	if len(providers) == 0 {
		return runner.Result{}, ErrNoProviders
	}

	var (
		lastResult runner.Result
		errs       []error
	)

	for _, provider := range providers {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return lastResult, fmt.Errorf("fallback canceled: %w", ctxErr)
		}

		result, err := call(ctx, provider)
		if err == nil {
			return result, nil
		}

		lastResult = result

		errs = append(errs, err)
	}

	if len(errs) == 1 {
		return lastResult, errs[0]
	}

	return lastResult, fmt.Errorf("all fallback providers failed: %w", errors.Join(errs...))
}
