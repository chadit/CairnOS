package builtins_test

import (
	"errors"
	"slices"
	"testing"

	"github.com/chadit/CairnOS/internal/environ"
	"github.com/chadit/CairnOS/internal/runner/builtins"
	"github.com/chadit/CairnOS/pkg/runner"
)

// TestPhase1aFactoriesBuildWithEmptyConfig mirrors the CLI wiring: every
// built-in runner factory, the CLI runners included, must register and build
// with no config block at all, because the registry constructs all built-ins
// at startup whether or not the operator configured them.
func TestPhase1aFactoriesBuildWithEmptyConfig(t *testing.T) {
	t.Parallel()

	registry := runner.NewRegistry()

	for name, tool := range builtins.CLIDefaults() {
		if err := registry.Register(name, builtins.CLIFactory(name, tool, builtins.CLIEnv{})); err != nil {
			t.Fatalf("register %s: %v", name, err)
		}
	}

	factories := map[string]runner.Factory{
		builtins.EmailName:         builtins.EmailFactory(environ.Map(nil)),
		builtins.WebhookName:       builtins.WebhookFactory(),
		builtins.CodeName:          builtins.CodeFactory(),
		builtins.LanguageRulesName: builtins.LanguageRulesFactory(),
		builtins.OpenAIName:        builtins.OpenAIFactoryFor(builtins.OpenAIName, environ.Map(nil), nil),
		builtins.AnthropicName:     builtins.AnthropicFactoryFor(builtins.AnthropicName, environ.Map(nil), nil),
		builtins.GitHubName:        builtins.GitHubFactory(environ.Map(nil)),
		builtins.MCPClientName:     builtins.MCPClientFactoryWithCredentials(nil, nil),
		builtins.SandboxExecName:   builtins.SandboxExecFactory(),
		builtins.ExecName:          builtins.ExecFactoryWithHostEnv(nil, nil, builtins.ExecTrust{}),
		builtins.UsageName:         builtins.UsageFactory(builtins.UsageOptions{}),
	}

	for name, factory := range factories {
		if err := registry.Register(name, factory); err != nil {
			t.Fatalf("register %s: %v", name, err)
		}
	}

	if err := registry.BuildAll(nil); err != nil {
		t.Fatalf("build all with empty config: %v", err)
	}

	wantNames := []string{
		builtins.AnthropicName,
		builtins.AntigravityName,
		builtins.CodeName,
		builtins.CodexName,
		builtins.EmailName,
		builtins.ExecName,
		builtins.GitHubName,
		builtins.LanguageRulesName,
		builtins.MCPClientName,
		builtins.OMPName,
		builtins.OpenAIName,
		builtins.QwenName,
		builtins.SandboxExecName,
		builtins.UsageName,
		builtins.WebhookName,
	}

	for _, name := range wantNames {
		instance, exists := registry.Get(name)
		if !exists {
			t.Fatalf("runner %s not built", name)
		}

		if instance.Name() != name {
			t.Fatalf("runner %s reports name %s", name, instance.Name())
		}
	}
}

// TestExecBuildsFromItsConfigBlock covers the other half of the registration
// contract: a [runner.exec] block reaches the factory through BuildAll and the
// built instance shows up under its own name.
func TestExecBuildsFromItsConfigBlock(t *testing.T) {
	t.Parallel()

	registry := runner.NewRegistry()

	if err := registry.Register(builtins.ExecName, builtins.ExecFactoryWithHostEnv(nil, nil, builtins.ExecTrust{})); err != nil {
		t.Fatalf("register %s: %v", builtins.ExecName, err)
	}

	cfgs := map[string]map[string]any{
		builtins.ExecName: {
			cfgAllow:   []any{actionReconcile},
			cfgTimeout: int64(540),
		},
	}

	if err := registry.BuildAll(cfgs); err != nil {
		t.Fatalf("build all with an exec block: %v", err)
	}

	if names := registry.List(); !slices.Contains(names, builtins.ExecName) {
		t.Fatalf("list = %v, want it to contain %q", names, builtins.ExecName)
	}

	instance, exists := registry.Get(builtins.ExecName)
	if !exists {
		t.Fatalf("runner %s not built", builtins.ExecName)
	}

	task := execTask(map[string]any{cmdKey: binTrue})
	if err := instance.Validate(task); err != nil {
		t.Fatalf("configured runner refused its allowed action: %v", err)
	}
}

// TestFactoriesReturnNilRunnerOnAFailedBuild covers each factory whose
// constructor can fail, with a config that constructor rejects. The registry
// gets the config error and a runner.Runner that is nil, not a non-nil
// interface around a nil pointer that would pass a nil check and panic on
// first use.
func TestFactoriesReturnNilRunnerOnAFailedBuild(t *testing.T) {
	t.Parallel()

	// notAString is a value of the wrong type for a string key, which each
	// constructor's config decoding rejects.
	const notAString = int64(1)

	cases := []struct {
		factory runner.Factory
		cfg     map[string]any
		name    string
	}{
		{name: builtins.EmailName, factory: builtins.EmailFactory(environ.Map(nil)), cfg: map[string]any{hostKey: notAString}},
		{name: builtins.GitHubName, factory: builtins.GitHubFactory(environ.Map(nil)), cfg: map[string]any{baseURLKey: notAString}},
		{name: builtins.HTTPName, factory: builtins.HTTPFactoryWithCredentials(nil), cfg: map[string]any{baseURLKey: notAString}},
		{name: builtins.UsageName, factory: builtins.UsageFactory(builtins.UsageOptions{}), cfg: map[string]any{usageTimeoutKey: notAnInteger}},
		{
			name:    builtins.OpenAIName,
			factory: builtins.OpenAIFactoryFor(builtins.OpenAIName, environ.Map(nil), nil),
			cfg:     map[string]any{modelKey: notAString},
		},
		{
			name:    builtins.AnthropicName,
			factory: builtins.AnthropicFactoryFor(builtins.AnthropicName, environ.Map(nil), nil),
			cfg:     map[string]any{modelKey: notAString},
		},
	}

	for _, tt := range cases {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			built, err := tt.factory(tt.cfg)
			if !errors.Is(err, builtins.ErrConfigValue) {
				t.Fatalf("error = %v, want ErrConfigValue", err)
			}

			if built != nil {
				t.Fatalf("runner = %#v, want nil beside the build error", built)
			}
		})
	}
}
