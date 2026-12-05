package atomicfile_test

import (
	"errors"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/chadit/CairnOS/internal/atomicfile"
)

// Fixture bodies and modes: the file a replace starts from and what it writes.
const (
	oldBody  = "old body\n"
	newBody  = "new body\n"
	oldPerm  = 0o600
	wantPerm = 0o640
)

// writeOld writes the starting body to name in dir and returns its path.
func writeOld(t *testing.T, dir, name string) string {
	t.Helper()

	path := filepath.Join(dir, name)
	if err := os.WriteFile(path, []byte(oldBody), oldPerm); err != nil {
		t.Fatalf("write %s: %v", path, err)
	}

	return path
}

// wantFile asserts path is a regular file holding body with perm.
func wantFile(t *testing.T, path, body string, perm os.FileMode) {
	t.Helper()

	info, err := os.Lstat(path)
	if err != nil {
		t.Fatalf("lstat %s: %v", path, err)
	}

	if !info.Mode().IsRegular() || info.Mode().Perm() != perm {
		t.Fatalf("%s mode = %v, want a regular file with %o", path, info.Mode(), perm)
	}

	got, err := os.ReadFile(path)
	if err != nil || string(got) != body {
		t.Fatalf("%s = %q, %v; want %q", path, got, err, body)
	}
}

// wantOnly asserts dir holds exactly names, so no temp file was left behind.
func wantOnly(t *testing.T, dir string, names ...string) {
	t.Helper()

	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("read %s: %v", dir, err)
	}

	got := make([]string, 0, len(entries))
	for _, entry := range entries {
		got = append(got, entry.Name())
	}

	slices.Sort(names)

	if !slices.Equal(got, names) {
		t.Fatalf("%s holds %v, want %v", dir, got, names)
	}
}

func TestReplaceWritesContentAndMode(t *testing.T) {
	t.Parallel()

	for _, existing := range []bool{false, true} {
		name := "new name"
		if existing {
			name = "existing file"
		}

		t.Run(name, func(t *testing.T) {
			t.Parallel()

			dir := t.TempDir()
			path := filepath.Join(dir, "workflow.toml")

			if existing {
				writeOld(t, dir, "workflow.toml")
			}

			if err := atomicfile.Replace(path, []byte(newBody), atomicfile.Mode{Perm: wantPerm}, slog.New(slog.DiscardHandler)); err != nil {
				t.Fatalf("replace: %v", err)
			}

			wantFile(t, path, newBody, wantPerm)
			wantOnly(t, dir, "workflow.toml")
		})
	}
}

// TestReplaceSwapsALinkForAFile covers a symlink and a hard link at the target.
// The rename replaces the name itself, so the file the link reached keeps its
// bytes and the name becomes a regular file with the new ones.
func TestReplaceSwapsALinkForAFile(t *testing.T) {
	t.Parallel()

	cases := []struct {
		link func(target, name string) error
		name string
	}{
		{name: "symlink", link: os.Symlink},
		{name: "hard link", link: os.Link},
	}

	for _, tt := range cases {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			outside := writeOld(t, t.TempDir(), "operator.toml")
			path := filepath.Join(t.TempDir(), "workflow.toml")

			if err := tt.link(outside, path); err != nil {
				t.Fatalf("link the target: %v", err)
			}

			if err := atomicfile.Replace(path, []byte(newBody), atomicfile.Mode{Perm: wantPerm}, slog.New(slog.DiscardHandler)); err != nil {
				t.Fatalf("replace: %v", err)
			}

			wantFile(t, outside, oldBody, oldPerm)
			wantFile(t, path, newBody, wantPerm)
		})
	}
}

// TestReplaceFailureKeepsTheOldFile forces the staged file to fail after it is
// written, through a chown to root that only root may make. The old file keeps
// its bytes and the temp file is gone.
func TestReplaceFailureKeepsTheOldFile(t *testing.T) {
	t.Parallel()

	if os.Geteuid() == 0 {
		t.Skip("root may chown to root, so the stage would not fail")
	}

	dir := t.TempDir()
	path := writeOld(t, dir, "workflow.toml")

	err := atomicfile.Replace(path, []byte(newBody), atomicfile.Mode{Perm: wantPerm, Chown: true}, slog.New(slog.DiscardHandler))
	if err == nil {
		t.Fatal("replace with a chown to root succeeded, want it refused")
	}

	wantFile(t, path, oldBody, oldPerm)
	wantOnly(t, dir, "workflow.toml")
}

// TestCreatePublishesOnlyANewName covers both answers Create gives: a new name
// gets the content and mode, and an existing one keeps its bytes, with no temp
// file left either way.
func TestCreatePublishesOnlyANewName(t *testing.T) {
	t.Parallel()

	t.Run("new name", func(t *testing.T) {
		t.Parallel()

		dir := t.TempDir()
		path := filepath.Join(dir, "credentials.env")

		if err := atomicfile.Create(path, []byte(newBody), wantPerm, slog.New(slog.DiscardHandler)); err != nil {
			t.Fatalf("create: %v", err)
		}

		wantFile(t, path, newBody, wantPerm)
		wantOnly(t, dir, "credentials.env")
	})

	t.Run("existing name", func(t *testing.T) {
		t.Parallel()

		dir := t.TempDir()
		path := writeOld(t, dir, "credentials.env")

		if err := atomicfile.Create(path, []byte(newBody), wantPerm, slog.New(slog.DiscardHandler)); !errors.Is(err, fs.ErrExist) {
			t.Fatalf("create over an existing file = %v, want fs.ErrExist", err)
		}

		wantFile(t, path, oldBody, oldPerm)
		wantOnly(t, dir, "credentials.env")
	})
}

// TestRemoveLeftover covers the two states a leftover can be in: present, which
// it removes, and already gone, which is the usual case and not an error.
func TestRemoveLeftover(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	path := writeOld(t, dir, "workflow.toml.123")

	if err := atomicfile.RemoveLeftover(path); err != nil {
		t.Fatalf("remove a present leftover: %v", err)
	}

	wantOnly(t, dir)

	if err := atomicfile.RemoveLeftover(path); err != nil {
		t.Fatalf("remove a leftover already gone = %v, want nil", err)
	}
}
