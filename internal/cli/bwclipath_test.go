package cli_test

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/chadit/CairnOS/internal/bitwarden"
	"github.com/chadit/CairnOS/internal/cli"
)

// cliPathKey is the [secrets.bitwarden] key these cases set. The log line that
// names a bw chosen through it carries the key in its reason, which is how a
// case tells that choice apart from the host's.
const cliPathKey = "cli_path"

// olderVersion is behind any release this build could pin.
const olderVersion = "1970.1.1"

// warnLevel and infoLevel are how the text logger marks a warning and an
// ordinary line.
const (
	warnLevel = "level=WARN"
	infoLevel = "level=INFO"
)

// unreadableVersion would be past any pin if its suffix were ignored, so a case
// that says it does not compare is not passing because it is old.
const unreadableVersion = "9999.12.31-beta"

// bwNoInteractionKey is the variable every vault call sets so bw never prompts.
const bwNoInteractionKey = "BW_NOINTERACTION"

// cliPathDir is the directory a path-form case stages its bw in, under
// whichever home that form resolves against.
const cliPathDir = "tools"

// envCredentialsHome is pullConfig with the vault login moved out of the file
// and into the environment it returns, whose PATH holds nothing. The home is
// never root's, even under a suite run as root, so a root run against it is
// restricted, and it reads no credentials file root would refuse.
func envCredentialsHome(t *testing.T) (string, map[string]string) {
	t.Helper()

	home := pullConfig(t)
	if err := os.Remove(filepath.Join(home, credentialsFileName)); err != nil {
		t.Fatalf("move the credentials out of the file: %v", err)
	}

	leaveRootless(t, home)

	env := emptyPath(t)

	for line := range strings.Lines(credentialsFixture()) {
		if name, value, found := strings.Cut(strings.TrimSpace(line), "="); found {
			env[name] = value
		}
	}

	return home, env
}

// setCLIPath writes cli_path into the block of the config pullConfig staged in
// home.
func setCLIPath(t *testing.T, home, cliPath string) {
	t.Helper()

	setBitwardenKey(t, home, cliPathKey, cliPath)
}

// setBitwardenKey writes one string key into the block of the config
// pullConfig staged in home, under the header so it lands in the block and not
// in its fields table.
func setBitwardenKey(t *testing.T, home, key, value string) {
	t.Helper()

	configPath := filepath.Join(home, "config.toml")

	body, err := os.ReadFile(configPath) // #nosec G304 -- the path is built by the test
	if err != nil {
		t.Fatalf("read the staged config: %v", err)
	}

	header := "[secrets.bitwarden]\n"
	edited := strings.Replace(string(body), header, header+key+" = "+strconv.Quote(value)+"\n", 1)
	writePullFile(t, configPath, edited)
}

// stageCLIPathBW stages a fake bw in a directory of its own, off PATH, and
// returns the path cli_path has to name to reach it.
func stageCLIPathBW(t *testing.T, settings bwFakeSettings) string {
	t.Helper()

	dir := t.TempDir()
	stageFakeBWAt(t, dir, bothFields(), settings)

	return filepath.Join(dir, bwFakeName)
}

// missingCLIPath is a path cli_path can name with nothing there.
func missingCLIPath(t *testing.T) string {
	t.Helper()

	return filepath.Join(t.TempDir(), bwFakeName)
}

// noExecuteCLIPath writes a file with no execute bit at a path cli_path can
// name, so there is something at the path that cannot be run.
func noExecuteCLIPath(t *testing.T) string {
	t.Helper()

	path := filepath.Join(t.TempDir(), bwFakeName)
	writePullFile(t, path, "not a program\n")

	return path
}

// notAProgramCLIPath writes a runnable file that holds no program, so the
// system refuses to start it with an exec format error.
func notAProgramCLIPath(t *testing.T) string {
	t.Helper()

	path := noExecuteCLIPath(t)
	if err := os.Chmod(path, 0o700); err != nil {
		t.Fatalf("chmod %s: %v", path, err)
	}

	return path
}

// directoryCLIPath is a directory where cli_path expects the binary.
func directoryCLIPath(t *testing.T) string {
	t.Helper()

	path := filepath.Join(t.TempDir(), bwFakeName)
	if err := os.Mkdir(path, 0o700); err != nil {
		t.Fatalf("make %s: %v", path, err)
	}

	return path
}

