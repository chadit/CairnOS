// Package atomicfile replaces and creates files through a temp file in the same
// directory, so a reader never sees a half-written file. Replace renames over
// the old name, which swaps the directory entry: a symlink or hard link that
// stood there is replaced, never written through, so the file it reached keeps
// its bytes. Deciding who should own the new file is the caller's job; this
// package only applies the owner it is given.
package atomicfile

import (
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
)

// Mode is how a staged file is left: its permission bits, and the owner to set
// when Chown is true. The owner is set on the open file, so a link another
// account plants at the temp name is never followed.
type Mode struct {
	UID   int
	GID   int
	Perm  os.FileMode
	Chown bool
}

// Replace writes content to path through a temp file and a rename, so a
// failure part way leaves the previous file intact. The temp file is removed
// on every failure path. A rename that landed but whose directory could not be
// flushed is logged rather than failed, since the file is already in place.
func Replace(path string, content []byte, mode Mode, logger *slog.Logger) error {
	tempPath, err := Stage(path, content, mode)
	if err != nil {
		return err
	}

	if err := os.Rename(tempPath, path); err != nil {
		return errors.Join(fmt.Errorf("replace %s: %w", path, err), RemoveLeftover(tempPath))
	}

	if err := syncDir(filepath.Dir(path)); err != nil {
		logger.Warn("the rename landed but the directory was not flushed", "path", path, "error", err)
	}

	return nil
}

// Create publishes content at path only when nothing is there yet. The hard
// link fails on an existing name, so a file that appeared since the caller
// looked is kept rather than replaced, and the content is whole before the name
// exists.
func Create(path string, content []byte, perm os.FileMode, logger *slog.Logger) error {
	tempPath, err := Stage(path, content, Mode{Perm: perm})
	if err != nil {
		return err
	}

	var linkErr error

	if err := os.Link(tempPath, path); err != nil {
		linkErr = fmt.Errorf("create %s: %w", path, err)
	}

	if err := errors.Join(linkErr, RemoveLeftover(tempPath)); err != nil {
		return err
	}

	if err := syncDir(filepath.Dir(path)); err != nil {
		logger.Warn("the file landed but the directory was not flushed", "path", path, "error", err)
	}

	return nil
}

// Stage writes content to a fresh temp file beside path, named after it, leaves
// it as mode says, and returns its path, removing it again when the write
// fails.
func Stage(path string, content []byte, mode Mode) (string, error) {
	dir := filepath.Dir(path)

	temp, err := os.CreateTemp(dir, filepath.Base(path)+".*")
	if err != nil {
		return "", fmt.Errorf("create a temp file in %s: %w", dir, err)
	}

	if err := finishTempFile(temp, content, mode); err != nil {
		return "", errors.Join(err, RemoveLeftover(temp.Name()))
	}

	return temp.Name(), nil
}

// ExistingPerm returns the permission bits of the regular file at path, or
// fallback when there is none. A replace that should leave a file's mode as an
// in-place write would have passes this as its Mode.Perm. A symlink is not a
// regular file, so the link's own bits never become the new file's.
func ExistingPerm(path string, fallback os.FileMode) os.FileMode {
	info, err := os.Lstat(path)
	if err != nil || !info.Mode().IsRegular() {
		return fallback
	}

	return info.Mode().Perm()
}

// RemoveLeftover deletes a file an earlier or failed write may have left, where
// a file already gone is the usual case rather than a failure.
func RemoveLeftover(path string) error {
	if err := os.Remove(path); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("remove leftover %s: %w", path, err)
	}

	return nil
}

// syncDir flushes the directory entry the rename created, which is what makes
// the rename survive a crash now that the contents are already synced. A
// filesystem that refuses the call still has the file in place, so callers warn
// rather than fail.
func syncDir(dir string) error {
	root, err := os.OpenRoot(dir)
	if err != nil {
		return fmt.Errorf("open %s to flush the rename: %w", dir, err)
	}

	defer func() { _ = root.Close() }()

	handle, err := root.Open(".")
	if err != nil {
		return fmt.Errorf("open %s to flush the rename: %w", dir, err)
	}

	defer func() { _ = handle.Close() }()

	if err := handle.Sync(); err != nil {
		return fmt.Errorf("flush %s: %w", dir, err)
	}

	return nil
}

// finishTempFile writes the body, sets the mode and any owner, and closes, so
// Stage has one error path to clean up after. The close error is returned,
// because a close on a file written through can still report a failed flush.
// The chmod states the mode the caller asked for rather than inheriting
// os.CreateTemp's.
func finishTempFile(temp *os.File, content []byte, mode Mode) (err error) {
	defer func() {
		if closeErr := temp.Close(); closeErr != nil && err == nil {
			err = fmt.Errorf("close %s: %w", temp.Name(), closeErr)
		}
	}()

	if _, err := temp.Write(content); err != nil {
		return fmt.Errorf("write %s: %w", temp.Name(), err)
	}

	if err := temp.Chmod(mode.Perm); err != nil {
		return fmt.Errorf("set the mode of %s: %w", temp.Name(), err)
	}

	if mode.Chown {
		if err := temp.Chown(mode.UID, mode.GID); err != nil {
			return fmt.Errorf("keep the owner on %s: %w", temp.Name(), err)
		}
	}

	if err := temp.Sync(); err != nil {
		return fmt.Errorf("flush %s: %w", temp.Name(), err)
	}

	return nil
}
