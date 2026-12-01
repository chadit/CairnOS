package cli_test

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/chadit/CairnOS/internal/bitwarden"
	"github.com/chadit/CairnOS/internal/bwinstall"
	"github.com/chadit/CairnOS/internal/cairnerr"
	"github.com/chadit/CairnOS/internal/cli"
)

// toolsDirPerm is the mode the directory CairnOS keeps its own bw in has to
// carry. Anyone who can write it can swap the binary that opens the vault.
const toolsDirPerm = 0o700

// imposterPerm makes the staged mismatch runnable, so a case that claims it was
// never executed is claiming something that could have happened.
const imposterPerm = 0o700

// renderedEnvFile is the file a pull writes into the home it was pointed at.
const renderedEnvFile = "secrets.env"

// pullLabel opens the line `secrets pull` prints when it fails, which is what
// sets that line apart from the log lines around it on stderr.
const pullLabel = "secrets pull"

// fetchRefusal is the failure the fake installer reports when a test needs the
// pinned copy to be out of reach.
const fetchRefusal = "the release could not be fetched"

// reportedError returns the failure a command printed under its own label. The
// log lines on the same stream can name other errors along the way, so a case
// about which failure the operator is told reads this line alone.
func reportedError(t *testing.T, stderr, label string) string {
	t.Helper()

	prefix := label + ": "

	for line := range strings.Lines(stderr) {
		if reported, found := strings.CutPrefix(line, prefix); found {
			return reported
		}
	}

	t.Fatalf("stderr carries no line starting %q:\n%s", prefix, stderr)

	return ""
}

// stageHostBW stages a bw on PATH reporting the version the case names, which
// is the value the resolver compares against the pin.
func stageHostBW(t *testing.T, fields map[string]string, version string) string {
	t.Helper()

	dir := t.TempDir()
	stageFakeBWAt(t, dir, fields, bwFakeSettings{Version: version})

	return dir
}

// emptyPath is an environment whose PATH holds nothing, so a case about a host
// with no bw is not answered by one this machine happens to have.
func emptyPath(t *testing.T) map[string]string {
	t.Helper()

	return pathEnv(t.TempDir())
}

// runPull runs `secrets pull` against home over env, with installs going to
// installer, and fails the case unless the pull succeeds.
func runPull(t *testing.T, installer *fakeInstaller, env map[string]string, home string) (string, string) {
	t.Helper()

	code, stdout, stderr := runWithInstaller(t, installer, env, secretsCmd, pullSubcmd, flagDirArg, home)
	if code != cli.ExitOK {
		t.Fatalf("exit = %d, want ok\nstderr: %s", code, stderr)
	}

	return stdout, stderr
}

// countStatusRuns reads a fake's run log and counts the times it ran status,
// the call every vault read opens with.
func countStatusRuns(t *testing.T, runLog string) int {
	t.Helper()

	body, err := os.ReadFile(runLog) // #nosec G304 -- the path is built by the test
	if err != nil {
		t.Fatalf("read the run log: %v", err)
	}

	var runs int

	for line := range strings.Lines(string(body)) {
		if strings.TrimSpace(line) == bwStatusCmd {
			runs++
		}
	}

	return runs
}

// treeOf lists every path under dir, relative to it, so a case can show what a
// command added to a directory without knowing where the code keeps things.
func treeOf(t *testing.T, dir string) []string {
	t.Helper()

	var paths []string

	err := filepath.WalkDir(dir, func(path string, _ fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}

		relative, relErr := filepath.Rel(dir, path)
		if relErr != nil {
			return relErr
		}

		if relative != "." {
			paths = append(paths, relative)
		}

		return nil
	})
	if err != nil {
		t.Fatalf("walk %s: %v", dir, err)
	}

	return paths
}

// addedTo returns the paths in after that were not in before.
func addedTo(before, after []string) []string {
	return slices.DeleteFunc(slices.Clone(after), func(path string) bool { return slices.Contains(before, path) })
}