// groupOnlyExecute lets the group run a file and its owner not, so the any-bit
// check passes and the kernel refuses this account when it starts the file.
const groupOnlyExecute = 0o010

// refusedStartCLIPath stands in for a binary another account owns at 0700,
// which this suite cannot stage without root. A file this account owns with
// only the group execute bit passes the same check and is refused at the same
// start.
func refusedStartCLIPath(t *testing.T) string {
	t.Helper()

	path := noExecuteCLIPath(t)
	if err := os.Chmod(path, groupOnlyExecute); err != nil {
		t.Fatalf("chmod %s: %v", path, err)
	}

	return path
}

// lockedFolderCLIPath puts a runnable file under a folder this account may not
// enter, so the path cannot even be checked.
func lockedFolderCLIPath(t *testing.T) string {
	t.Helper()

	folder := filepath.Join(t.TempDir(), "locked")
	stageFakeBWAt(t, folder, bothFields(), bwFakeSettings{Version: hostNewerVersion})

	if err := os.Chmod(folder, 0); err != nil {
		t.Fatalf("lock %s: %v", folder, err)
	}

	// The temporary directory's own cleanup has to be able to enter it again.
	t.Cleanup(func() {
		if err := os.Chmod(folder, 0o700); err != nil {
			t.Errorf("unlock %s: %v", folder, err)
		}
	})

	return filepath.Join(folder, bwFakeName)
}

// neverRan reports whether a fake wrote nothing to its run log, not even the
// version probe.
func neverRan(t *testing.T, runLog string) bool {
	t.Helper()

	_, err := os.Stat(runLog)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("stat the run log: %v", err)
	}

	return errors.Is(err, fs.ErrNotExist)
}

// linesNaming returns the log lines on stderr that carry path, so a case can
// ask what was said about one binary without reading the sentences.
func linesNaming(stderr, path string) []string {
	var lines []string

	for line := range strings.Lines(stderr) {
		if strings.Contains(line, path) {
			lines = append(lines, line)
		}
	}

	return lines
}

// countLinesWith counts the lines that carry every token, so a case can tell
// one warning from two.
func countLinesWith(lines []string, tokens ...string) int {
	var count int

	for _, line := range lines {
		if containsAll(line, tokens) {
			count++
		}
	}

	return count
}

// containsAll reports whether line carries every token.
func containsAll(line string, tokens []string) bool {
	for _, token := range tokens {
		if !strings.Contains(line, token) {
			return false
		}
	}

	return true
}

// TestSecretsPullPrefersACurrentHostCLIOverCLIPath covers both being usable.
// The bw on PATH answers, and the one cli_path names is never started, not even
// for its version.
func TestSecretsPullPrefersACurrentHostCLIOverCLIPath(t *testing.T) {
	t.Parallel()

	hostLog := filepath.Join(t.TempDir(), "host-runs")
	binDir := t.TempDir()
	stageFakeBWAt(t, binDir, bothFields(), bwFakeSettings{Version: hostNewerVersion, RunLog: hostLog})

	configuredLog := filepath.Join(t.TempDir(), "configured-runs")
	configured := stageCLIPathBW(t, bwFakeSettings{Version: hostNewerVersion, RunLog: configuredLog})

	home := pullConfig(t)
	setCLIPath(t, home, configured)

	installer := newFakeInstaller(t)
	runPull(t, installer, pathEnv(binDir), home)

	if runs := countStatusRuns(t, hostLog); runs != 1 {
		t.Fatalf("the host CLI ran %s %d times, want once", bwStatusCmd, runs)
	}

	if !neverRan(t, configuredLog) {
		t.Fatalf("the cli_path CLI ran: %v", runLogLines(t, configuredLog))
	}

	if len(installer.calls) != 0 {
		t.Fatalf("the pull asked for %d installs, want none", len(installer.calls))
	}
}

