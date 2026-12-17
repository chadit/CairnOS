package reliability_test

import (
	"context"
	"errors"
	"testing"

	"github.com/chadit/CairnOS/internal/reliability"
	"github.com/chadit/CairnOS/pkg/runner"
)

func TestFallbackReturnsFirstSuccess(t *testing.T) {
	t.Parallel()

	var tried []string

	result, err := reliability.Fallback(t.Context(), []string{"a", "b"},
		func(_ context.Context, provider string) (runner.Result, error) {
			tried = append(tried, provider)

			return runner.Result{Output: provider}, nil
		})
	if err != nil {
		t.Fatalf("Fallback: %v", err)
	}

	if result.Output != "a" {
		t.Errorf("output = %v, want a", result.Output)
	}

	if len(tried) != 1 || tried[0] != "a" {
		t.Errorf("tried = %v, want only the first provider", tried)
	}
}

func TestFallbackFallsThroughToNext(t *testing.T) {
	t.Parallel()

	var tried []string

	result, err := reliability.Fallback(t.Context(), []string{"a", "b", "c"},
		func(_ context.Context, provider string) (runner.Result, error) {
			tried = append(tried, provider)

			if provider == "a" {
				return runner.Result{}, errProviderA
			}

			return runner.Result{Output: provider}, nil
		})
	if err != nil {
		t.Fatalf("Fallback: %v", err)
	}

	if result.Output != "b" {
		t.Errorf("output = %v, want b (the first healthy provider)", result.Output)
	}

	if len(tried) != 2 {
		t.Errorf("tried = %v, want the loop to stop after b", tried)
	}
}

func TestFallbackJoinsErrorsAndPreservesClass(t *testing.T) {
	t.Parallel()

	const reauthProvider = "codex"

	// The primary needs re-auth and the fallback is down. The joined error must
	// still classify as re-auth so the engine holds the job once nothing served
	// it, the mixed-model and hold paths composing correctly.
	reauthErr := &runner.Error{Class: runner.ClassNeedsReauth, Code: "codex.needs_reauth", Message: "run: codex login"}

	_, err := reliability.Fallback(t.Context(), []string{reauthProvider, "qwen"},
		func(_ context.Context, provider string) (runner.Result, error) {
			if provider == reauthProvider {
				return runner.Result{}, reauthErr
			}

			return runner.Result{}, errFallbackDown
		})
	if err == nil {
		t.Fatal("want an error when every provider fails")
	}

	if !runner.IsReauth(err) {
		t.Errorf("joined error should still classify as re-auth, got %v", err)
	}
}

// errProviderA and errProviderB are what providers a and b fail with. Each
// names its provider, as the engine's errors do. errFallbackDown is the failing
// fallback behind a re-auth primary, and errUnreached is what a provider would
// return if Fallback called it on a canceled context.
var (
	errProviderA    = errors.New(`runner "a": down`)
	errProviderB    = errors.New(`runner "b": down`)
	errFallbackDown = errors.New("qwen is down")
	errUnreached    = errors.New("unreached")
)

// TestFallbackFailureNamesEachProviderOnce covers the error Fallback returns
// when every provider fails. A one-provider chain returns that provider's own
// error with no fallback framing. A longer chain joins every provider's error
// under one framing line and adds no label, because each error already names
// its provider.
func TestFallbackFailureNamesEachProviderOnce(t *testing.T) {
	t.Parallel()

	failures := map[string]error{"a": errProviderA, "b": errProviderB}

	cases := []struct {
		name      string
		want      string
		providers []string
	}{
		{name: "one provider", providers: []string{"a"}, want: `runner "a": down`},
		{name: "two providers", providers: []string{"a", "b"}, want: "all fallback providers failed: runner \"a\": down\nrunner \"b\": down"},
	}

	for _, tt := range cases {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			_, err := reliability.Fallback(t.Context(), tt.providers,
				func(_ context.Context, provider string) (runner.Result, error) {
					return runner.Result{}, failures[provider]
				})
			if !errors.Is(err, errProviderA) {
				t.Fatalf("errors.Is(%v, errProviderA) = false, want the first provider's error kept", err)
			}

			// The record text is the behavior here, which errors.Is cannot answer.
			if text := err.Error(); text != tt.want {
				t.Fatalf("error = %q, want %q", text, tt.want)
			}
		})
	}
}

func TestFallbackEmptyChainIsWiringError(t *testing.T) {
	t.Parallel()

	_, err := reliability.Fallback(t.Context(), nil,
		func(context.Context, string) (runner.Result, error) {
			t.Fatal("call must not run on an empty chain")

			return runner.Result{}, nil
		})
	if !errors.Is(err, reliability.ErrNoProviders) {
		t.Fatalf("err = %v, want ErrNoProviders", err)
	}
}

func TestFallbackStopsOnCanceledContext(t *testing.T) {
	t.Parallel()

	ctx, cancel := context.WithCancel(t.Context())
	cancel()

	var calls int

	_, err := reliability.Fallback(ctx, []string{"a", "b"},
		func(context.Context, string) (runner.Result, error) {
			calls++

			return runner.Result{}, errUnreached
		})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v, want context.Canceled", err)
	}

	if calls != 0 {
		t.Errorf("calls = %d, want 0 when ctx is already canceled", calls)
	}
}
