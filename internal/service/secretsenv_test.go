package service_test

import (
	"errors"
	"strings"
	"testing"

	"github.com/chadit/CairnOS/internal/service"
)

// The two environment files every mode loads: the hand-written one and the file
// `cairnos secrets pull` generates.
const (
	userEnvFile     = "/home/operator/.cairnos/env"
	userSecretsFile = "/home/operator/.cairnos/secrets.env"
)

// TestSystemdUserUnitLoadsBothEnvironmentFiles covers a systemd user-unit
// install, where both files live under the operator's home. The generated file
// is a second EnvironmentFile rather than being merged into the first, so a
// pull can replace it whole without touching an operator's own lines.
func TestSystemdUserUnitLoadsBothEnvironmentFiles(t *testing.T) {
	t.Parallel()

	plan, err := service.PlanSetup(linuxHost(), userOptions())
	if err != nil {
		t.Fatalf("PlanSetup: %v", err)
	}

	unit := planFile(t, &plan, userUnitPath)

	for _, want := range []string{
		"EnvironmentFile=-" + userEnvFile,
		"EnvironmentFile=-" + userSecretsFile,
	} {
		if !strings.Contains(unit.Content, want) {
			t.Fatalf("unit missing %q:\n%s", want, unit.Content)
		}
	}

	// Order decides which file wins a duplicate key, and the generated one has to
	// be able to override a stale hand-written line.
	if strings.Index(unit.Content, userEnvFile) > strings.Index(unit.Content, userSecretsFile) {
		t.Fatalf("the generated file must come second:\n%s", unit.Content)
	}
}

// TestSystemdSystemUnitLoadsBothEnvironmentFiles is the same guarantee for a
// root install, where both files live under /etc.
func TestSystemdSystemUnitLoadsBothEnvironmentFiles(t *testing.T) {
	t.Parallel()

	host := linuxHost()
	host.EUID = 0

	plan, err := service.PlanSetup(host, service.Options{
		Home: service.SystemHome, Binary: testBinary, System: true,
	})
	if err != nil {
		t.Fatalf("PlanSetup: %v", err)
	}

	unit := planFile(t, &plan, systemUnitPath)

	for _, want := range []string{
		"EnvironmentFile=-/etc/cairnos/env",
		"EnvironmentFile=-/etc/cairnos/secrets.env",
	} {
		if !strings.Contains(unit.Content, want) {
			t.Fatalf("unit missing %q:\n%s", want, unit.Content)
		}
	}
}

// TestLaunchdPreambleSourcesBothEnvironmentFiles is the same guarantee on macOS.
// launchd has no EnvironmentFile, so the preamble has to guard each source the
// way systemd's dash does, or a host without a vault fails to start.
func TestLaunchdPreambleSourcesBothEnvironmentFiles(t *testing.T) {
	t.Parallel()

	plan, err := service.PlanSetup(darwinHost(), service.Options{
		Home: darwinDataHome, Binary: testBinary,
	})
	if err != nil {
		t.Fatalf("PlanSetup: %v", err)
	}

	plist := planFile(t, &plan, "/Users/operator/Library/LaunchAgents/dev.cairnos.serve.plist")

	for _, want := range []string{
		"[ -f '/Users/operator/.cairnos/env' ] &amp;&amp; . '/Users/operator/.cairnos/env'",
		"[ -f '/Users/operator/.cairnos/secrets.env' ] &amp;&amp; . '/Users/operator/.cairnos/secrets.env'",
	} {
		if !strings.Contains(plist.Content, want) {
			t.Fatalf("plist missing %q:\n%s", want, plist.Content)
		}
	}
}

// TestSetupDoesNotScaffoldTheGeneratedFile keeps the two files' ownership clear:
// setup seeds the hand-written one and leaves the other to `secrets pull`, so an
// empty placeholder never shadows a value the unit expects.
func TestSetupDoesNotScaffoldTheGeneratedFile(t *testing.T) {
	t.Parallel()

	plan, err := service.PlanSetup(linuxHost(), userOptions())
	if err != nil {
		t.Fatalf("PlanSetup: %v", err)
	}

	for _, file := range plan.Files {
		if file.Path == userSecretsFile {
			t.Fatalf("setup scaffolds %s; the pull owns that file", userSecretsFile)
		}
	}
}