// TestSecretsPullRunsTheCLIPathCLIWhenItBeatsThePATHOne covers a host whose PATH
// gives nothing usable and a current bw at cli_path. That bw reads the vault,
// no install is asked for, and the line naming it carries the key as its
// reason. A host bw that is staged never reads the vault.
func TestSecretsPullRunsTheCLIPathCLIWhenItBeatsThePATHOne(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name   string
		host   bwFakeSettings
		onPath bool
	}{
		{name: "no bw on PATH"},
		{name: "an older bw on PATH", host: bwFakeSettings{Version: olderVersion}, onPath: true},
		{name: "a version on PATH that does not compare", host: bwFakeSettings{Version: unreadableVersion}, onPath: true},
		{name: "a PATH bw that fails --version", host: bwFakeSettings{FailVersion: true}, onPath: true},
	}

	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()

			env, hostLog := emptyPath(t), ""

			if testCase.onPath {
				hostLog = filepath.Join(t.TempDir(), "host-runs")
				binDir := t.TempDir()

				settings := testCase.host
				settings.RunLog = hostLog
				stageFakeBWAt(t, binDir, bothFields(), settings)

				env = pathEnv(binDir)
			}

			configuredLog := filepath.Join(t.TempDir(), "configured-runs")
			configured := stageCLIPathBW(t, bwFakeSettings{Version: hostNewerVersion, RunLog: configuredLog})

			home := pullConfig(t)
			setCLIPath(t, home, configured)

			installer := newFakeInstaller(t)
			stdout, stderr := runPull(t, installer, env, home)

			if runs := countStatusRuns(t, configuredLog); runs != 1 {
				t.Fatalf("the cli_path CLI ran %s %d times, want once", bwStatusCmd, runs)
			}

			if hostLog != "" && countStatusRuns(t, hostLog) != 0 {
				t.Fatalf("the host CLI read the vault: %v", runLogLines(t, hostLog))
			}

			if len(installer.calls) != 0 {
				t.Fatalf("the pull asked for %d installs, want none", len(installer.calls))
			}

			if countLinesWith(linesNaming(stderr, configured), infoLevel, cliPathKey) == 0 {
				t.Fatalf("no info line names %s with %s as its reason:\n%s", configured, cliPathKey, stderr)
			}

			if !strings.Contains(stdout, pullVarOne) {
				t.Fatalf("the pull did not render the vault fields:\n%s", stdout)
			}
		})
	}
}

// TestSecretsPullFallsPastAnUnusableCLIPath covers a cli_path that cannot be
// used, in each way it can fail. None of them stops the pull: one warning names
// the path, the pinned copy is installed, and that copy reads the vault.
func TestSecretsPullFallsPastAnUnusableCLIPath(t *testing.T) {
	t.Parallel()

	// stage returns the path to configure and the run log of the bw behind it,
	// empty when there is no bw there to keep one. noHome stages an empty HOME,
	// which leaves a ~/ path nothing to expand against.
	cases := []struct {
		stage  func(t *testing.T) (string, string)
		name   string
		noHome bool
	}{
		{
			name:   "a ~/ path with no home to expand it",
			noHome: true,
			stage: func(t *testing.T) (string, string) {
				t.Helper()

				return "~/" + cliPathDir + "/" + bwFakeName, ""
			},
		},
		{
			name: "nothing at the path",
			stage: func(t *testing.T) (string, string) {
				t.Helper()

				return missingCLIPath(t), ""
			},
		},
		{
			name: "a script whose interpreter is missing",
			stage: func(t *testing.T) (string, string) {
				t.Helper()

				path := filepath.Join(t.TempDir(), bwFakeName)
				writePullFile(t, path, "#!"+filepath.Join(t.TempDir(), "no-such-interpreter")+"\n")

				if err := os.Chmod(path, 0o700); err != nil {
					t.Fatalf("chmod %s: %v", path, err)
				}

				return path, ""
			},
		},
		{
			name: "a bw older than the pin",
			stage: func(t *testing.T) (string, string) {
				t.Helper()

				runLog := filepath.Join(t.TempDir(), "configured-runs")

				return stageCLIPathBW(t, bwFakeSettings{Version: olderVersion, RunLog: runLog}), runLog
			},
		},
		{
			name: "a bw that does not answer --version",
			stage: func(t *testing.T) (string, string) {
				t.Helper()

				runLog := filepath.Join(t.TempDir(), "configured-runs")

				return stageCLIPathBW(t, bwFakeSettings{FailVersion: true, RunLog: runLog}), runLog
			},
		},
	}

	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()

			configured, configuredLog := testCase.stage(t)

			home := pullConfig(t)
			setCLIPath(t, home, configured)

			pinnedLog := filepath.Join(t.TempDir(), "pinned-runs")
			installer := newFakeInstaller(t)
			installer.settings.RunLog = pinnedLog

			env := emptyPath(t)
			if testCase.noHome {
				env[cli.HomeEnvName()] = ""
			}

			stdout, stderr := runPull(t, installer, env, home)

			if warnings := countLinesWith(linesNaming(stderr, configured), warnLevel); warnings != 1 {
				t.Fatalf("%d warnings name %s, want one:\n%s", warnings, configured, stderr)
			}

			installer.only()

			if runs := countStatusRuns(t, pinnedLog); runs != 1 {
				t.Fatalf("the pinned copy ran %s %d times, want once", bwStatusCmd, runs)
			}

			if configuredLog != "" && countStatusRuns(t, configuredLog) != 0 {
				t.Fatalf("the unusable cli_path CLI read the vault: %v", runLogLines(t, configuredLog))
			}

			if !strings.Contains(stdout, pullVarOne) {
				t.Fatalf("the pull did not render the vault fields:\n%s", stdout)
			}
		})
	}
}

