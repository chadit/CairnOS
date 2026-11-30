// Package unixsock picks the folder a unix socket lives in. A socket path has
// to fit the platform's sun_path field, and a deep TMPDIR can push a folder
// under it past that limit, after which bind fails with EINVAL.
package unixsock

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"syscall"
)

// maxPathLen is the longest socket path bind accepts: the sun_path field less
// its terminating NUL, 103 bytes on darwin and the BSDs and 107 on linux and
// windows.
const maxPathLen = len(syscall.RawSockaddrUnix{}.Path) - 1

// Dir creates a fresh private folder for a socket named socketName and returns
// the folder's path. The caller removes the folder when the socket is done.
// It sits under os.TempDir when the socket path there fits, and otherwise
// under the platform's fallback.
func Dir(prefix, socketName string) (string, error) {
	dir, err := fitDir(os.TempDir(), prefix, socketName)
	if !errors.Is(err, ErrPathTooLong) {
		return dir, err
	}

	return fallback(prefix, socketName, err)
}

// fitDir creates a private folder under base and keeps it only when the socket
// path inside it fits. The real path is measured, so nothing assumes how long
// MkdirTemp's random part runs.
func fitDir(base, prefix, socketName string) (string, error) {
	dir, err := os.MkdirTemp(base, prefix)
	if err != nil {
		return "", fmt.Errorf("create a socket folder under %s: %w", base, err)
	}

	path := filepath.Join(dir, socketName)
	if len(path) <= maxPathLen {
		return dir, nil
	}

	if err := os.Remove(dir); err != nil {
		return "", fmt.Errorf("remove the socket folder %s that was too deep: %w", dir, err)
	}

	return "", fmt.Errorf("%w: %s is %d bytes, over the %d-byte limit", ErrPathTooLong, path, len(path), maxPathLen)
}
