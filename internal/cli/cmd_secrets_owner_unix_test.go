//go:build unix

package cli_test

import (
	"bytes"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"

	"github.com/chadit/CairnOS/internal/cli"
)

// pinnedChainDepth is how many folders a root run's pinned copy sits under
// inside the system folder, counting the system folder itself: <system>,
// tools, bw and the version.
const pinnedChainDepth = 4

// ownerOf returns the uid that owns the entry at path, a link's own rather
// than its target's.
func ownerOf(t *testing.T, path string) int {
	t.Helper()

	info, err := os.Lstat(path)
	if err != nil {
		t.Fatalf("lstat %s: %v", path, err)
	}

	stat, isUnix := info.Sys().(*syscall.Stat_t)
	if !isUnix {
		t.Fatalf("%s carries no unix owner", path)
	}

	return int(stat.Uid)
}

// requireRoot skips a case that needs the suite to run as root for real, such
// as one that hands a file to another account, which only root can do.
func requireRoot(t *testing.T) {
	t.Helper()

	if os.Geteuid() != rootUID {
		t.Skip("needs a suite run as root, so another account's file can be staged")
	}
}

// anotherAccountsFile returns a file another account owns and that uid. A
// suite run as root makes one and hands it to normalUID. Any other suite uses
// /etc/hosts, which root owns on every unix host this runs on.
func anotherAccountsFile(t *testing.T) (string, int) {
	t.Helper()

	if os.Geteuid() == rootUID {
		path := filepath.Join(t.TempDir(), "theirs")
		writePullFile(t, path, untouchedContent)

		if err := os.Chown(path, normalUID, normalUID); err != nil {
			t.Fatalf("hand %s to uid %d: %v", path, normalUID, err)
		}

		return path, normalUID
	}

	const hosts = "/etc/hosts"
	if _, err := os.Stat(hosts); err != nil {
		t.Skipf("no %s to link to: %v", hosts, err)
	}

	return hosts, ownerOfTarget(t, hosts)
}

// ownerOfTarget returns the uid that owns what path resolves to.
func ownerOfTarget(t *testing.T, path string) int {
	t.Helper()

	resolved, err := filepath.EvalSymlinks(path)
	if err != nil {
		t.Fatalf("resolve %s: %v", path, err)
	}

	return ownerOf(t, resolved)
}

// assertClosedChain checks dir and the folders above it, depth in all, are
// folders only their owner may enter and that the account running the suite
// owns. Run as root, that proves the run left them root's.
func assertClosedChain(t *testing.T, dir string, depth int) {
	t.Helper()

	for range depth {
		info, err := os.Lstat(dir)
		if err != nil {
			t.Fatalf("lstat %s: %v", dir, err)
		}

		if !info.IsDir() || info.Mode().Perm()&0o077 != 0 {
			t.Fatalf("%s is %v, want a folder closed to other accounts", dir, info.Mode())
		}

		if owner := ownerOf(t, dir); owner != os.Geteuid() {
			t.Fatalf("%s belongs to uid %d, want uid %d, which made it", dir, owner, os.Geteuid())
		}

		dir = filepath.Dir(dir)
	}
}