// TestSecretsPullResolvesCLIPathForms covers the two path forms besides an
// absolute one: ~/ under the operator's home, and any other relative path
// under the CairnOS home the pull was pointed at.
func TestSecretsPullResolvesCLIPathForms(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name    string
		cliPath string
		inHome  bool
	}{
		{name: "the operator's home", inHome: true, cliPath: "~/" + cliPathDir + "/" + bwFakeName},
		{name: "the CairnOS home", inHome: false, cliPath: cliPathDir + "/" + bwFakeName},
	}

	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()

			operatorHome := t.TempDir()
			cairnosHome := pullConfig(t)

			root := cairnosHome
			if testCase.inHome {
				root = operatorHome
			}

			runLog := filepath.Join(t.TempDir(), "configured-runs")
			stageFakeBWAt(t, filepath.Join(root, cliPathDir), bothFields(),
				bwFakeSettings{Version: hostNewerVersion, RunLog: runLog})
			setCLIPath(t, cairnosHome, testCase.cliPath)

			env := emptyPath(t)
			env[cli.HomeEnvName()] = operatorHome

			installer := newFakeInstaller(t)
			runPull(t, installer, env, cairnosHome)

			if runs := countStatusRuns(t, runLog); runs != 1 {
				t.Fatalf("the bw under %s ran %s %d times, want once", root, bwStatusCmd, runs)
			}

			if len(installer.calls) != 0 {
				t.Fatalf("the pull asked for %d installs, want none", len(installer.calls))
			}
		})
	}
}

// TestSecretsPullOnAnUnpinnedPlatformRunsTheCLIPathCLI covers a platform with
// no pinned release and no bw on PATH. The bw at cli_path reads the vault.
func TestSecretsPullOnAnUnpinnedPlatformRunsTheCLIPathCLI(t *testing.T) {
	t.Parallel()

	runLog := filepath.Join(t.TempDir(), "configured-runs")
	configured := stageCLIPathBW(t, bwFakeSettings{Version: hostNewerVersion, RunLog: runLog})

	home := pullConfig(t)
	setCLIPath(t, home, configured)

	code, stdout, stderr := runUnpinnedEnvCLI(t, emptyPath(t), secretsCmd, pullSubcmd, flagDirArg, home)
	if code != cli.ExitOK {
		t.Fatalf("exit = %d, want ok\nstderr: %s", code, stderr)
	}

	if runs := countStatusRuns(t, runLog); runs != 1 {
		t.Fatalf("the cli_path CLI ran %s %d times, want once", bwStatusCmd, runs)
	}

	if !strings.Contains(stdout, pullVarOne) {
		t.Fatalf("the pull did not render the vault fields:\n%s", stdout)
	}
}

// TestSecretsPullOnAnUnpinnedPlatformWithNeitherCLIFails covers the same
// platform with nothing on PATH and nothing at cli_path. The pull fails with
// the missing-CLI error it gives when the key is unset, names the key as the
// other way out, warns once about the path, and writes nothing.
func TestSecretsPullOnAnUnpinnedPlatformWithNeitherCLIFails(t *testing.T) {
	t.Parallel()

	configured := missingCLIPath(t)

	home := pullConfig(t)
	setCLIPath(t, home, configured)

	code, _, stderr := runUnpinnedEnvCLI(t, emptyPath(t), secretsCmd, pullSubcmd, flagDirArg, home)
	if code != cli.ExitFailure {
		t.Fatalf("exit = %d, want failure\nstderr: %s", code, stderr)
	}

	reported := reportedError(t, stderr, pullLabel)
	if !strings.Contains(reported, pathEnvKey) || !strings.Contains(reported, cliPathKey) {
		t.Fatalf("the failure does not name %s and %s: %q", pathEnvKey, cliPathKey, reported)
	}

	if warnings := countLinesWith(linesNaming(stderr, configured), warnLevel); warnings != 1 {
		t.Fatalf("%d warnings name %s, want one:\n%s", warnings, configured, stderr)
	}

	if _, err := os.Stat(filepath.Join(home, renderedEnvFile)); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("a pull with no bw wrote the file (stat error %v)", err)
	}
}