// dirListing returns the names in a directory, which is how a case shows that
// nothing was added beside the operator's own binary.
func dirListing(t *testing.T, dir string) []string {
	t.Helper()

	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("read %s: %v", dir, err)
	}

	names := make([]string, 0, len(entries))
	for _, entry := range entries {
		names = append(names, entry.Name())
	}

	slices.Sort(names)

	return names
}

// linkState describes a symlink without reading the binary behind it: what it
// points at, its mode, and when it was last written. A CairnOS that replaced
// the operator's bw would have to change one of the three.
func linkState(t *testing.T, path string) string {
	t.Helper()

	info, err := os.Lstat(path)
	if err != nil {
		t.Fatalf("stat %s: %v", path, err)
	}

	target, err := os.Readlink(path)
	if err != nil {
		t.Fatalf("read the link at %s: %v", path, err)
	}

	return target + " " + info.Mode().String() + " " + info.ModTime().String()
}

// assertOwnerOnly proves the directory holding path is closed to every other
// account, since anyone who can write it can swap the binary that opens the
// vault.
func assertOwnerOnly(t *testing.T, path string) {
	t.Helper()

	info, err := os.Stat(filepath.Dir(path))
	if err != nil {
		t.Fatalf("stat the directory of %s: %v", path, err)
	}

	if info.Mode().Perm() != toolsDirPerm {
		t.Fatalf("%s is mode %04o, want %04o", filepath.Dir(path), info.Mode().Perm(), toolsDirPerm)
	}
}

// TestSecretsPullRunsTheHostCLIWhenItIsNotBehindThePin is the case a host with
// its own package-managed bw is in. Refusing that binary or replacing it with an
// older pinned build is what this resolution order exists to stop.
func TestSecretsPullRunsTheHostCLIWhenItIsNotBehindThePin(t *testing.T) {
	t.Parallel()

	binDir := stageHostBW(t, bothFields(), hostNewerVersion)
	home := pullConfig(t)
	before := treeOf(t, home)
	installer := newFakeInstaller(t)

	stdout, stderr := runPull(t, installer, pathEnv(binDir), home)

	if !strings.Contains(stderr, filepath.Join(binDir, bwFakeName)) {
		t.Fatalf("the log does not name the host CLI as the one used:\n%s", stderr)
	}

	if len(installer.calls) != 0 {
		t.Fatalf("a host CLI that was used still made CairnOS ask for %d installs", len(installer.calls))
	}

	if added := addedTo(before, treeOf(t, home)); !slices.Equal(added, []string{renderedEnvFile}) {
		t.Fatalf("the pull added %v to the home, want only %s", added, renderedEnvFile)
	}

	if !strings.Contains(stdout, pullVarOne) {
		t.Fatalf("the pull did not render the vault fields:\n%s", stdout)
	}
}

// TestBitwardenVersionDecidesWhichCLIRuns is the comparison rule end to end.
// Components compare as numbers, a missing trailing one counts as zero, and
// anything that does not parse is treated as no answer at all. A host CLI that
// loses asks for one install of the pinned copy, which then reads the vault.
func TestBitwardenVersionDecidesWhichCLIRuns(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name     string
		version  string
		wantHost bool
	}{
		{name: "past the pin", version: "9999.12.31", wantHost: true},
		{name: "the pinned version itself", version: cli.PinnedBitwardenVersion(), wantHost: true},
		{name: "fewer components but still past the pin", version: "9999.12", wantHost: true},
		{name: "far behind the pin", version: "1970.1.1", wantHost: false},
		{name: "a pre-release suffix", version: "9999.12.31-beta", wantHost: false},
		{name: "not a version at all", version: "unreleased", wantHost: false},
		{name: "an empty version line", version: "", wantHost: false},
	}

	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()

			binDir := stageHostBW(t, bothFields(), testCase.version)
			installer := newFakeInstaller(t)

			_, stderr := runPull(t, installer, pathEnv(binDir), pullConfig(t))

			ranHost := strings.Contains(stderr, filepath.Join(binDir, bwFakeName))
			if ranHost != testCase.wantHost {
				t.Fatalf("host CLI used = %t, want %t\n%s", ranHost, testCase.wantHost, stderr)
			}

			wantInstalls := 1
			if testCase.wantHost {
				wantInstalls = 0
			}

			if len(installer.calls) != wantInstalls {
				t.Fatalf("the pull asked for %d installs, want %d", len(installer.calls), wantInstalls)
			}
		})
	}
}