// TestSecretsPullAsRootKeepsItsCopyOutOfTheHome covers a root run on a host
// whose CairnOS home already holds a copy that hashes to the pin. The run never
// starts that copy: it installs its own under the system folder, in folders
// closed to other accounts, runs that one, and adds nothing to the home but
// the env file.
func TestSecretsPullAsRootKeepsItsCopyOutOfTheHome(t *testing.T) {
	t.Parallel()

	home, env := envCredentialsHome(t)

	plantedLog := filepath.Join(t.TempDir(), "planted-runs")
	stageFakeBWAt(t, filepath.Join(home, "tools", bwFakeName, cli.PinnedBitwardenVersion()), bothFields(),
		bwFakeSettings{Version: cli.PinnedBitwardenVersion(), RunLog: plantedLog})

	before := treeOf(t, home)

	pinnedLog := filepath.Join(t.TempDir(), "pinned-runs")
	installer := newFakeInstaller(t)
	installer.settings.RunLog = pinnedLog

	code, stdout, stderr := runWithInstallAs(t, installer.install, rootUID, env,
		secretsCmd, pullSubcmd, flagDirArg, home)
	if code != cli.ExitOK {
		t.Fatalf("exit = %d, want ok\nstderr: %s", code, stderr)
	}

	dest := installer.only().Dest
	if strings.HasPrefix(dest, home+string(filepath.Separator)) {
		t.Fatalf("a root run installed its copy at %s, inside the CairnOS home", dest)
	}

	assertClosedChain(t, filepath.Dir(dest), pinnedChainDepth)

	if runs := countStatusRuns(t, pinnedLog); runs != 1 {
		t.Fatalf("the copy under the system folder ran %s %d times, want once", bwStatusCmd, runs)
	}

	if !neverRan(t, plantedLog) {
		t.Fatalf("a root run started the copy planted in the home: %v", runLogLines(t, plantedLog))
	}

	if added := addedTo(before, treeOf(t, home)); !slices.Equal(added, []string{renderedEnvFile}) {
		t.Fatalf("the root run added %v to the home, want only %s", added, renderedEnvFile)
	}

	if !strings.Contains(stdout, pullVarOne) {
		t.Fatalf("the pull did not render the vault fields:\n%s", stdout)
	}
}

// TestSecretsPullReplacesALinkAtItsTarget covers an env file that is a link to
// a file another account owns. The pull replaces the link with a file of its
// own account's, does not hand that file to the linked file's owner, and
// leaves the linked file as it was.
func TestSecretsPullReplacesALinkAtItsTarget(t *testing.T) {
	t.Parallel()

	theirs, theirUID := anotherAccountsFile(t)

	before, err := os.ReadFile(theirs) // #nosec G304 -- the path is built by the test
	if err != nil {
		t.Fatalf("read %s: %v", theirs, err)
	}

	home := pullConfig(t)
	target := filepath.Join(home, renderedEnvFile)

	if linkErr := os.Symlink(theirs, target); linkErr != nil {
		t.Fatalf("link %s: %v", target, linkErr)
	}

	runPull(t, newFakeInstaller(t), pathEnv(stageHostBW(t, bothFields(), hostNewerVersion)), home)

	info, err := os.Lstat(target)
	if err != nil {
		t.Fatalf("lstat %s: %v", target, err)
	}

	if !info.Mode().IsRegular() {
		t.Fatalf("%s is %v, want the link replaced by a file", target, info.Mode())
	}

	if owner := ownerOf(t, target); owner != os.Geteuid() || owner == theirUID {
		t.Fatalf("%s belongs to uid %d, want uid %d and not the linked file's %d", target, owner, os.Geteuid(), theirUID)
	}

	assertRendered(t, target)

	after, err := os.ReadFile(theirs) // #nosec G304 -- the path is built by the test
	if err != nil {
		t.Fatalf("read %s: %v", theirs, err)
	}

	if !bytes.Equal(after, before) {
		t.Fatalf("the pull wrote through the link into %s", theirs)
	}
}

// TestSecretsPullAsRootKeepsTheOwnerOfTheFileItReplaces covers root replacing
// an env file another account owns: the new file is handed to that account,
// as an in-place write would leave it. It needs a suite run as root, since
// only root can stage the file and hand the new one over.
func TestSecretsPullAsRootKeepsTheOwnerOfTheFileItReplaces(t *testing.T) {
	t.Parallel()
	requireRoot(t)

	home := pullConfig(t)
	target := filepath.Join(home, renderedEnvFile)
	writePullFile(t, target, untouchedContent)

	if err := os.Chown(target, normalUID, normalUID); err != nil {
		t.Fatalf("hand %s to uid %d: %v", target, normalUID, err)
	}

	runPull(t, newFakeInstaller(t), pathEnv(stageHostBW(t, bothFields(), hostNewerVersion)), home)

	if owner := ownerOf(t, target); owner != normalUID {
		t.Fatalf("%s belongs to uid %d, want uid %d, which owned the file it replaced", target, owner, normalUID)
	}

	info, err := os.Stat(target)
	if err != nil {
		t.Fatalf("stat %s: %v", target, err)
	}

	if perm := info.Mode().Perm(); perm != fs.FileMode(0o600) {
		t.Fatalf("%s is mode %04o, want 0600", target, perm)
	}

	assertRendered(t, target)
}

