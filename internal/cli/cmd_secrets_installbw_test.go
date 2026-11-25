package cli_test

import (
	"bytes"
	"context"
	"encoding/hex"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/chadit/CairnOS/internal/bwinstall"
	"github.com/chadit/CairnOS/internal/cairnerr"
	"github.com/chadit/CairnOS/internal/cli"
	"github.com/chadit/CairnOS/internal/environ"
)

// The subcommand under test, the label its output lines open with, and its two
// flags.
const (
	installBWSubcmd = "install-bw"
	installBWLabel  = "secrets install-bw"
	flagBinDirArg   = "--bin-dir"
	flagForceArg    = "--force"
)

// installedVersion is what a case's stand-in reports after an install. It is
// not the pinned version, so output carrying it came from the install's own
// result.
const installedVersion = "2026.99.1"

// sha256HexLen is how long a sha256 digest is written in hex.
const sha256HexLen = 64

// runInstallBW drives `secrets install-bw` on the pinned App with installs
// going to installer.
func runInstallBW(t *testing.T, installer *fakeInstaller, env map[string]string, args ...string) (int, string, string) {
	t.Helper()

	return runWithInstaller(t, installer, env, append([]string{secretsCmd, installBWSubcmd}, args...)...)
}

// TestSecretsInstallBWReportsTheInstalledCopy covers a fresh install. The
// command hands the installer the bin directory's bw and no --force, and
// prints the installed result: the word installed, the path, and the version
// the install reported.
func TestSecretsInstallBWReportsTheInstalledCopy(t *testing.T) {
	t.Parallel()

	installer := newFakeInstaller(t)
	installer.settings.Version = installedVersion
	binDir := t.TempDir()

	code, stdout, stderr := runInstallBW(t, installer, nil, flagBinDirArg, binDir)
	if code != cli.ExitOK {
		t.Fatalf("exit = %d, want ok\nstderr: %s", code, stderr)
	}

	call := installer.only()
	if want := filepath.Join(binDir, bwFakeName); call.Dest != want || call.Force {
		t.Fatalf("install options = dest %s, force %t; want dest %s without force", call.Dest, call.Force, want)
	}

	assertWords(t, stdout, "installed", call.Dest, installedVersion)
}

// TestSecretsInstallBWReportsACopyAlreadyInPlace covers a re-run the installer
// finds nothing to do for. The command says so, with the path and the version.
func TestSecretsInstallBWReportsACopyAlreadyInPlace(t *testing.T) {
	t.Parallel()

	installer := newFakeInstaller(t)
	installer.current = true
	binDir := t.TempDir()

	code, stdout, stderr := runInstallBW(t, installer, nil, flagBinDirArg, binDir)
	if code != cli.ExitOK {
		t.Fatalf("exit = %d, want ok\nstderr: %s", code, stderr)
	}

	assertWords(t, stdout, "already", installer.only().Dest, cli.PinnedBitwardenVersion())
}

// TestSecretsInstallBWHandsForceToTheInstaller covers --force, which is the
// installer's to act on: the command passes it through, and only when given.
func TestSecretsInstallBWHandsForceToTheInstaller(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name      string
		args      []string
		wantForce bool
	}{
		{name: "without the flag", wantForce: false},
		{name: "with --force", args: []string{flagForceArg}, wantForce: true},
	}

	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()

			installer := newFakeInstaller(t)
			args := append([]string{flagBinDirArg, t.TempDir()}, testCase.args...)

			if code, _, stderr := runInstallBW(t, installer, nil, args...); code != cli.ExitOK {
				t.Fatalf("exit = %d, want ok\nstderr: %s", code, stderr)
			}

			if force := installer.only().Force; force != testCase.wantForce {
				t.Fatalf("install force = %t, want %t", force, testCase.wantForce)
			}
		})
	}
}

// TestSecretsInstallBWDefaultsToTheHomeBinDir covers the command without
// --bin-dir. The binary goes in ~/.local/bin, which a login shell already has
// on PATH, under the home the environment names.
func TestSecretsInstallBWDefaultsToTheHomeBinDir(t *testing.T) {
	t.Parallel()

	home := t.TempDir()
	installer := newFakeInstaller(t)

	code, _, stderr := runInstallBW(t, installer, map[string]string{cli.HomeEnvName(): home})
	if code != cli.ExitOK {
		t.Fatalf("exit = %d, want ok\nstderr: %s", code, stderr)
	}

	if want := filepath.Join(home, ".local", "bin", bwFakeName); installer.only().Dest != want {
		t.Fatalf("install dest = %s, want %s", installer.only().Dest, want)
	}
}

