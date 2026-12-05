// Package rootfile opens the files CairnOS reads by name, under one rule: a
// read follows a link only when the target is something the reader may read
// anyway.
//
// Open, Read, ReadIn, and OpenIn confine a read to one directory. They open
// the file through an os.Root on that directory, so a relative link that stays
// in it is followed and the root refuses an absolute link or one that leads
// out. The opened handle must be a regular file, so a FIFO, a device, or a
// directory is refused, and the non-blocking open keeps a FIFO at the name
// from hanging the caller before that check runs. The directory is checked
// before its root is opened, since os.OpenRoot opens it without O_NONBLOCK
// and a FIFO there would hang the open.
//
// ReadInRefusingLinks is for a caller whose directory holds more than it may
// read. It refuses a link at the name wherever the link points.
//
// OpenFollowingLinks is for a file whose bytes are checked another way, such
// as against a pinned digest. It follows every link to wherever it leads and
// keeps only the regular-file check.
package rootfile

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"syscall"
)

// escapeText is the text of the error os.Root gives for a path that leads out
// of it. os keeps that sentinel unexported, so the text is the only handle on
// it, and the escape rows of the package tests pin it.
const escapeText = "path escapes from parent"

// Open opens name below root for reading, confined to root. A refusal names
// the path once and says why: a symlink is described by its target, and a
// file that is not a regular file by what it is.
func Open(root *os.Root, name string) (*os.File, error) {
	path := filepath.Join(root.Name(), name)

	// Windows defines O_NONBLOCK, has no FIFO to block on, and ignores the flag.
	file, err := root.OpenFile(name, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		pathErr, isPath := errors.AsType[*fs.PathError](err)

		switch {
		case !isPath:
			return nil, fmt.Errorf("open %s: %w", path, err)
		case pathErr.Err.Error() != escapeText:
			return nil, fmt.Errorf("open %s: %w", path, pathErr.Err)
		}

		// The target is named only when it alone explains the refusal. A link to
		// a sibling that is itself a link out would otherwise blame the sibling.
		target, linkErr := root.Readlink(name)
		climbs := target == ".." || strings.HasPrefix(target, ".."+string(filepath.Separator))

		switch {
		case linkErr == nil && filepath.IsAbs(target):
			return nil, fmt.Errorf("%s is a symlink to the absolute path %s: %w", path, target, ErrEscapes)
		case linkErr == nil && climbs:
			return nil, fmt.Errorf("%s is a symlink to %s, which climbs out with ..: %w", path, target, ErrEscapes)
		default:
			return nil, fmt.Errorf("%s leads out of its directory: %w", path, ErrEscapes)
		}
	}

	info, err := file.Stat()
	if err != nil {
		_ = file.Close()

		return nil, fmt.Errorf("check the opened file: %w", err)
	}

	if mode := info.Mode(); !mode.IsRegular() {
		_ = file.Close()

		kind := "an irregular file"

		switch {
		case mode.IsDir():
			kind = "a directory"
		case mode&fs.ModeNamedPipe != 0:
			kind = "a named pipe"
		case mode&fs.ModeSocket != 0:
			kind = "a socket"
		case mode&fs.ModeDevice != 0:
			kind = "a device"
		}

		return nil, fmt.Errorf("%s is %s: %w", path, kind, ErrNotRegular)
	}

	return file, nil
}

// Read reads name below root whole, confined to root.
func Read(root *os.Root, name string) ([]byte, error) {
	file, err := Open(root, name)
	if err != nil {
		return nil, err
	}

	defer func() { _ = file.Close() }()

	data, err := io.ReadAll(file)
	if err != nil {
		return nil, fmt.Errorf("read the file: %w", err)
	}

	return data, nil
}

// ReadIn reads name below dir, confined to dir. A missing dir reads as a
// missing file, so errors.Is(err, fs.ErrNotExist) holds for both.
func ReadIn(dir, name string) ([]byte, error) {
	file, err := OpenIn(dir, name)
	if err != nil {
		return nil, err
	}

	defer func() { _ = file.Close() }()

	data, err := io.ReadAll(file)
	if err != nil {
		return nil, fmt.Errorf("read the file: %w", err)
	}

	return data, nil
}

// OpenIn opens name below dir for reading, confined to dir, for a caller that
// streams the file rather than holding it whole. The file stays open after the
// root closes, and the caller closes it.
func OpenIn(dir, name string) (*os.File, error) {
	if info, err := os.Stat(dir); err == nil && !info.IsDir() {
		return nil, fmt.Errorf("open the directory holding %s: %s: %w", name, dir, ErrNotDirectory)
	}

	root, err := os.OpenRoot(dir)
	if err != nil {
		return nil, fmt.Errorf("open the directory holding %s: %w", name, err)
	}

	defer func() { _ = root.Close() }()

	return Open(root, name)
}

// ReadInRefusingLinks reads name below dir on Open's terms, and also refuses a
// link at name even when it stays in dir. Lstat sees the name before the open,
// and SameFile refuses whatever the open reached that Lstat did not see, such
// as a link swapped in between the two.
func ReadInRefusingLinks(dir, name string) ([]byte, error) {
	if info, err := os.Stat(dir); err == nil && !info.IsDir() {
		return nil, fmt.Errorf("open the directory holding %s: %s: %w", name, dir, ErrNotDirectory)
	}

	root, err := os.OpenRoot(dir)
	if err != nil {
		return nil, fmt.Errorf("open the directory holding %s: %w", name, err)
	}

	defer func() { _ = root.Close() }()

	path := filepath.Join(dir, name)

	seen, err := root.Lstat(name)
	if err != nil {
		return nil, fmt.Errorf("check the file: %w", err)
	}

	if seen.Mode()&fs.ModeSymlink != 0 {
		return nil, fmt.Errorf("%s is a symlink, and links are not followed here: %w", path, ErrNotRegular)
	}

	file, err := Open(root, name)
	if err != nil {
		return nil, err
	}

	defer func() { _ = file.Close() }()

	opened, err := file.Stat()
	if err != nil {
		return nil, fmt.Errorf("check the opened file: %w", err)
	}

	if !os.SameFile(seen, opened) {
		return nil, fmt.Errorf("%s changed between the check and the open: %w", path, ErrNotRegular)
	}

	data, err := io.ReadAll(file)
	if err != nil {
		return nil, fmt.Errorf("read the file: %w", err)
	}

	return data, nil
}

// OpenFollowingLinks follows every link in path to the file it names, wherever
// that is, and opens it for reading on the regular-file check alone.
func OpenFollowingLinks(path string) (*os.File, error) {
	resolved, err := filepath.EvalSymlinks(path)
	if err != nil {
		return nil, fmt.Errorf("follow links: %w", err)
	}

	return OpenIn(filepath.Dir(resolved), filepath.Base(resolved))
}