// runOnPlatform runs `secrets pull` against home on a pinned platform, or on
// one with no pin when unpinned is set, with installs going to installer. A
// pinned run gets an older bw on PATH, so cli_path is consulted and a bw is
// there to be wrongly tried; its run log comes back, empty for an unpinned run.
func runOnPlatform(t *testing.T, installer *fakeInstaller, unpinned bool, home string) (int, string, string) {
	t.Helper()

	args := []string{secretsCmd, pullSubcmd, flagDirArg, home}

	if unpinned {
		code, _, stderr := runUnpinnedWithInstall(t, installer.install, normalUID, emptyPath(t), args...)

		return code, stderr, ""
	}

	hostLog := filepath.Join(t.TempDir(), "host-runs")
	binDir := t.TempDir()
	stageFakeBWAt(t, binDir, bothFields(), bwFakeSettings{Version: olderVersion, RunLog: hostLog})

	code, _, stderr := runWithInstaller(t, installer, pathEnv(binDir), args...)

	return code, stderr, hostLog
}

// TestSecretsPullStopsOnACLIPathThisAccountCannotRun covers a cli_path that
// names something this account cannot run, on both kinds of platform. Each
// stops the pull with the cli_path code and the path, asks for no install,
// writes nothing, and lets no other bw read the vault: on a pinned platform an
// older bw waits on PATH to show it is not tried.
func TestSecretsPullStopsOnACLIPathThisAccountCannotRun(t *testing.T) {
	t.Parallel()
	requireNotRoot(t)

	cases := []struct {
		stage    func(t *testing.T) string
		name     string
		unpinned bool
	}{
		{name: "a file with no execute permission", stage: noExecuteCLIPath},
		{name: "a directory", stage: directoryCLIPath},
		{name: "a file whose start is refused", stage: refusedStartCLIPath},
		{name: "a path under a folder this account may not enter", stage: lockedFolderCLIPath},
		{name: "a file that is not a program for this machine", stage: notAProgramCLIPath},
		{name: "no execute permission with no pin", stage: noExecuteCLIPath, unpinned: true},
		{name: "a refused start with no pin", stage: refusedStartCLIPath, unpinned: true},
		{name: "a directory with no pin", stage: directoryCLIPath, unpinned: true},
		{name: "a folder this account may not enter with no pin", stage: lockedFolderCLIPath, unpinned: true},
	}

	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()

			configured := testCase.stage(t)

			home := pullConfig(t)
			setCLIPath(t, home, configured)

			installer := newFakeInstaller(t)

			code, stderr, hostLog := runOnPlatform(t, installer, testCase.unpinned, home)
			if code != cli.ExitFailure {
				t.Fatalf("exit = %d, want failure\nstderr: %s", code, stderr)
			}

			reported := reportedError(t, stderr, pullLabel)
			if !strings.Contains(reported, cli.CodeBitwardenCLIPath) || !strings.Contains(reported, configured) {
				t.Fatalf("the failure does not carry %s and %s: %q", cli.CodeBitwardenCLIPath, configured, reported)
			}

			if len(installer.calls) != 0 {
				t.Fatalf("the pull asked for %d installs, want none", len(installer.calls))
			}

			if hostLog != "" && countStatusRuns(t, hostLog) != 0 {
				t.Fatalf("the host CLI read the vault: %v", runLogLines(t, hostLog))
			}

			if _, err := os.Stat(filepath.Join(home, renderedEnvFile)); !errors.Is(err, fs.ErrNotExist) {
				t.Fatalf("a refused pull wrote the file (stat error %v)", err)
			}
		})
	}
}