// TestSecretsPullLeavesAnOlderHostCLIAlone is the failure this resolution order
// was written for. The operator's bw stays exactly where and what it was, and
// the older version is worked around with an installed copy rather than
// overwritten.
func TestSecretsPullLeavesAnOlderHostCLIAlone(t *testing.T) {
	t.Parallel()

	binDir := stageHostBW(t, bothFields(), "1970.1.1")
	installer := newFakeInstaller(t)

	hostBinary := filepath.Join(binDir, bwFakeName)
	before := linkState(t, hostBinary)
	staged := dirListing(t, binDir)

	stdout, stderr := runPull(t, installer, pathEnv(binDir), pullConfig(t))

	if installed := installer.only().Dest; !strings.Contains(stderr, installed) {
		t.Fatalf("the log does not name the installed copy %s as the one used:\n%s", installed, stderr)
	}

	if after := linkState(t, hostBinary); after != before {
		t.Fatalf("the host bw changed: %s, was %s", after, before)
	}

	if after := dirListing(t, binDir); !slices.Equal(after, staged) {
		t.Fatalf("the host bw directory holds %v, staged %v", after, staged)
	}

	if !strings.Contains(stdout, pullVarOne) {
		t.Fatalf("the pull did not render the vault fields:\n%s", stdout)
	}
}

// TestSecretsPullInstallsThePinnedCopyAndReadsTheVaultThroughIt covers a fresh
// box. With no bw on the host the pull asks for one install of the pinned copy,
// into an owner-only directory of its own, and the copy that install placed is
// the one that reads the vault.
func TestSecretsPullInstallsThePinnedCopyAndReadsTheVaultThroughIt(t *testing.T) {
	t.Parallel()

	runLog := filepath.Join(t.TempDir(), "runs")
	installer := newFakeInstaller(t)
	installer.settings.RunLog = runLog

	home := pullConfig(t)
	stdout, _ := runPull(t, installer, emptyPath(t), home)

	call := installer.only()
	if !call.Force || !strings.HasPrefix(call.Dest, home+string(filepath.Separator)) {
		t.Fatalf("install options = dest %s, force %t; want a forced install inside %s", call.Dest, call.Force, home)
	}

	assertOwnerOnly(t, call.Dest)

	if runs := countStatusRuns(t, runLog); runs != 1 {
		t.Fatalf("the installed copy ran %s %d times, want once", bwStatusCmd, runs)
	}

	if !strings.Contains(stdout, pullVarOne) {
		t.Fatalf("the pull did not render the vault fields:\n%s", stdout)
	}
}

// TestSecretsPullInstallsOnceAndTheNextPullReusesTheCopy covers the copy that
// stays installed. The second pull finds it still hashing to the pin, asks for
// no install, and reads the vault through the same copy again.
func TestSecretsPullInstallsOnceAndTheNextPullReusesTheCopy(t *testing.T) {
	t.Parallel()

	runLog := filepath.Join(t.TempDir(), "runs")
	installer := newFakeInstaller(t)
	installer.settings.RunLog = runLog

	home := pullConfig(t)
	env := emptyPath(t)

	runPull(t, installer, env, home)
	stdout, stderr := runPull(t, installer, env, home)

	installed := installer.only().Dest
	if !strings.Contains(stderr, installed) {
		t.Fatalf("the second pull's log does not name the installed copy %s:\n%s", installed, stderr)
	}

	if runs := countStatusRuns(t, runLog); runs != 2 {
		t.Fatalf("the installed copy ran %s %d times across two pulls, want twice", bwStatusCmd, runs)
	}

	if !strings.Contains(stdout, pullVarOne) {
		t.Fatalf("the second pull did not render the vault fields:\n%s", stdout)
	}
}