// TestSecretsPullAsRootReadsACredentialsFileRootOwns covers the accepted side
// of the owner rule: a root run reads a credentials file root owns and renders
// the pull. It needs a suite run as root, since only then do the fixtures
// belong to root.
func TestSecretsPullAsRootReadsACredentialsFileRootOwns(t *testing.T) {
	t.Parallel()
	requireRoot(t)

	home := pullConfig(t)

	code, _, stderr := runWithInstallAs(t, refuseInstall, rootUID,
		pathEnv(stageHostBW(t, bothFields(), hostNewerVersion)), secretsCmd, pullSubcmd, flagDirArg, home)
	if code != cli.ExitOK {
		t.Fatalf("exit = %d, want ok\nstderr: %s", code, stderr)
	}

	if owner := ownerOf(t, filepath.Join(home, credentialsFileName)); owner != rootUID {
		t.Fatalf("the credentials file belongs to uid %d, want root", owner)
	}

	assertRendered(t, filepath.Join(home, renderedEnvFile))
}

// relinkConfig replaces home's config.toml with a link to a copy of it outside
// the home and returns the link's path and its target.
func relinkConfig(t *testing.T, home string) (string, string) {
	t.Helper()

	link := filepath.Join(home, cli.ConfigFileName)
	target := filepath.Join(t.TempDir(), cli.ConfigFileName)

	body, err := os.ReadFile(link) // #nosec G304 -- the path is built by the test
	if err != nil {
		t.Fatalf("read the staged config: %v", err)
	}

	writePullFile(t, target, string(body))

	if err := os.Remove(link); err != nil {
		t.Fatalf("clear the config for the link: %v", err)
	}

	if err := os.Symlink(target, link); err != nil {
		t.Fatalf("link the config: %v", err)
	}

	return link, target
}

// restrictionCase stages one way a home's control can be split, as root, so a
// root run against it is or is not restricted.
type restrictionCase struct {
	stage      func(t *testing.T, home string)
	name       string
	restricted bool
}

// restrictionCases are the ways a home a suite run as root made can come under
// another account's control, beside the one where it stays root's.
func restrictionCases() []restrictionCase {
	handTo := func(t *testing.T, path string, chown func(string, int, int) error) {
		t.Helper()

		if err := chown(path, normalUID, normalUID); err != nil {
			t.Fatalf("hand %s to uid %d: %v", path, normalUID, err)
		}
	}

	chmod := func(t *testing.T, path string, mode fs.FileMode) {
		t.Helper()

		if err := os.Chmod(path, mode); err != nil {
			t.Fatalf("chmod %s: %v", path, err)
		}
	}

	return []restrictionCase{
		{name: "a home root controls", stage: func(*testing.T, string) {}},
		{name: "a home another account owns", restricted: true, stage: func(t *testing.T, home string) {
			t.Helper()
			handTo(t, home, os.Chown)
		}},
		{name: "a home others may write", restricted: true, stage: func(t *testing.T, home string) {
			t.Helper()
			chmod(t, home, 0o777)
		}},
		{name: "a config another account owns", restricted: true, stage: func(t *testing.T, home string) {
			t.Helper()
			handTo(t, filepath.Join(home, cli.ConfigFileName), os.Chown)
		}},
		{name: "a config the group may write", restricted: true, stage: func(t *testing.T, home string) {
			t.Helper()
			chmod(t, filepath.Join(home, cli.ConfigFileName), 0o620)
		}},
		{name: "a config link another account owns", restricted: true, stage: func(t *testing.T, home string) {
			t.Helper()

			link, _ := relinkConfig(t, home)
			handTo(t, link, os.Lchown)
		}},
		{name: "a root link to another account's config", restricted: true, stage: func(t *testing.T, home string) {
			t.Helper()

			_, target := relinkConfig(t, home)
			handTo(t, target, os.Chown)
		}},
		{name: "a tools folder another account owns", restricted: true, stage: func(t *testing.T, home string) {
			t.Helper()

			tools := filepath.Join(home, "tools")
			if err := os.Mkdir(tools, 0o700); err != nil {
				t.Fatalf("make %s: %v", tools, err)
			}

			handTo(t, tools, os.Chown)
		}},
	}
}

