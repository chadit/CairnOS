//go:build !windows

package bwinstall_test

import (
	"os"
	"os/user"
	"path/filepath"
	"strconv"
	"syscall"
	"testing"

	"github.com/chadit/CairnOS/internal/bwinstall"
)

// TestInstallRefusesAGroupWritableBinDirOfASharedGroup covers the group bit
// outside the user-private-group layout. A group with other members is another
// account that could swap the binary, so the exception does not reach it.
func TestInstallRefusesAGroupWritableBinDirOfASharedGroup(t *testing.T) {
	t.Parallel()

	opts := options(t, map[string]string{entryName: fakeScript}, "")

	dir := filepath.Dir(opts.Dest)
	requireSharedGroup(t, dir)

	if err := os.Chmod(dir, 0o775); err != nil {
		t.Fatalf("open the install directory to its group: %v", err)
	}

	_, err := bwinstall.Install(t.Context(), opts)
	assertCode(t, err, bwinstall.CodeBinDir)

	assertNothingLeftBehind(t, opts.Dest)
}

// requireSharedGroup skips unless the directory's group is something other
// than the account's own private group, which is the layout the refusal case
// is about. macOS gives a new directory its parent's group, often "staff".
func requireSharedGroup(t *testing.T, dir string) {
	t.Helper()

	info, err := os.Stat(dir)
	if err != nil {
		t.Fatalf("stat %s: %v", dir, err)
	}

	stat, isUnix := info.Sys().(*syscall.Stat_t)
	if !isUnix {
		t.Skipf("%s reports no Unix owner", dir)
	}

	current, err := user.Current()
	if err != nil {
		t.Skipf("cannot read the current account: %v", err)
	}

	group, err := user.LookupGroupId(strconv.FormatUint(uint64(stat.Gid), 10))
	if err != nil {
		t.Skipf("cannot read group %d: %v", stat.Gid, err)
	}

	if group.Name == current.Username {
		t.Skipf("%s belongs to the private group %q", dir, group.Name)
	}
}