// TestSecretsPullOnAnUnpinnedPlatformPrefersThePATHCLIOverCLIPath covers a
// platform with no pin where PATH and cli_path both hold a bw. The PATH one
// reads the vault, and the one cli_path names is never started.
func TestSecretsPullOnAnUnpinnedPlatformPrefersThePATHCLIOverCLIPath(t *testing.T) {
	t.Parallel()

	hostLog := filepath.Join(t.TempDir(), "host-runs")
	binDir := t.TempDir()
	stageFakeBWAt(t, binDir, bothFields(), bwFakeSettings{Version: hostNewerVersion, RunLog: hostLog})

	configuredLog := filepath.Join(t.TempDir(), "configured-runs")
	configured := stageCLIPathBW(t, bwFakeSettings{Version: hostNewerVersion, RunLog: configuredLog})

	home := pullConfig(t)
	setCLIPath(t, home, configured)

	code, _, stderr := runUnpinnedEnvCLI(t, pathEnv(binDir), secretsCmd, pullSubcmd, flagDirArg, home)
	if code != cli.ExitOK {
		t.Fatalf("exit = %d, want ok\nstderr: %s", code, stderr)
	}

	if runs := countStatusRuns(t, hostLog); runs != 1 {
		t.Fatalf("the PATH CLI ran %s %d times, want once", bwStatusCmd, runs)
	}

	if !neverRan(t, configuredLog) {
		t.Fatalf("the cli_path CLI ran: %v", runLogLines(t, configuredLog))
	}
}

// TestSecretsPullOnAnUnpinnedPlatformReportsACLIPathVaultFailure covers a bw at
// cli_path that fails at the vault where nothing is pinned. There is no copy to
// retry through, so the pull reports that bw's own failure and asks for no
// install.
func TestSecretsPullOnAnUnpinnedPlatformReportsACLIPathVaultFailure(t *testing.T) {
	t.Parallel()

	configured := stageCLIPathBW(t, bwFakeSettings{Version: hostNewerVersion, FailStatus: true})

	home := pullConfig(t)
	setCLIPath(t, home, configured)

	installer := newFakeInstaller(t)

	code, _, stderr := runUnpinnedWithInstall(t, installer.install, normalUID, emptyPath(t), secretsCmd, pullSubcmd, flagDirArg, home)
	if code != cli.ExitFailure {
		t.Fatalf("exit = %d, want failure\nstderr: %s", code, stderr)
	}

	if reported := reportedError(t, stderr, pullLabel); !strings.Contains(reported, bitwarden.CodeStatus) {
		t.Fatalf("the reported failure is not the cli_path CLI's own status failure: %q", reported)
	}

	if len(installer.calls) != 0 {
		t.Fatalf("the pull asked for %d installs, want none", len(installer.calls))
	}

	if _, err := os.Stat(filepath.Join(home, renderedEnvFile)); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("a failed pull wrote the file (stat error %v)", err)
	}
}

// TestSecretsPullRetriesACLIPathCLIThatCannotReachTheVault covers a current bw
// at cli_path whose vault call fails the way a broken binary does. The read is
// tried again through the pinned copy, which is installed for it.
func TestSecretsPullRetriesACLIPathCLIThatCannotReachTheVault(t *testing.T) {
	t.Parallel()

	configuredLog := filepath.Join(t.TempDir(), "configured-runs")
	configured := stageCLIPathBW(t, bwFakeSettings{Version: hostNewerVersion, FailStatus: true, RunLog: configuredLog})

	home := pullConfig(t)
	setCLIPath(t, home, configured)

	pinnedLog := filepath.Join(t.TempDir(), "pinned-runs")
	installer := newFakeInstaller(t)
	installer.settings.RunLog = pinnedLog

	stdout, stderr := runPull(t, installer, emptyPath(t), home)

	if runs := countStatusRuns(t, configuredLog); runs != 1 {
		t.Fatalf("the cli_path CLI ran %s %d times, want once", bwStatusCmd, runs)
	}

	installed := installer.only().Dest

	if runs := countStatusRuns(t, pinnedLog); runs != 1 {
		t.Fatalf("the pinned copy ran %s %d times, want once", bwStatusCmd, runs)
	}

	if countLinesWith(linesNaming(stderr, installed), infoLevel, cliPathKey) == 0 {
		t.Fatalf("no info line names %s with %s in its reason:\n%s", installed, cliPathKey, stderr)
	}

	if !strings.Contains(stdout, pullVarOne) {
		t.Fatalf("the pull did not render the vault fields:\n%s", stdout)
	}
}