// TestSystemdUnitsLoadTheConfiguredSecretsFile covers an env_file the pull
// writes somewhere other than the default. The unit has to load that file in
// the default's place, or the service starts without the values the pull wrote.
func TestSystemdUnitsLoadTheConfiguredSecretsFile(t *testing.T) {
	t.Parallel()

	const configured = "/srv/vault/cairnos.env"

	systemHost := linuxHost()
	systemHost.EUID = 0

	for _, testCase := range []struct {
		host        *service.Host
		name        string
		unitPath    string
		envFile     string
		defaultFile string
		opts        service.Options
	}{
		{
			name: "user unit", host: linuxHost(), unitPath: userUnitPath,
			envFile: userEnvFile, defaultFile: userSecretsFile,
			opts: service.Options{Home: linuxDataHome, Binary: testBinary, SecretsFile: configured},
		},
		{
			name: "system unit", host: systemHost, unitPath: systemUnitPath,
			envFile: "/etc/cairnos/env", defaultFile: "/etc/cairnos/secrets.env",
			opts: service.Options{
				Home: service.SystemHome, Binary: testBinary, System: true, SecretsFile: configured,
			},
		},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()

			plan, err := service.PlanSetup(testCase.host, testCase.opts)
			if err != nil {
				t.Fatalf("PlanSetup: %v", err)
			}

			unit := planFile(t, &plan, testCase.unitPath).Content

			want := "EnvironmentFile=-" + testCase.envFile + "\nEnvironmentFile=-" + configured + "\n"
			if !strings.Contains(unit, want) {
				t.Fatalf("unit does not load %s second:\n%s", configured, unit)
			}

			if strings.Contains(unit, testCase.defaultFile) {
				t.Fatalf("unit still loads the default %s:\n%s", testCase.defaultFile, unit)
			}

			requireNotice(t, &plan, "generated env file: "+configured)
		})
	}
}

// TestLaunchdPreambleSourcesTheConfiguredSecretsFile is the same guarantee on
// macOS, with a path the shell has to receive as one word.
func TestLaunchdPreambleSourcesTheConfiguredSecretsFile(t *testing.T) {
	t.Parallel()

	plan, err := service.PlanSetup(darwinHost(), service.Options{
		Home: darwinDataHome, Binary: testBinary, SecretsFile: "/Users/operator/My Vault/it's.env",
	})
	if err != nil {
		t.Fatalf("PlanSetup: %v", err)
	}

	plist := planFile(t, &plan, "/Users/operator/Library/LaunchAgents/dev.cairnos.serve.plist").Content

	const quoted = `'/Users/operator/My Vault/it'\''s.env'`

	if !strings.Contains(plist, "[ -f "+quoted+" ] &amp;&amp; . "+quoted) {
		t.Fatalf("plist does not source the configured file:\n%s", plist)
	}

	if strings.Contains(plist, "/Users/operator/.cairnos/secrets.env") {
		t.Fatalf("plist still sources the default file:\n%s", plist)
	}
}

// TestLaunchdSetupNamesTheGeneratedFile gives macOS the notice systemd already
// prints, so an operator on either platform learns where pulled values load from.
func TestLaunchdSetupNamesTheGeneratedFile(t *testing.T) {
	t.Parallel()

	plan, err := service.PlanSetup(darwinHost(), service.Options{Home: darwinDataHome, Binary: testBinary})
	if err != nil {
		t.Fatalf("PlanSetup: %v", err)
	}

	requireNotice(t, &plan, "generated env file: /Users/operator/.cairnos/secrets.env")
}

