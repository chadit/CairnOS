package cli_test

import (
	"bytes"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/chadit/CairnOS/internal/bitwarden"
	"github.com/chadit/CairnOS/internal/cli"
)

// envFileKey and credentialsFileKey are [secrets.bitwarden] path keys a
// restricted run passes over.
const (
	envFileKey         = "env_file"
	credentialsFileKey = "credentials_file"
)

// untouchedContent marks a file a case expects no command to rewrite.
const untouchedContent = "left as it was\n"

// The two accounts the uid tables run as, named once for every table.
const (
	rootCaseName   = "root"
	normalCaseName = "a normal account"
)

// TestSecretsPullDecidesEnvFileByTheEffectiveUID covers env_file naming a file
// outside the home. A root run writes the default file instead, leaves the
// named one as it was, and warns once naming the key. Any other account writes
// the named file and leaves the default alone.
func TestSecretsPullDecidesEnvFileByTheEffectiveUID(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name           string
		uid            int
		wantConfigured bool
	}{
		{name: rootCaseName, uid: rootUID, wantConfigured: false},
		{name: normalCaseName, uid: normalUID, wantConfigured: true},
	}

	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()

			home, env := envCredentialsHome(t)
			env[pathEnvKey] = stageHostBW(t, bothFields(), hostNewerVersion)

			named := filepath.Join(t.TempDir(), "elsewhere.env")
			writePullFile(t, named, untouchedContent)
			setBitwardenKey(t, home, envFileKey, named)

			code, _, stderr := runWithInstallAs(t, refuseInstall, testCase.uid, env,
				secretsCmd, pullSubcmd, flagDirArg, home)
			if code != cli.ExitOK {
				t.Fatalf("exit = %d, want ok\nstderr: %s", code, stderr)
			}

			written, skipped := filepath.Join(home, renderedEnvFile), named
			wantWarnings := 1

			if testCase.wantConfigured {
				written, skipped, wantWarnings = named, filepath.Join(home, renderedEnvFile), 0
			}

			assertRendered(t, written)
			assertNotRendered(t, skipped)

			if warnings := countLinesWith(linesNaming(stderr, envFileKey), warnLevel); warnings != wantWarnings {
				t.Fatalf("%d warnings name %s, want %d:\n%s", warnings, envFileKey, wantWarnings, stderr)
			}
		})
	}
}

// TestSecretsPullAsRootTakesTheDefaultEnvFileNamedInFull covers env_file
// written as the default file's own path rather than left out. A root run
// writes that file, since it is the default, and logs no warning about it.
func TestSecretsPullAsRootTakesTheDefaultEnvFileNamedInFull(t *testing.T) {
	t.Parallel()

	cases := []struct {
		spelled func(home string) string
		name    string
	}{
		{name: "the full path", spelled: func(home string) string { return filepath.Join(home, renderedEnvFile) }},
		{
			name: "the full path with a ./ in it",
			spelled: func(home string) string {
				return home + string(filepath.Separator) + "." + string(filepath.Separator) + renderedEnvFile
			},
		},
	}

	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()

			home, env := envCredentialsHome(t)
			env[pathEnvKey] = stageHostBW(t, bothFields(), hostNewerVersion)
			setBitwardenKey(t, home, envFileKey, testCase.spelled(home))

			code, _, stderr := runWithInstallAs(t, refuseInstall, rootUID, env,
				secretsCmd, pullSubcmd, flagDirArg, home)
			if code != cli.ExitOK {
				t.Fatalf("exit = %d, want ok\nstderr: %s", code, stderr)
			}

			assertRendered(t, filepath.Join(home, renderedEnvFile))

			if warnings := countLinesWith(linesNaming(stderr, envFileKey), warnLevel); warnings != 0 {
				t.Fatalf("%d warnings name %s, want none:\n%s", warnings, envFileKey, stderr)
			}
		})
	}
}

// TestSecretsPullAsRootRefusesACredentialsFileAnotherAccountOwns covers a
// restricted root run reading a credentials file root does not own, which is
// what a file the service account wrote looks like to root. The pull stops with the
// credentials code and the path, starts no bw, and writes nothing. The
// bitwarden package's tests prove the owner check runs before either parser.
func TestSecretsPullAsRootRefusesACredentialsFileAnotherAccountOwns(t *testing.T) {
	t.Parallel()

	home := pullConfig(t)
	path := filepath.Join(home, credentialsFileName)
	leaveRootless(t, home)
	leaveRootless(t, path)

	hostLog := filepath.Join(t.TempDir(), "host-runs")
	binDir := t.TempDir()
	stageFakeBWAt(t, binDir, bothFields(), bwFakeSettings{Version: hostNewerVersion, RunLog: hostLog})

	code, _, stderr := runWithInstallAs(t, refuseInstall, rootUID, pathEnv(binDir),
		secretsCmd, pullSubcmd, flagDirArg, home)
	if code != cli.ExitFailure {
		t.Fatalf("exit = %d, want failure\nstderr: %s", code, stderr)
	}

	assertCredentialsRefusal(t, reportedError(t, stderr, pullLabel), path)

	if !neverRan(t, hostLog) {
		t.Fatalf("a refused pull started bw: %v", runLogLines(t, hostLog))
	}

	assertNotRendered(t, filepath.Join(home, renderedEnvFile))
}