// TestACLIPathBWGetsTheStagedHome proves the bw at cli_path runs inside the
// App's environment: its version probe and its vault call each get the home the
// case staged, and the vault call the bw data directory as well. Neither gets
// a variable outside the set it needs, though the App's environment carries a
// vault credential.
func TestACLIPathBWGetsTheStagedHome(t *testing.T) {
	t.Parallel()

	envLog := filepath.Join(t.TempDir(), "env")
	configured := stageCLIPathBW(t, bwFakeSettings{Version: hostNewerVersion, EnvLog: envLog})

	home := pullConfig(t)
	setCLIPath(t, home, configured)

	env := emptyPath(t)
	env[cli.HomeEnvName()] = t.TempDir()
	env[bwAppDataKey] = t.TempDir()
	env[bitwarden.EnvClientSecret] = "env-secret-not-for-children"

	runPull(t, newFakeInstaller(t), env, home)

	// staged are the variables each child has to get as the case set them, and
	// allowed every variable it may get at all.
	children := []struct {
		command string
		staged  []string
		allowed []string
	}{
		{
			command: bwVersionFlag,
			staged:  []string{cli.HomeEnvName()},
			allowed: []string{pathEnvKey, cli.HomeEnvName()},
		},
		{
			command: bwStatusCmd,
			staged:  []string{cli.HomeEnvName(), bwAppDataKey},
			allowed: []string{pathEnvKey, cli.HomeEnvName(), bwAppDataKey, bwNoInteractionKey},
		},
	}

	for _, child := range children {
		seen := envSeenBy(t, envLog, child.command)

		for _, key := range child.staged {
			if seen[key] != env[key] {
				t.Fatalf("bw %s got %s=%q, want the staged %q", child.command, key, seen[key], env[key])
			}
		}

		for key := range seen {
			if !slices.Contains(child.allowed, key) {
				t.Fatalf("bw %s got %s, which is outside %v", child.command, key, child.allowed)
			}
		}
	}
}

// TestSecretsAuthChecksTheVaultThroughTheCLIPathCLI covers auth's vault check
// on a host with no bw on PATH. The bw at cli_path opens the vault and no
// install is asked for.
func TestSecretsAuthChecksTheVaultThroughTheCLIPathCLI(t *testing.T) {
	t.Parallel()

	runLog := filepath.Join(t.TempDir(), "configured-runs")
	configured := stageCLIPathBW(t, bwFakeSettings{Version: hostNewerVersion, RunLog: runLog})

	home := pullConfig(t)
	setCLIPath(t, home, configured)

	installer := newFakeInstaller(t)

	code, _, stderr := runWithInstaller(t, installer, emptyPath(t), secretsCmd, authSubcmd, flagDirArg, home)
	if code != cli.ExitOK {
		t.Fatalf("exit = %d, want ok\nstderr: %s", code, stderr)
	}

	if runs := countStatusRuns(t, runLog); runs != 1 {
		t.Fatalf("the cli_path CLI ran %s %d times, want once", bwStatusCmd, runs)
	}

	if len(installer.calls) != 0 {
		t.Fatalf("auth asked for %d installs, want none", len(installer.calls))
	}
}

// TestSecretsPullDecidesCLIPathByTheEffectiveUID covers cli_path on a pinned
// platform with no bw on PATH. A root run never starts the bw cli_path names,
// warns once naming the key, and installs and runs the verified copy instead.
// Any other account runs the configured bw.
func TestSecretsPullDecidesCLIPathByTheEffectiveUID(t *testing.T) {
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

			configuredLog := filepath.Join(t.TempDir(), "configured-runs")
			configured := stageCLIPathBW(t, bwFakeSettings{Version: hostNewerVersion, RunLog: configuredLog})

			home, env := envCredentialsHome(t)
			setCLIPath(t, home, configured)

			pinnedLog := filepath.Join(t.TempDir(), "pinned-runs")
			installer := newFakeInstaller(t)
			installer.settings.RunLog = pinnedLog

			code, stdout, stderr := runWithInstallAs(t, installer.install, testCase.uid, env,
				secretsCmd, pullSubcmd, flagDirArg, home)
			if code != cli.ExitOK {
				t.Fatalf("exit = %d, want ok\nstderr: %s", code, stderr)
			}

			if !strings.Contains(stdout, pullVarOne) {
				t.Fatalf("the pull did not render the vault fields:\n%s", stdout)
			}

			if testCase.wantConfigured {
				assertConfiguredRan(t, installer, configuredLog, stderr)

				return
			}

			assertRootPassedOver(t, configuredLog, stderr)
			installer.only()

			if runs := countStatusRuns(t, pinnedLog); runs != 1 {
				t.Fatalf("the verified copy ran %s %d times, want once", bwStatusCmd, runs)
			}
		})
	}
}