// TestSecretsPullAsRootIsRestrictedByWhoControlsTheHome covers how a root run
// decides it is restricted, through the one key every case sets: env_file,
// naming a file outside the home. A home only root controls honors it with no
// warning. Any other account owning or able to write the home or its config,
// a link there included, makes the run write the default and warn once.
func TestSecretsPullAsRootIsRestrictedByWhoControlsTheHome(t *testing.T) {
	t.Parallel()
	requireRoot(t)

	for _, testCase := range restrictionCases() {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()

			home := pullConfig(t)
			named := filepath.Join(t.TempDir(), "elsewhere.env")
			setBitwardenKey(t, home, envFileKey, named)
			testCase.stage(t, home)

			code, _, stderr := runWithInstallAs(t, refuseInstall, rootUID,
				pathEnv(stageHostBW(t, bothFields(), hostNewerVersion)), secretsCmd, pullSubcmd, flagDirArg, home)
			if code != cli.ExitOK {
				t.Fatalf("exit = %d, want ok\nstderr: %s", code, stderr)
			}

			written, skipped, wantWarnings := named, filepath.Join(home, renderedEnvFile), 0
			if testCase.restricted {
				written, skipped, wantWarnings = skipped, named, 1
			}

			assertRendered(t, written)
			assertNotRendered(t, skipped)

			if warnings := countLinesWith(linesNaming(stderr, envFileKey), warnLevel); warnings != wantWarnings {
				t.Fatalf("%d warnings name %s, want %d:\n%s", warnings, envFileKey, wantWarnings, stderr)
			}
		})
	}
}

// TestSecretsPullAsRootOfAHomeRootControlsHonorsEveryKey covers a root-only
// install, such as one under /root/.cairnos, with no bw on PATH. Every path
// key is honored as on any other run: the bw cli_path names reads the vault,
// the credentials come from the file credentials_file names, the named env
// file is written, and no key draws a warning.
func TestSecretsPullAsRootOfAHomeRootControlsHonorsEveryKey(t *testing.T) {
	t.Parallel()
	requireRoot(t)

	home := pullConfig(t)

	credentials := filepath.Join(t.TempDir(), credentialsFileName)
	if err := os.Rename(filepath.Join(home, credentialsFileName), credentials); err != nil {
		t.Fatalf("move the credentials out of the home: %v", err)
	}

	configuredLog := filepath.Join(t.TempDir(), "configured-runs")
	named := filepath.Join(t.TempDir(), "elsewhere.env")

	setBitwardenKey(t, home, credentialsFileKey, credentials)
	setBitwardenKey(t, home, envFileKey, named)
	setCLIPath(t, home, stageCLIPathBW(t, bwFakeSettings{Version: hostNewerVersion, RunLog: configuredLog}))

	installer := newFakeInstaller(t)

	code, _, stderr := runWithInstallAs(t, installer.install, rootUID, emptyPath(t),
		secretsCmd, pullSubcmd, flagDirArg, home)
	if code != cli.ExitOK {
		t.Fatalf("exit = %d, want ok\nstderr: %s", code, stderr)
	}

	if runs := countStatusRuns(t, configuredLog); runs != 1 {
		t.Fatalf("the cli_path CLI ran %s %d times, want once", bwStatusCmd, runs)
	}

	if len(installer.calls) != 0 {
		t.Fatalf("the pull asked for %d installs, want none", len(installer.calls))
	}

	assertRendered(t, named)
	assertNotRendered(t, filepath.Join(home, renderedEnvFile))

	for _, key := range []string{cliPathKey, envFileKey, credentialsFileKey} {
		if warnings := countLinesWith(linesNaming(stderr, key), warnLevel); warnings != 0 {
			t.Fatalf("%d warnings name %s, want none:\n%s", warnings, key, stderr)
		}
	}
}