// TestSecretsInstallBWInstallsInsideTheAppEnvironment covers the environment the
// install runs in. Its version probe starts the installed bw, so the install
// carries the HOME and PATH the command was given, never the process's own.
func TestSecretsInstallBWInstallsInsideTheAppEnvironment(t *testing.T) {
	t.Parallel()

	env := map[string]string{cli.HomeEnvName(): t.TempDir(), pathEnvKey: t.TempDir()}
	installer := newFakeInstaller(t)

	if code, _, stderr := runInstallBW(t, installer, env, flagBinDirArg, t.TempDir()); code != cli.ExitOK {
		t.Fatalf("exit = %d, want ok\nstderr: %s", code, stderr)
	}

	call := installer.only()
	for _, key := range []string{cli.HomeEnvName(), pathEnvKey} {
		if got := call.Env.Get(key); got != env[key] {
			t.Fatalf("the install sees %s=%q, want the staged %q", key, got, env[key])
		}
	}
}

// TestSecretsInstallBWReportsAnInstallerFailureWithItsCode covers a refused
// install. The installer's code reaches the operator, who can tell from it
// which step broke.
func TestSecretsInstallBWReportsAnInstallerFailureWithItsCode(t *testing.T) {
	t.Parallel()

	installer := newFakeInstaller(t)
	installer.refusal = cairnerr.New(bwinstall.CodeExisting, "a binary the pin does not vouch for is in the way")

	code, _, stderr := runInstallBW(t, installer, nil, flagBinDirArg, t.TempDir())
	if code != cli.ExitFailure {
		t.Fatalf("exit = %d, want failure\nstderr: %s", code, stderr)
	}

	if reported := reportedError(t, stderr, installBWLabel); !strings.Contains(reported, bwinstall.CodeExisting) {
		t.Fatalf("the failure does not carry the installer's code: %q", reported)
	}
}

// TestSecretsInstallBWNeedsAHomeWithoutBinDir covers the default with an empty
// home to put it under. The command fails, names the variable it read, and asks
// for no install.
func TestSecretsInstallBWNeedsAHomeWithoutBinDir(t *testing.T) {
	t.Parallel()

	installer := newFakeInstaller(t)

	code, _, stderr := runInstallBW(t, installer, map[string]string{cli.HomeEnvName(): ""})
	if code != cli.ExitFailure {
		t.Fatalf("exit = %d, want failure\nstderr: %s", code, stderr)
	}

	if reported := reportedError(t, stderr, installBWLabel); !strings.Contains(reported, cli.HomeEnvName()) {
		t.Fatalf("the failure does not name %s: %q", cli.HomeEnvName(), reported)
	}

	if len(installer.calls) != 0 {
		t.Fatalf("a command with no home asked for %d installs, want none", len(installer.calls))
	}
}

// TestSecretsInstallBWRefusesAnUnpinnedPlatform covers a platform with no
// pinned release. There is no digest to check a download against, so the
// command names the platform. The refusing installer the App starts with would
// answer differently, so the platform in the failure also shows no install was
// asked for.
func TestSecretsInstallBWRefusesAnUnpinnedPlatform(t *testing.T) {
	t.Parallel()

	code, _, stderr := runUnpinnedEnvCLI(t, nil, secretsCmd, installBWSubcmd, flagBinDirArg, t.TempDir())
	if code != cli.ExitFailure {
		t.Fatalf("exit = %d, want failure\nstderr: %s", code, stderr)
	}

	if reported := reportedError(t, stderr, installBWLabel); !strings.Contains(reported, runtime.GOOS) {
		t.Fatalf("the failure does not name the platform %s: %q", runtime.GOOS, reported)
	}
}

