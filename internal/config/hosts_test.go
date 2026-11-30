package config_test

import (
	"errors"
	"strings"
	"testing"

	"github.com/chadit/CairnOS/internal/config"
	"github.com/chadit/CairnOS/internal/environ"
)

// hostName is the block every fixture declares, and cliClaude the tool inside
// it. Both are spelled the way a two-host deployment would spell them.
const (
	hostName  = "build_box"
	cliClaude = "claude"
	cliCursor = "cursor-agent"

	// hostToken is the env token hostName renders to, and dashedHostName the
	// spelling that renders to the same token. hostSSH is the ssh target the
	// parse fixture writes.
	hostToken      = "BUILD_BOX"
	dashedHostName = "build-box"
	hostSSH        = "build-box"

	// claudeBinary is the name a host keeps its claude build under, and
	// absoluteWrapper a wrapper path rooted at the filesystem.
	claudeBinary    = "claude-agent"
	absoluteWrapper = "/usr/local/bin/agent-env"

	// wantNameGrammarRefusal is the shared half of the name grammar guard's
	// message, asserted for a host here and for a source in sources_test.go.
	wantNameGrammarRefusal = "name must match"

	// wantDashRefusal is the shared half of the dash guard's message, asserted
	// here for a binary name and in sources_test.go for a repo and a ref.
	wantDashRefusal = "must not start with a dash"

	// wantSlashRefusal is the trailing-slash guard's message, asserted for an
	// absolute path, a doubled slash, and the home-prefixed form.
	wantSlashRefusal = "must not end with a slash"

	// wantPatternRefusal is the shared half of every grammar guard's message.
	wantPatternRefusal = "must match"
)

// hostTOML builds one [host.build_box] block from the lines a case wants,
// so each test states only the keys it is about.
func hostTOML(lines ...string) string {
	return "[host." + hostName + "]\n" + strings.Join(lines, "\n") + "\n"
}

func TestEnvTokenUpperCasesAndReplacesEverythingElse(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name string
		want string
	}{
		{name: hostName, want: hostToken},
		{name: dashedHostName, want: hostToken},
		{name: "box.example.com", want: "BOX_EXAMPLE_COM"},
		{name: cliCursor, want: "CURSOR_AGENT"},
		{name: "node2", want: "NODE2"},
	}

	for _, testCase := range cases {
		if got := config.EnvToken(testCase.name); got != testCase.want {
			t.Fatalf("EnvToken(%q) = %q, want %q", testCase.name, got, testCase.want)
		}
	}
}

func TestLoadHostParsesBlockAndDefaults(t *testing.T) {
	t.Parallel()

	toml := hostTOML(
		`type = "worker"`,
		`ssh  = "build-box"`,
	) + "\n[host." + hostName + ".harness." + cliClaude + "]\n" +
		"name = \"claude-agent\"\n" +
		"\n[host." + hostName + ".harness.cursor-agent]\n" +
		"provider = \"cursor\"\n"

	cfg, err := config.LoadWith(writeConfig(t, toml), environ.Map(nil))
	if err != nil {
		t.Fatalf("load: %v", err)
	}

	host, ok := cfg.Hosts[hostName]
	if !ok {
		t.Fatalf("host %s missing from parsed config", hostName)
	}

	if host.Type != config.HostTypeWorker || host.SSH != hostSSH {
		t.Fatalf("host = %+v, want the worker type and the ssh alias", host)
	}

	// claude names a binary, so only the path falls back to the default.
	claude := host.Harnesses[cliClaude]
	if claude.Path != config.DefaultHarnessPath || claude.Name != claudeBinary {
		t.Fatalf("claude = %+v, want the default path and the configured name", claude)
	}

	// cursor-agent names neither, so the key itself is the binary name.
	cursor := host.Harnesses[cliCursor]
	if cursor.Path != config.DefaultHarnessPath || cursor.Name != cliCursor || cursor.Provider != "cursor" {
		t.Fatalf("cursor-agent = %+v, want both defaults and the provider label", cursor)
	}
}

