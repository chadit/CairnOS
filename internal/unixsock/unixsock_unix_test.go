//go:build !windows

package unixsock_test

import (
	"errors"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/chadit/CairnOS/internal/unixsock"
)

const (
	socketName   = "plugin.sock"
	pluginPrefix = "cairnos-"
	tmpBase      = "/tmp"
)

// TestDirPrefersTMPDIRWhenTheSocketFits covers the everyday case: a TMPDIR
// short enough for the socket keeps the folder, so nothing moves to /tmp.
func TestDirPrefersTMPDIRWhenTheSocketFits(t *testing.T) {
	t.Setenv("TMPDIR", tmpBase)
	base := newDir(t, "")

	t.Setenv("TMPDIR", base)
	dir := newDir(t, pluginPrefix)

	if filepath.Dir(dir) != base {
		t.Fatalf("socket folder %s is not under TMPDIR %s", dir, base)
	}

	if !strings.HasPrefix(filepath.Base(dir), pluginPrefix) {
		t.Errorf("socket folder %s does not start with %q", dir, pluginPrefix)
	}

	assertPrivate(t, dir)
	assertBinds(t, filepath.Join(dir, socketName))
}

// TestDirFallsBackToTmpWhenTMPDIRIsTooDeep is the failure plugins hit before:
// a TMPDIR deep enough to push the socket past the limit. The folder lands in
// /tmp instead, just as private, and nothing is left under the deep TMPDIR.
func TestDirFallsBackToTmpWhenTMPDIRIsTooDeep(t *testing.T) {
	deep := deepDir(t)
	t.Setenv("TMPDIR", deep)

	dir := newDir(t, pluginPrefix)

	if filepath.Dir(dir) != tmpBase {
		t.Fatalf("socket folder %s is not under %s", dir, tmpBase)
	}

	assertPrivate(t, dir)
	assertBinds(t, filepath.Join(dir, socketName))
	assertEmpty(t, deep)
}

// TestDirReportsPathTooLongWhenNoFolderFits covers a socket name too long for
// any base: the error is ErrPathTooLong, and neither base keeps a folder.
func TestDirReportsPathTooLongWhenNoFolderFits(t *testing.T) {
	deep := deepDir(t)
	t.Setenv("TMPDIR", deep)

	prefix := "unixsock-no-fit-"

	_, err := unixsock.Dir(prefix, strings.Repeat("s", 200))
	if !errors.Is(err, unixsock.ErrPathTooLong) {
		t.Fatalf("Dir error = %v, want ErrPathTooLong", err)
	}

	assertEmpty(t, deep)

	left, err := filepath.Glob(filepath.Join(tmpBase, prefix+"*"))
	if err != nil {
		t.Fatalf("list %s: %v", tmpBase, err)
	}

	if len(left) != 0 {
		t.Errorf("folders left in %s: %v", tmpBase, left)
	}
}

// newDir calls unixsock.Dir and removes the folder when the test ends.
func newDir(t *testing.T, prefix string) string {
	t.Helper()

	dir, err := unixsock.Dir(prefix, socketName)
	if err != nil {
		t.Fatalf("Dir: %v", err)
	}

	t.Cleanup(func() {
		if err := os.RemoveAll(dir); err != nil {
			t.Errorf("remove %s: %v", dir, err)
		}
	})

	return dir
}

// deepDir makes a folder whose path alone leaves no room for a socket.
func deepDir(t *testing.T) string {
	t.Helper()

	deep := filepath.Join(t.TempDir(), strings.Repeat("d", 120))
	if err := os.Mkdir(deep, 0o700); err != nil {
		t.Fatalf("make the deep folder: %v", err)
	}

	return deep
}

// assertPrivate proves only this account can enter dir.
func assertPrivate(t *testing.T, dir string) {
	t.Helper()

	info, err := os.Stat(dir)
	if err != nil {
		t.Fatalf("stat %s: %v", dir, err)
	}

	if perm := info.Mode().Perm(); perm != 0o700 {
		t.Errorf("socket folder mode = %o, want 700", perm)
	}
}

// assertBinds proves a unix socket listens at path, which is what the length
// limit decides.
func assertBinds(t *testing.T, path string) {
	t.Helper()

	var config net.ListenConfig

	listener, err := config.Listen(t.Context(), "unix", path)
	if err != nil {
		t.Fatalf("bind %s: %v", path, err)
	}

	if err := listener.Close(); err != nil {
		t.Errorf("close the listener at %s: %v", path, err)
	}
}

// assertEmpty proves a folder Dir gave up on was removed.
func assertEmpty(t *testing.T, dir string) {
	t.Helper()

	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("read %s: %v", dir, err)
	}

	if len(entries) != 0 {
		t.Errorf("%s still holds %d entries after Dir moved on", dir, len(entries))
	}
}