// TestSecretsPullRunsThePinnedCopyFromAnOwnerOnlyDirectory covers the copy
// CairnOS keeps for itself. An earlier pull installed it; the directory is then
// opened up, and the next pull runs the copy by its absolute path and closes the
// directory to every other account again.
func TestSecretsPullRunsThePinnedCopyFromAnOwnerOnlyDirectory(t *testing.T) {
	t.Parallel()

	installer := newFakeInstaller(t)
	home := pullConfig(t)
	env := pathEnv(stageHostBW(t, bothFields(), "1970.1.1"))

	runPull(t, installer, env, home)

	installed := installer.only().Dest
	if err := os.Chmod(filepath.Dir(installed), 0o755); err != nil {
		t.Fatalf("loosen the installed copy's directory: %v", err)
	}

	_, stderr := runPull(t, installer, env, home)

	if !strings.Contains(stderr, installed) {
		t.Fatalf("the log does not name the installed copy %s as the one used:\n%s", installed, stderr)
	}

	assertOwnerOnly(t, installed)
}

// TestSecretsPullReinstallsAKeptCopyThatNoLongerMatchesAndReadsThroughTheNew
// covers the copy CairnOS keeps going wrong. An earlier pull installed it, then
// something replaced it. Running it would hand the vault credentials to
// whatever is there, so the next pull asks for a reinstall, reads the vault
// through the new copy, and never runs the replacement.
func TestSecretsPullReinstallsAKeptCopyThatNoLongerMatchesAndReadsThroughTheNew(t *testing.T) {
	t.Parallel()

	installer := newFakeInstaller(t)
	home := pullConfig(t)
	env := emptyPath(t)

	runPull(t, installer, env, home)

	installed := installer.only().Dest
	marker := filepath.Join(t.TempDir(), "the-imposter-ran")

	if err := os.Remove(installed); err != nil {
		t.Fatalf("remove the installed copy: %v", err)
	}

	if err := os.WriteFile(installed, []byte("#!/bin/sh\ntouch "+marker+"\n"), imposterPerm); err != nil {
		t.Fatalf("replace the installed copy: %v", err)
	}

	stdout, _ := runPull(t, installer, env, home)

	if len(installer.calls) != 2 || !installer.calls[1].Force || installer.calls[1].Dest != installed {
		t.Fatalf("the pulls asked for %+v, want a second, forced install over %s", installer.calls, installed)
	}

	if _, err := os.Stat(marker); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("a copy that does not match the pin was executed (stat error %v)", err)
	}

	if !strings.Contains(stdout, pullVarOne) {
		t.Fatalf("the pull did not render the vault fields through the new copy:\n%s", stdout)
	}
}

// TestSecretsPullRetriesThroughThePinnedCopyWhenTheHostCLICannotRun covers a
// host bw that is new enough and still cannot do the job. The first call proves
// it, and an installed copy finishes the pull rather than failing the deploy.
func TestSecretsPullRetriesThroughThePinnedCopyWhenTheHostCLICannotRun(t *testing.T) {
	t.Parallel()

	binDir := t.TempDir()
	stageFakeBWAt(t, binDir, bothFields(), bwFakeSettings{Version: hostNewerVersion, FailStatus: true})

	installer := newFakeInstaller(t)

	stdout, stderr := runPull(t, installer, pathEnv(binDir), pullConfig(t))

	if !strings.Contains(stderr, filepath.Join(binDir, bwFakeName)) {
		t.Fatalf("the host CLI was never tried:\n%s", stderr)
	}

	if installed := installer.only().Dest; !strings.Contains(stderr, installed) {
		t.Fatalf("the installed copy %s did not pick the failed call up:\n%s", installed, stderr)
	}

	if !strings.Contains(stdout, pullVarOne) {
		t.Fatalf("the pull did not render the vault fields:\n%s", stdout)
	}
}