// TestLoadHostAcceptsAnEmptyToolBlock covers the shape the docs show for a tool
// installed under its own name in the default directory.
func TestLoadHostAcceptsAnEmptyToolBlock(t *testing.T) {
	t.Parallel()

	toml := hostTOML(`type = "agent"`) +
		"\n[host." + hostName + ".harness.copilot]\n"

	cfg, err := config.LoadWith(writeConfig(t, toml), environ.Map(nil))
	if err != nil {
		t.Fatalf("load: %v", err)
	}

	got := cfg.Hosts[hostName].Harnesses["copilot"]
	if got.Path != config.DefaultHarnessPath || got.Name != "copilot" {
		t.Fatalf("copilot = %+v, want both defaults filled in", got)
	}
}

func TestLoadHostRejectsBadBlocks(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name string
		toml string
		want string
	}{
		{
			name: "unknown host key",
			toml: hostTOML(`type = "worker"`, `region = "us-east"`),
			want: `host.build_box has unknown key "region"`,
		},
		{
			name: "unknown tool key",
			toml: hostTOML(`type = "worker"`) +
				"\n[host." + hostName + ".harness." + cliClaude + "]\nbin = \"claude\"\n",
			want: `host.build_box.harness.claude has unknown key "bin"`,
		},
		{
			name: "non-string host value",
			toml: hostTOML(`type = 7`),
			want: "host.build_box.type must be a string",
		},
		{
			name: "non-string tool value",
			toml: hostTOML(`type = "worker"`) +
				"\n[host." + hostName + ".harness." + cliClaude + "]\nname = 7\n",
			want: "host.build_box.harness.claude.name must be a string",
		},
		{
			name: "scalar where the tool table belongs",
			toml: hostTOML(`type = "worker"`, `harness = "claude"`),
			want: "host.build_box.harness must be a table",
		},
		{
			name: "scalar where one tool block belongs",
			toml: hostTOML(`type = "worker"`) +
				"\n[host." + hostName + ".harness]\n" + cliClaude + " = \"yes\"\n",
			want: "host.build_box.harness.claude must be a table",
		},
		{
			name: "unknown type",
			toml: hostTOML(`type = "builder"`),
			want: `host.build_box.type "builder" is not worker or agent`,
		},
		{
			name: "missing type",
			toml: hostTOML(`ssh = "build-box"`),
			want: "is not worker or agent",
		},
		{
			name: "host name outside the grammar",
			toml: "[host.\"_leading\"]\ntype = \"worker\"\n",
			want: wantNameGrammarRefusal,
		},
		{
			name: "tool key outside the grammar",
			toml: hostTOML(`type = "worker"`) +
				"\n[host." + hostName + ".harness.Claude]\n",
			want: "host.build_box.harness.Claude name must match",
		},
		{
			name: "relative path",
			toml: hostTOML(`type = "worker"`) +
				"\n[host." + hostName + ".harness." + cliClaude + "]\npath = \"bin\"\n",
			want: "must be absolute or start with",
		},
		{
			name: "blank path",
			toml: hostTOML(`type = "worker"`) +
				"\n[host." + hostName + ".harness." + cliClaude + "]\npath = \"  \"\n",
			want: "host.build_box.harness.claude.path must be set",
		},
		{
			name: "blank name",
			toml: hostTOML(`type = "worker"`) +
				"\n[host." + hostName + ".harness." + cliClaude + "]\nname = \"  \"\n",
			want: "host.build_box.harness.claude.name must be set",
		},
		{
			name: "path ending in a slash",
			toml: hostTOML(`type = "worker"`) +
				"\n[host." + hostName + ".harness." + cliClaude + "]\npath = \"/opt/bin/\"\n",
			want: wantSlashRefusal,
		},
		{
			name: "path ending in a doubled slash",
			toml: hostTOML(`type = "worker"`) +
				"\n[host." + hostName + ".harness." + cliClaude + "]\npath = \"/opt/bin//\"\n",
			want: wantSlashRefusal,
		},
		{
			name: "home path ending in a doubled slash",
			toml: hostTOML(`type = "worker"`) +
				"\n[host." + hostName + ".harness." + cliClaude + "]\npath = \"~//\"\n",
			want: wantSlashRefusal,
		},
		{
			name: "ssh alias carrying a shell metacharacter",
			toml: hostTOML(`type = "worker"`, `ssh  = "build-box; rm -rf /"`),
			want: "host.build_box.ssh",
		},
		{
			name: "ssh alias with a space",
			toml: hostTOML(`type = "worker"`, `ssh  = "build box"`),
			want: wantPatternRefusal,
		},
		{
			name: "name carrying a directory",
			toml: hostTOML(`type = "worker"`) +
				"\n[host." + hostName + ".harness." + cliClaude + "]\nname = \"bin/claude\"\n",
			want: "must be one path element",
		},
		{
			name: "name that reads as a flag",
			toml: hostTOML(`type = "worker"`) +
				"\n[host." + hostName + ".harness." + cliClaude + "]\nname = \"-rf\"\n",
			want: wantDashRefusal,
		},
		{
			name: "two hosts rendering one variable",
			toml: hostTOML(`type = "worker"`) +
				"\n[host.\"build-box\"]\ntype = \"agent\"\n",
			want: "both render as CAIRNOS_HOST_BUILD_BOX",
		},
		{
			name: "two tools rendering one variable",
			toml: hostTOML(`type = "worker"`) +
				"\n[host." + hostName + ".harness.cursor-agent]\n" +
				"\n[host." + hostName + ".harness.cursor_agent]\n",
			want: "both render as _HARNESS_CURSOR_AGENT",
		},
	}

	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()

			_, err := config.LoadWith(writeConfig(t, testCase.toml), environ.Map(nil))
			if !errors.Is(err, config.ErrInvalidConfig) {
				t.Fatalf("load error = %v, want one wrapping ErrInvalidConfig", err)
			}

			message := err.Error()
			if !strings.Contains(message, testCase.want) {
				t.Fatalf("load error %q does not mention %q", message, testCase.want)
			}
		})
	}
}