// TestSecretsPullAsRootOfAHomeRootControlsKeepsTheCopyThere covers the same
// install with no bw anywhere: the verified copy is installed under the home,
// as on any other run, not under the system folder.
func TestSecretsPullAsRootOfAHomeRootControlsKeepsTheCopyThere(t *testing.T) {
	t.Parallel()
	requireRoot(t)

	home := pullConfig(t)
	installer := newFakeInstaller(t)

	code, _, stderr := runWithInstallAs(t, installer.install, rootUID, emptyPath(t),
		secretsCmd, pullSubcmd, flagDirArg, home)
	if code != cli.ExitOK {
		t.Fatalf("exit = %d, want ok\nstderr: %s", code, stderr)
	}

	if dest := installer.only().Dest; !strings.HasPrefix(dest, home+string(filepath.Separator)) {
		t.Fatalf("the copy went to %s, want it inside the home %s", dest, home)
	}
}

// TestSecretsAuthRestrictedRunLeavesALinkedConfigAlone covers config.toml as a
// link out of a home another account controls, and a root-owned chezmoi config
// with the keys, which only a suite run as root can stage. Without the rule,
// auth would write an edit through the link. With it, auth succeeds and the
// target stays byte for byte as it was.
func TestSecretsAuthRestrictedRunLeavesALinkedConfigAlone(t *testing.T) {
	t.Parallel()
	requireRoot(t)

	home, env := envCredentialsHome(t)
	maps.Copy(env, chezmoiHome(t, chezmoiBody()))

	link, target := relinkConfig(t, home)

	before, err := os.ReadFile(target) // #nosec G304 -- the path is built by the test
	if err != nil {
		t.Fatalf("read the link's target: %v", err)
	}

	code, _, stderr := runWithInstallAs(t, refuseInstall, rootUID, env, secretsCmd, authSubcmd, flagDirArg, home)
	if code != cli.ExitOK {
		t.Fatalf("exit = %d, want ok\nstderr: %s", code, stderr)
	}

	after, err := os.ReadFile(target) // #nosec G304 -- the path is built by the test
	if err != nil {
		t.Fatalf("read the link's target back: %v", err)
	}

	if !bytes.Equal(after, before) {
		t.Fatalf("auth rewrote the link's target:\n%s", after)
	}

	if info, err := os.Lstat(link); err != nil || info.Mode()&fs.ModeSymlink == 0 {
		t.Fatalf("config.toml is no longer the link (lstat error %v)", err)
	}
}

// TestSecretsPullAsRootOfAHomeRootControlsReadsAnotherAccountsCredentials
// covers an unrestricted root run whose credentials_file names a file another
// account owns, such as that user's own chezmoi config. Nothing is restricted
// against a home root controls, so the run reads the file as that account's
// own run would.
func TestSecretsPullAsRootOfAHomeRootControlsReadsAnotherAccountsCredentials(t *testing.T) {
	t.Parallel()
	requireRoot(t)

	home := pullConfig(t)

	theirs := filepath.Join(t.TempDir(), credentialsFileName)
	writePullFile(t, theirs, credentialsFixture())

	if err := os.Chown(theirs, normalUID, normalUID); err != nil {
		t.Fatalf("hand %s to uid %d: %v", theirs, normalUID, err)
	}

	setBitwardenKey(t, home, credentialsFileKey, theirs)

	code, _, stderr := runWithInstallAs(t, refuseInstall, rootUID,
		pathEnv(stageHostBW(t, bothFields(), hostNewerVersion)), secretsCmd, pullSubcmd, flagDirArg, home)
	if code != cli.ExitOK {
		t.Fatalf("exit = %d, want ok\nstderr: %s", code, stderr)
	}

	assertRendered(t, filepath.Join(home, renderedEnvFile))
}