// TestSecretsPullOnAnUnpinnedPlatformIgnoresCLIPathAsRoot covers a root run
// where nothing is pinned and PATH has no bw. The bw cli_path names is never
// started, so the pull fails with the missing-CLI error after one warning that
// names the key.
func TestSecretsPullOnAnUnpinnedPlatformIgnoresCLIPathAsRoot(t *testing.T) {
	t.Parallel()

	configuredLog := filepath.Join(t.TempDir(), "configured-runs")
	configured := stageCLIPathBW(t, bwFakeSettings{Version: hostNewerVersion, RunLog: configuredLog})

	home, env := envCredentialsHome(t)
	setCLIPath(t, home, configured)

	installer := newFakeInstaller(t)

	code, _, stderr := runUnpinnedWithInstall(t, installer.install, rootUID, env,
		secretsCmd, pullSubcmd, flagDirArg, home)
	if code != cli.ExitFailure {
		t.Fatalf("exit = %d, want failure\nstderr: %s", code, stderr)
	}

	if reported := reportedError(t, stderr, pullLabel); !strings.Contains(reported, pathEnvKey) {
		t.Fatalf("the failure does not name %s: %q", pathEnvKey, reported)
	}

	assertRootPassedOver(t, configuredLog, stderr)

	if len(installer.calls) != 0 {
		t.Fatalf("the pull asked for %d installs, want none", len(installer.calls))
	}
}

// assertConfiguredRan checks a run that used the bw cli_path names: it read
// the vault once, nothing was installed, and no warning named the key.
func assertConfiguredRan(t *testing.T, installer *fakeInstaller, configuredLog, stderr string) {
	t.Helper()

	if runs := countStatusRuns(t, configuredLog); runs != 1 {
		t.Fatalf("the cli_path CLI ran %s %d times, want once", bwStatusCmd, runs)
	}

	if len(installer.calls) != 0 {
		t.Fatalf("the pull asked for %d installs, want none", len(installer.calls))
	}

	if warnings := countLinesWith(linesNaming(stderr, cliPathKey), warnLevel); warnings != 0 {
		t.Fatalf("%d warnings name %s, want none:\n%s", warnings, cliPathKey, stderr)
	}
}

// assertRootPassedOver checks a root run that left cli_path alone: the bw it
// names never started, not even for its version, and exactly one warning named
// the key.
func assertRootPassedOver(t *testing.T, configuredLog, stderr string) {
	t.Helper()

	if !neverRan(t, configuredLog) {
		t.Fatalf("a root run started the cli_path CLI: %v", runLogLines(t, configuredLog))
	}

	if warnings := countLinesWith(linesNaming(stderr, cliPathKey), warnLevel); warnings != 1 {
		t.Fatalf("%d warnings name %s, want one:\n%s", warnings, cliPathKey, stderr)
	}
}

// TestSecretsPullAsRootPassesOverACLIPathTheAccessRuleWouldRefuse proves the
// root rule comes before the access rule. A root run with a cli_path that names
// a file with no execute permission is not stopped: it warns once about the
// key, and the verified copy is installed and reads the vault.
func TestSecretsPullAsRootPassesOverACLIPathTheAccessRuleWouldRefuse(t *testing.T) {
	t.Parallel()

	home, env := envCredentialsHome(t)
	setCLIPath(t, home, noExecuteCLIPath(t))

	pinnedLog := filepath.Join(t.TempDir(), "pinned-runs")
	installer := newFakeInstaller(t)
	installer.settings.RunLog = pinnedLog

	code, stdout, stderr := runWithInstallAs(t, installer.install, rootUID, env,
		secretsCmd, pullSubcmd, flagDirArg, home)
	if code != cli.ExitOK {
		t.Fatalf("exit = %d, want ok\nstderr: %s", code, stderr)
	}

	if warnings := countLinesWith(linesNaming(stderr, cliPathKey), warnLevel); warnings != 1 {
		t.Fatalf("%d warnings name %s, want one:\n%s", warnings, cliPathKey, stderr)
	}

	installer.only()

	if runs := countStatusRuns(t, pinnedLog); runs != 1 {
		t.Fatalf("the verified copy ran %s %d times, want once", bwStatusCmd, runs)
	}

	if !strings.Contains(stdout, pullVarOne) {
		t.Fatalf("the pull did not render the vault fields:\n%s", stdout)
	}
}
