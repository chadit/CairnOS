package builtins_test

import (
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/chadit/CairnOS/internal/environ"
	"github.com/chadit/CairnOS/internal/runner/builtins"
	"github.com/chadit/CairnOS/pkg/runner"
)

// The block name a second vendor's endpoint would be configured under, and the
// two keys involved.
const (
	namedBlock    = "zai"
	namedKeyEnv   = "CAIRNOS_RUNNER_ZAI_API_KEY"
	namedKeyValue = "key-for-the-named-block"
	typeKeyValue  = "key-for-the-type"
)

// askTask is the one task every case validates: resolved, with the prompt the
// runners require, so the only thing left to fail on is the API key.
func askTask() *runner.Task {
	return &runner.Task{
		RunID:      "01ARZ3NDEKTSV4RRFFQ69G5FAV",
		ActionName: "ask",
		Params:     map[string]any{"prompt": "hello"},
		Resolved:   true,
	}
}

// remoteConfig points a runner at an endpoint somebody else operates, which is
// what makes the key required at all.
func remoteConfig() map[string]any {
	return map[string]any{modelKey: testModel, baseURLKey: "https://api.z.ai/v1"}
}

// validateNamed builds one named runner of each type over lookup and validates
// a task, returning what Validate returned.
func validateNamed(t *testing.T, kind string, lookup environ.Lookup) error {
	t.Helper()

	task := askTask()
	client := &http.Client{Timeout: time.Second}

	if kind == builtins.AnthropicName {
		llm, err := builtins.NewAnthropicFor(namedBlock, remoteConfig(), client, lookup)
		if err != nil {
			t.Fatalf("new anthropic: %v", err)
		}

		return llm.Validate(task)
	}

	llm, err := builtins.NewOpenAIFor(namedBlock, remoteConfig(), client, lookup)
	if err != nil {
		t.Fatalf("new openai: %v", err)
	}

	return llm.Validate(task)
}

// TestNamedRunnerReadsItsOwnKey covers the first branch of the resolution
// order: a block with a name of its own carries its own credential, so two
// blocks of one type can point at two vendors.
func TestNamedRunnerReadsItsOwnKey(t *testing.T) {
	t.Parallel()

	for _, kind := range []string{builtins.OpenAIName, builtins.AnthropicName} {
		t.Run(kind, func(t *testing.T) {
			t.Parallel()

			lookup := keyEnv(namedKeyEnv, namedKeyValue)

			if err := validateNamed(t, kind, lookup); err != nil {
				t.Fatalf("validate: %v", err)
			}
		})
	}
}

// TestNamedRunnerFallsBackToTheTypeKey covers the second branch: a host that
// only ever set the per-type variable keeps working after a block gains a name.
func TestNamedRunnerFallsBackToTheTypeKey(t *testing.T) {
	t.Parallel()

	cases := []struct {
		kind   string
		keyEnv string
	}{
		{kind: builtins.OpenAIName, keyEnv: builtins.OpenAIKeyEnv},
		{kind: builtins.AnthropicName, keyEnv: builtins.AnthropicKeyEnv},
	}

	for _, testCase := range cases {
		t.Run(testCase.kind, func(t *testing.T) {
			t.Parallel()

			lookup := keyEnv(testCase.keyEnv, typeKeyValue)

			if err := validateNamed(t, testCase.kind, lookup); err != nil {
				t.Fatalf("validate: %v", err)
			}
		})
	}
}

// TestNamedRunnerNamesBothKeysWhenNeitherIsSet is what an operator reads when
// the run stops. Naming only one of the two would send them to set a variable
// they may not have meant to use.
func TestNamedRunnerNamesBothKeysWhenNeitherIsSet(t *testing.T) {
	t.Parallel()

	cases := []struct {
		kind   string
		keyEnv string
	}{
		{kind: builtins.OpenAIName, keyEnv: builtins.OpenAIKeyEnv},
		{kind: builtins.AnthropicName, keyEnv: builtins.AnthropicKeyEnv},
	}

	for _, testCase := range cases {
		t.Run(testCase.kind, func(t *testing.T) {
			t.Parallel()

			err := validateNamed(t, testCase.kind, environ.Map(nil))
			if err == nil {
				t.Fatal("validate accepted a remote endpoint with no key set")
			}

			message := classifiedError(t, err).Message

			for _, want := range []string{namedKeyEnv, testCase.keyEnv} {
				if !strings.Contains(message, want) {
					t.Fatalf("the error does not name %s: %v", want, err)
				}
			}
		})
	}
}

// TestLocalNamedRunnerNeedsNoKey keeps the local-model path working: a server
// on this side of the network wants no credential, and the name a block carries
// does not change that.
func TestLocalNamedRunnerNeedsNoKey(t *testing.T) {
	t.Parallel()

	llm, err := builtins.NewOpenAIFor("local", map[string]any{
		modelKey:   testModel,
		baseURLKey: "http://127.0.0.1:8089/v1",
	}, &http.Client{Timeout: time.Second}, environ.Map(nil))
	if err != nil {
		t.Fatalf("new openai: %v", err)
	}

	if validateErr := llm.Validate(askTask()); validateErr != nil {
		t.Fatalf("validate: %v", validateErr)
	}
}

// TestTypeNamedRunnerNamesOneKey covers the most common setup: a plain
// [runner.openai] block with no key. Both rules produce one variable, so the
// message says "the" and not "one of the", which would read as a list with one
// thing in it.
func TestTypeNamedRunnerNamesOneKey(t *testing.T) {
	t.Parallel()

	cases := []struct {
		kind   string
		keyEnv string
	}{
		{kind: builtins.OpenAIName, keyEnv: builtins.OpenAIKeyEnv},
		{kind: builtins.AnthropicName, keyEnv: builtins.AnthropicKeyEnv},
	}

	for _, testCase := range cases {
		t.Run(testCase.kind, func(t *testing.T) {
			t.Parallel()

			err := validateTypeNamed(t, testCase.kind, environ.Map(nil))
			if err == nil {
				t.Fatal("validate accepted a remote endpoint with no key set")
			}

			want := "set the " + testCase.keyEnv + " environment variable"
			if message := classifiedError(t, err).Message; message != want {
				t.Fatalf("message = %q, want %q", message, want)
			}
		})
	}
}

// validateTypeNamed builds the runner the way a block named after its type is
// built, which is what collapses the key list to one name.
func validateTypeNamed(t *testing.T, kind string, lookup environ.Lookup) error {
	t.Helper()

	task := askTask()
	client := &http.Client{Timeout: time.Second}

	if kind == builtins.AnthropicName {
		llm, err := builtins.NewAnthropicFor(builtins.AnthropicName, remoteConfig(), client, lookup)
		if err != nil {
			t.Fatalf("new anthropic: %v", err)
		}

		return llm.Validate(task)
	}

	llm, err := builtins.NewOpenAIFor(builtins.OpenAIName, remoteConfig(), client, lookup)
	if err != nil {
		t.Fatalf("new openai: %v", err)
	}

	return llm.Validate(task)
}
