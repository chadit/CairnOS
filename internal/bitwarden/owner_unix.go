//go:build unix

package bitwarden

import (
	"io/fs"
	"syscall"
)

// fileUID reports the account that owns a file, read off the stat the caller
// already took on the open descriptor.
func fileUID(info fs.FileInfo) (int, bool) {
	stat, isUnix := info.Sys().(*syscall.Stat_t)
	if !isUnix {
		return 0, false
	}

	return int(stat.Uid), true
}