// TestSecretsPullReportsTheHostFailureWhenThePinnedCopyCannotBeHad covers the
// retry with nowhere to go. The install the retry asks for fails, and the
// failure the operator reads is the host CLI's own, since that is the binary
// they have to fix.
func TestSecretsPullReportsTheHostFailureWhenThePinnedCopyCannotBeHad(t *testing.T) {
	t.Parallel()

	binDir := t.TempDir()
	stageFakeBWAt(t, binDir, bothFields(), bwFakeSettings{Version: hostNewerVersion, FailStatus: true})

	installer := newFakeInstaller(t)
	installer.refusal = &cairnerr.Error{Code: bwinstall.CodeDownload, Message: fetchRefusal}

	home := pullConfig(t)

	code, _, stderr := runWithInstaller(t, installer, pathEnv(binDir), secretsCmd, pullSubcmd, flagDirArg, home)
	if code != cli.ExitFailure {
		t.Fatalf("exit = %d, want the host failure reported\nstderr: %s", code, stderr)
	}

	if reported := reportedError(t, stderr, pullLabel); !strings.Contains(reported, bitwarden.CodeStatus) {
		t.Fatalf("the reported failure is not the host CLI's own status failure: %q", reported)
	}

	if _, err := os.Stat(filepath.Join(home, renderedEnvFile)); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("a failed pull wrote the file (stat error %v)", err)
	}
}

// TestSecretsPullReportsAFailedInstallWhenTheHostHasNoCLI covers a fresh box
// whose install fails. With no other bw to fall back on, the pull reports the
// installer's own code and writes nothing.
func TestSecretsPullReportsAFailedInstallWhenTheHostHasNoCLI(t *testing.T) {
	t.Parallel()

	installer := newFakeInstaller(t)
	installer.refusal = &cairnerr.Error{Code: bwinstall.CodeDownload, Message: fetchRefusal}

	home := pullConfig(t)

	code, _, stderr := runWithInstaller(t, installer, emptyPath(t), secretsCmd, pullSubcmd, flagDirArg, home)
	if code != cli.ExitFailure {
		t.Fatalf("exit = %d, want the failed install reported\nstderr: %s", code, stderr)
	}

	if reported := reportedError(t, stderr, pullLabel); !strings.Contains(reported, bwinstall.CodeDownload) {
		t.Fatalf("the reported failure does not carry the installer's code: %q", reported)
	}

	if _, err := os.Stat(filepath.Join(home, renderedEnvFile)); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("a failed pull wrote the file (stat error %v)", err)
	}

	installer.only()
}

// TestSecretsPullFailsWhenItCannotMakeADirectoryForItsOwnCopy covers a CairnOS
// home this account cannot write, which is where the pinned copy's directory
// goes. The pull fails before it asks for any install, and names the home it
// could not write into.
func TestSecretsPullFailsWhenItCannotMakeADirectoryForItsOwnCopy(t *testing.T) {
	t.Parallel()

	requireNotRoot(t)

	installer := newFakeInstaller(t)
	home := pullConfig(t)

	if err := os.Chmod(home, 0o500); err != nil {
		t.Fatalf("close the home to writes: %v", err)
	}

	// Opened again before t.TempDir removes it.
	t.Cleanup(func() {
		if err := os.Chmod(home, toolsDirPerm); err != nil {
			t.Errorf("open the home again: %v", err)
		}
	})

	code, _, stderr := runWithInstaller(t, installer, emptyPath(t), secretsCmd, pullSubcmd, flagDirArg, home)
	if code != cli.ExitFailure {
		t.Fatalf("exit = %d, want the pull to fail\nstderr: %s", code, stderr)
	}

	if reported := reportedError(t, stderr, pullLabel); !strings.Contains(reported, home) {
		t.Fatalf("the failure does not name the home %s: %q", home, reported)
	}

	if len(installer.calls) != 0 {
		t.Fatalf("a pull with nowhere to put the copy asked for %d installs, want none", len(installer.calls))
	}
}