// TestSecretsPullRestrictedRunIgnoresCredentialsFile covers credentials_file
// naming a file outside the home on a restricted run. That file is not root's,
// so reading it would stop the pull. The run passes it over with one warning
// naming the key and reads the default, here the environment, instead.
func TestSecretsPullRestrictedRunIgnoresCredentialsFile(t *testing.T) {
	t.Parallel()

	home, env := envCredentialsHome(t)
	env[pathEnvKey] = stageHostBW(t, bothFields(), hostNewerVersion)

	named := filepath.Join(t.TempDir(), credentialsFileName)
	writePullFile(t, named, credentialsFixture())
	leaveRootless(t, named)
	setBitwardenKey(t, home, credentialsFileKey, named)

	code, _, stderr := runWithInstallAs(t, refuseInstall, rootUID, env, secretsCmd, pullSubcmd, flagDirArg, home)
	if code != cli.ExitOK {
		t.Fatalf("exit = %d, want ok\nstderr: %s", code, stderr)
	}

	assertRendered(t, filepath.Join(home, renderedEnvFile))

	if warnings := countLinesWith(linesNaming(stderr, credentialsFileKey), warnLevel); warnings != 1 {
		t.Fatalf("%d warnings name %s, want one:\n%s", warnings, credentialsFileKey, stderr)
	}
}

// TestSecretsAuthAsRootRefusesACredentialsFileAnotherAccountOwns covers the
// vault check auth makes on an existing file: a restricted root run refuses one
// root does not own, with the credentials code and the path, and leaves the file as it
// was.
func TestSecretsAuthAsRootRefusesACredentialsFileAnotherAccountOwns(t *testing.T) {
	t.Parallel()

	home := pullConfig(t)
	path := filepath.Join(home, credentialsFileName)
	leaveRootless(t, home)
	leaveRootless(t, path)

	before, err := os.ReadFile(path) // #nosec G304 -- the path is built by the test
	if err != nil {
		t.Fatalf("read the staged credentials: %v", err)
	}

	code, _, stderr := runWithInstallAs(t, refuseInstall, rootUID, emptyPath(t),
		secretsCmd, authSubcmd, flagDirArg, home)
	if code != cli.ExitFailure {
		t.Fatalf("exit = %d, want failure\nstderr: %s", code, stderr)
	}

	assertCredentialsRefusal(t, reportedError(t, stderr, authLabel), path)

	after, err := os.ReadFile(path) // #nosec G304 -- the path is built by the test
	if err != nil {
		t.Fatalf("read the credentials back: %v", err)
	}

	if !bytes.Equal(after, before) {
		t.Fatal("the refused credentials file changed")
	}
}

// TestSecretsAuthRestrictedRunIgnoresCredentialsFile covers auth on a
// restricted run whose credentials_file names a path with nothing there yet.
// The run never makes that path or its folder: it warns once naming the key
// and sets up the default file for its mode instead.
func TestSecretsAuthRestrictedRunIgnoresCredentialsFile(t *testing.T) {
	t.Parallel()

	home, env := envCredentialsHome(t)
	folder := filepath.Join(t.TempDir(), "chosen")
	setBitwardenKey(t, home, credentialsFileKey, filepath.Join(folder, credentialsFileName))

	code, _, stderr := runWithInstallAs(t, refuseInstall, rootUID, env, secretsCmd, authSubcmd, flagDirArg, home)
	if code != cli.ExitOK {
		t.Fatalf("exit = %d, want ok\nstderr: %s", code, stderr)
	}

	if _, err := os.Stat(folder); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("a restricted run made %s (stat error %v)", folder, err)
	}

	if _, err := os.Stat(filepath.Join(home, credentialsFileName)); err != nil {
		t.Fatalf("the default credentials file was not set up: %v", err)
	}

	if warnings := countLinesWith(linesNaming(stderr, credentialsFileKey), warnLevel); warnings != 1 {
		t.Fatalf("%d warnings name %s, want one:\n%s", warnings, credentialsFileKey, stderr)
	}
}

// leaveRootless makes sure root does not own the fixture at path. A suite that
// is not root already owns its fixtures, and one that is root hands the file to
// normalUID, so a root-run case means the same either way.
func leaveRootless(t *testing.T, path string) {
	t.Helper()

	if os.Geteuid() != rootUID {
		return
	}

	if err := os.Chown(path, normalUID, normalUID); err != nil {
		t.Fatalf("hand %s to uid %d: %v", path, normalUID, err)
	}
}

// assertCredentialsRefusal checks a reported failure carries the credentials
// code and the path.
func assertCredentialsRefusal(t *testing.T, reported, path string) {
	t.Helper()

	if !strings.Contains(reported, bitwarden.CodeCredentials) || !strings.Contains(reported, path) {
		t.Fatalf("the failure does not carry %s and %s: %q", bitwarden.CodeCredentials, path, reported)
	}
}

// assertRendered checks path holds a rendered env file.
func assertRendered(t *testing.T, path string) {
	t.Helper()

	body, err := os.ReadFile(path) // #nosec G304 -- the path is built by the test
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}

	if !strings.Contains(string(body), pullVarOne) {
		t.Fatalf("%s holds no rendered variables:\n%s", path, body)
	}
}

// assertNotRendered checks path is absent or still holds what the case staged.
func assertNotRendered(t *testing.T, path string) {
	t.Helper()

	body, err := os.ReadFile(path) // #nosec G304 -- the path is built by the test
	if errors.Is(err, fs.ErrNotExist) {
		return
	}

	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}

	if string(body) != untouchedContent {
		t.Fatalf("%s was rewritten:\n%s", path, body)
	}
}