// TestLoadHostTrimsToolValues proves validation and the rendered environment
// judge the same text. A name with a stray space would otherwise clear the
// blank check here and produce a path no host can launch.
func TestLoadHostTrimsToolValues(t *testing.T) {
	t.Parallel()

	toml := hostTOML(`type = "worker"`) +
		"\n[host." + hostName + ".harness." + cliClaude + "]\n" +
		"path = \"  /opt/bin  \"\n" +
		"name = \"  claude-agent  \"\n"

	cfg, err := config.LoadWith(writeConfig(t, toml), environ.Map(nil))
	if err != nil {
		t.Fatalf("load: %v", err)
	}

	got := cfg.Hosts[hostName].Harnesses[cliClaude]
	if got.Path != "/opt/bin" || got.Name != claudeBinary {
		t.Fatalf("tool = %+v, want both values trimmed", got)
	}
}

// TestLoadHostAcceptsAHostWithNoTools covers the shape an operator writes for a
// machine that is only an ssh target: the block loads, and the renderer leaves
// the tool index out entirely.
func TestLoadHostAcceptsAHostWithNoTools(t *testing.T) {
	t.Parallel()

	cfg, err := config.LoadWith(writeConfig(t, hostTOML(`type = "agent"`, `ssh  = "build-box.example.com"`)), environ.Map(nil))
	if err != nil {
		t.Fatalf("load: %v", err)
	}

	host := cfg.Hosts[hostName]
	if host.SSH != "build-box.example.com" {
		t.Fatalf("ssh = %q, want the dotted alias accepted", host.SSH)
	}

	if len(host.Harnesses) != 0 {
		t.Fatalf("harnesses = %+v, want none", host.Harnesses)
	}
}