// TestSystemdUnitKeepsEveryPathWhole covers how systemd reads unit paths: an
// EnvironmentFile= value is one path with % and glob characters escaped, and an
// ExecStart= item is unquoted with C-style escapes, then expanded, so \ and "
// are escaped and % and $ doubled, leaving the files and command setup chose.
func TestSystemdUnitKeepsEveryPathWhole(t *testing.T) {
	t.Parallel()

	const (
		home   = `/home/operator/My Vault/50%*?[x]$HOME\`
		binary = `/opt/cairn "os"/%h/$bin`
	)

	plan, err := service.PlanSetup(linuxHost(), service.Options{Home: home, Binary: binary})
	if err != nil {
		t.Fatalf("PlanSetup: %v", err)
	}

	unit := planFile(t, &plan, userUnitPath).Content

	for _, want := range []string{
		`ExecStart="/opt/cairn \"os\"/%%h/$$bin" serve --dir "/home/operator/My Vault/50%%*?[x]$$HOME\\"`,
		`EnvironmentFile=-/home/operator/My Vault/50%%\*\?\[x]$HOME\\/env`,
		`EnvironmentFile=-/home/operator/My Vault/50%%\*\?\[x]$HOME\\/secrets.env`,
	} {
		if !strings.Contains(unit, "\n"+want+"\n") {
			t.Fatalf("unit missing the line %q:\n%s", want, unit)
		}
	}

	requireUnitSyntax(t, unit)
}

// requireUnitSyntax fails unless every line of unit is blank, a section header
// or a Key=value setting, and no line asks systemd to expand anything: each %
// is a doubled %%, and each $ in ExecStart= is a doubled $$.
func requireUnitSyntax(t *testing.T, unit string) {
	t.Helper()

	for line := range strings.Lines(unit) {
		line = strings.TrimSuffix(line, "\n")

		key, value, isSetting := strings.Cut(line, "=")
		if line == "" || (strings.HasPrefix(line, "[") && strings.HasSuffix(line, "]")) {
			continue
		}

		if !isSetting || key == "" || strings.ContainsAny(key, " \t") {
			t.Fatalf("unit line %q is neither a section nor a setting", line)
		}

		if strings.Contains(strings.ReplaceAll(value, "%%", ""), "%") {
			t.Fatalf("unit line %q leaves a %% specifier for systemd to expand", line)
		}

		if key == "ExecStart" && strings.Contains(strings.ReplaceAll(value, "$$", ""), "$") {
			t.Fatalf("unit line %q leaves a $ variable for systemd to expand", line)
		}
	}
}

// TestSystemdSetupRefusesAPathTheUnitCannotCarry covers the paths no escape
// saves. A line break ends the unit line, systemd strips trailing whitespace,
// and it drops an EnvironmentFile= path that is relative, unnormalized or not
// UTF-8, so the service would start without the pulled values. Setup refuses.
func TestSystemdSetupRefusesAPathTheUnitCannotCarry(t *testing.T) {
	t.Parallel()

	for _, testCase := range []struct {
		name        string
		secretsFile string
		binary      string
	}{
		{name: "line break", secretsFile: "/srv/vault/cairnos.env\nExecStartPre=/bin/false"},
		{name: "trailing space", secretsFile: "/srv/vault/cairnos.env "},
		{name: "relative", secretsFile: "vault/cairnos.env"},
		{name: "not normalized", secretsFile: "/srv/a/../cairnos.env"},
		{name: "not valid UTF-8", secretsFile: "/srv/vault/\xffcairnos.env"},
		{name: "binary with a line break", binary: testBinary + "\nExecStartPre=/bin/false"},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()

			opts := userOptions()
			opts.SecretsFile = testCase.secretsFile

			if testCase.binary != "" {
				opts.Binary = testCase.binary
			}

			if _, err := service.PlanSetup(linuxHost(), opts); !errors.Is(err, service.ErrUnitPath) {
				t.Fatalf("PlanSetup error = %v, want %v", err, service.ErrUnitPath)
			}
		})
	}
}

// requireNotice fails unless one of the plan's notices starts with want.
func requireNotice(t *testing.T, plan *service.Plan, want string) {
	t.Helper()

	for _, notice := range plan.Notices {
		if strings.HasPrefix(notice, want) {
			return
		}
	}

	t.Fatalf("no notice starting %q in %q", want, plan.Notices)
}