// TestSecretsPullReinstallsAKeptCopyItCannotRead covers a kept copy whose
// digest cannot be checked because the file cannot be read. An earlier pull
// installed it and its mode was then taken away; the next pull asks for a
// second forced install and reads the vault through the new copy.
func TestSecretsPullReinstallsAKeptCopyItCannotRead(t *testing.T) {
	t.Parallel()

	// As root the mode does not stop the read, so the copy would be read and
	// refused for not matching, which is a different case.
	requireNotRoot(t)

	runLog := filepath.Join(t.TempDir(), "runs")
	installer := newFakeInstaller(t)
	installer.settings.RunLog = runLog

	home := pullConfig(t)
	env := emptyPath(t)

	runPull(t, installer, env, home)

	installed := installer.only().Dest

	// The installed copy is a link to this test binary. It is replaced with a
	// file of its own before its mode is taken away, so the test binary itself
	// stays readable.
	if err := os.Remove(installed); err != nil {
		t.Fatalf("remove the installed copy: %v", err)
	}

	if err := os.WriteFile(installed, []byte("a copy nobody can read"), 0o000); err != nil {
		t.Fatalf("stage an unreadable copy: %v", err)
	}

	stdout, _ := runPull(t, installer, env, home)

	if len(installer.calls) != 2 || !installer.calls[1].Force || installer.calls[1].Dest != installed {
		t.Fatalf("the pulls asked for %+v, want a second, forced install over %s", installer.calls, installed)
	}

	if runs := countStatusRuns(t, runLog); runs != 2 {
		t.Fatalf("the installed copies ran %s %d times across two pulls, want twice", bwStatusCmd, runs)
	}

	if !strings.Contains(stdout, pullVarOne) {
		t.Fatalf("the pull did not render the vault fields through the new copy:\n%s", stdout)
	}
}

// TestSecretsPullDoesNotRetryAPinnedCopyThatFails covers the end of the line. The
// host has no bw, so the installed copy is the first and only binary, and when
// it cannot reach the vault the pull reports that failure after one attempt
// instead of trying the same copy again.
func TestSecretsPullDoesNotRetryAPinnedCopyThatFails(t *testing.T) {
	t.Parallel()

	runLog := filepath.Join(t.TempDir(), "runs")
	installer := newFakeInstaller(t)
	installer.settings.FailStatus = true
	installer.settings.RunLog = runLog

	code, _, stderr := runWithInstaller(t, installer, emptyPath(t), secretsCmd, pullSubcmd, flagDirArg, pullConfig(t))
	if code != cli.ExitFailure {
		t.Fatalf("exit = %d, want the installed copy's failure reported\nstderr: %s", code, stderr)
	}

	if reported := reportedError(t, stderr, pullLabel); !strings.Contains(reported, bitwarden.CodeStatus) {
		t.Fatalf("the reported failure is not the installed copy's status failure: %q", reported)
	}

	if runs := countStatusRuns(t, runLog); runs != 1 {
		t.Fatalf("the installed copy ran %s %d times, want once", bwStatusCmd, runs)
	}

	installer.only()
}

// TestSecretsPullDoesNotRetryWhenTheVaultRefusesTheCredentials is the other half
// of that rule. A master password the vault rejects reads the same from any
// build, so a second attempt would cost a deploy another daemon for the same
// answer. An install here would succeed, so asking for none is the assertion.
func TestSecretsPullDoesNotRetryWhenTheVaultRefusesTheCredentials(t *testing.T) {
	t.Parallel()

	binDir := t.TempDir()
	stageFakeBWAt(t, binDir, bothFields(), bwFakeSettings{Version: hostNewerVersion, RefuseUnlock: true})

	installer := newFakeInstaller(t)

	code, _, stderr := runWithInstaller(t, installer, pathEnv(binDir), secretsCmd, pullSubcmd, flagDirArg, pullConfig(t))
	if code != cli.ExitFailure {
		t.Fatalf("exit = %d, want the refused unlock to fail\nstderr: %s", code, stderr)
	}

	if len(installer.calls) != 0 {
		t.Fatalf("a refused unlock fell back to %d installs of the pinned copy", len(installer.calls))
	}

	if reported := reportedError(t, stderr, pullLabel); !strings.Contains(reported, bitwarden.CodeUnlock) {
		t.Fatalf("the reported failure is not the refused unlock: %q", reported)
	}
}