// TestLoadWithoutHostsLeavesAnEmptyTable proves the absent case stays usable:
// wiring renders nothing rather than having to guard a nil map.
func TestLoadWithoutHostsLeavesAnEmptyTable(t *testing.T) {
	t.Parallel()

	cfg, err := config.LoadWith(writeConfig(t, "[telemetry]\nenabled = false\n"), environ.Map(nil))
	if err != nil {
		t.Fatalf("load: %v", err)
	}

	if len(cfg.Hosts) != 0 {
		t.Fatalf("hosts = %+v, want an empty table", cfg.Hosts)
	}
}

func TestLoadHostAcceptsAWrapper(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name string
		path string
	}{
		{name: "an absolute path", path: absoluteWrapper},
		{name: "a home-prefixed path", path: "~/.local/bin/agent-env"},
	}

	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()

			toml := hostTOML(`type = "worker"`, `ssh = "build-box"`, `wrapper = "`+testCase.path+`"`)

			cfg, err := config.LoadWith(writeConfig(t, toml), environ.Map(nil))
			if err != nil {
				t.Fatalf("load: %v", err)
			}

			if got := cfg.Hosts[hostName].Wrapper; got != testCase.path {
				t.Fatalf("wrapper = %q, want %q", got, testCase.path)
			}
		})
	}
}

func TestLoadHostRefusesAnUnusableWrapper(t *testing.T) {
	t.Parallel()

	cases := []struct {
		want error
		name string
		path string
	}{
		{name: "a relative path", path: "agent-env", want: config.ErrHostPathRelative},
		{name: "a trailing slash", path: "/usr/local/bin/", want: config.ErrHostPathTrailingSlash},
		{name: "a shell metacharacter", path: "/usr/local/bin/agent-env;id", want: config.ErrHostPathPattern},
		{name: "a space", path: "/usr/local/agent env", want: config.ErrHostPathPattern},
	}

	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()

			toml := hostTOML(`type = "worker"`, `wrapper = "`+testCase.path+`"`)

			_, err := config.LoadWith(writeConfig(t, toml), environ.Map(nil))
			if !errors.Is(err, config.ErrInvalidConfig) {
				t.Fatalf("load(%q) = %v, want an invalid config error", testCase.path, err)
			}

			if !errors.Is(err, testCase.want) {
				t.Fatalf("error = %v, want %v", err, testCase.want)
			}
		})
	}
}

func TestLoadHostWithoutAWrapperLeavesItEmpty(t *testing.T) {
	t.Parallel()

	cfg, err := config.LoadWith(writeConfig(t, hostTOML(`type = "worker"`)), environ.Map(nil))
	if err != nil {
		t.Fatalf("load: %v", err)
	}

	if got := cfg.Hosts[hostName].Wrapper; got != "" {
		t.Fatalf("wrapper = %q, want it empty", got)
	}
}

// TestLoadHostWrapperAbsolutenessIsPOSIX pins the rule that matters for a value
// only the remote host ever resolves: a slash-rooted path is absolute wherever
// the config was parsed, including a Windows build where filepath.IsAbs would
// say otherwise.
func TestLoadHostWrapperAbsolutenessIsPOSIX(t *testing.T) {
	t.Parallel()

	toml := hostTOML(`type = "worker"`, `wrapper = "`+absoluteWrapper+`"`)

	cfg, err := config.LoadWith(writeConfig(t, toml), environ.Map(nil))
	if err != nil {
		t.Fatalf("load: %v", err)
	}

	if got := cfg.Hosts[hostName].Wrapper; got != absoluteWrapper {
		t.Fatalf("wrapper = %q, want the slash-rooted path accepted", got)
	}
}