// TestSecretsInstallBWRejectsAnUnknownFlag covers a mistyped flag, which is a
// usage error rather than an install.
func TestSecretsInstallBWRejectsAnUnknownFlag(t *testing.T) {
	t.Parallel()

	installer := newFakeInstaller(t)
	binDir := t.TempDir()

	code, _, stderr := runInstallBW(t, installer, nil, flagBinDirArg, binDir, "--bin-directory", binDir)
	if code != cli.ExitUsage {
		t.Fatalf("exit = %d, want a usage error\nstderr: %s", code, stderr)
	}

	if len(installer.calls) != 0 {
		t.Fatalf("a usage error asked for %d installs, want none", len(installer.calls))
	}
}

// linuxName is runtime.GOOS on Linux, which Bitwarden's archive names spell the
// same way.
const linuxName = "linux"

// releasePlatformNames is the word each pinned platform's archive name carries
// in Bitwarden's releases.
var releasePlatformNames = map[string]string{"darwin": "macos", linuxName: linuxName} //nolint:gochecknoglobals // a read-only table of cases

// TestSecretsInstallBWHandsTheInstallerThisPlatformsPin covers the pin this
// build carries. The one install asks for this platform's archive in the
// pinned release, under the pinned version, with two well-formed digests that
// differ, one for the archive and one for the binary inside it.
func TestSecretsInstallBWHandsTheInstallerThisPlatformsPin(t *testing.T) {
	t.Parallel()

	platform, pinned := releasePlatformNames[runtime.GOOS]
	if !pinned {
		t.Skipf("this build pins no release for %s", runtime.GOOS)
	}

	// The real pin is not the one pinnedApp stages, so this case records the
	// options itself instead of using fakeInstaller, and installs nothing.
	var calls []bwinstall.Options

	recordInstall := func(_ context.Context, opts *bwinstall.Options) (bwinstall.Result, error) {
		calls = append(calls, *opts)

		return bwinstall.Result{Path: opts.Dest, Version: opts.Version}, nil
	}

	var stdout, stderr bytes.Buffer

	code := cli.New(&stdout, &stderr).
		WithBitwardenInstaller(recordInstall).
		WithEnv(environ.Map(privateHome(t, nil))).
		Run(t.Context(), []string{secretsCmd, installBWSubcmd, flagBinDirArg, t.TempDir()})
	if code != cli.ExitOK {
		t.Fatalf("exit = %d, want ok\nstderr: %s", code, stderr.String())
	}

	if len(calls) != 1 {
		t.Fatalf("the command asked for %d installs, want one", len(calls))
	}

	call := calls[0]
	release := bwinstall.ReleaseBase + "/cli-v" + cli.PinnedBitwardenVersion() + "/"

	archive, inRelease := strings.CutPrefix(call.URL, release)
	if !inRelease || strings.Contains(archive, "/") {
		t.Fatalf("the install asks for %s, want an archive directly under %s", call.URL, release)
	}

	if !strings.Contains(archive, platform) || !strings.HasSuffix(archive, ".zip") {
		t.Fatalf("the install asks for %s, want the %s zip", archive, platform)
	}

	if call.Version != cli.PinnedBitwardenVersion() {
		t.Fatalf("the install expects version %s, want %s", call.Version, cli.PinnedBitwardenVersion())
	}

	assertDigest(t, "archive", call.ArchiveSHA256)
	assertDigest(t, "binary", call.BinarySHA256)

	if call.ArchiveSHA256 == call.BinarySHA256 {
		t.Fatalf("the archive and the binary carry the same digest %s", call.ArchiveSHA256)
	}
}

// assertDigest proves value is a sha256 written in hex.
func assertDigest(t *testing.T, what, value string) {
	t.Helper()

	if _, err := hex.DecodeString(value); err != nil || len(value) != sha256HexLen {
		t.Fatalf("the %s digest %q is not a sha256 in hex", what, value)
	}
}

// assertWords proves each of want is a whole word of out, reading a word
// without the quotes, brackets and trailing punctuation a printed line puts
// around a value.
func assertWords(t *testing.T, out string, want ...string) {
	t.Helper()

	words := strings.Fields(out)
	for index, word := range words {
		words[index] = strings.Trim(word, `"'();:,`)
	}

	for _, word := range want {
		if !slices.Contains(words, word) {
			t.Fatalf("output does not carry the word %q:\n%s", word, out)
		}
	}
}
