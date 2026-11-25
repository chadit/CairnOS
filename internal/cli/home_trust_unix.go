//go:build unix

package cli

import (
	"io/fs"
	"syscall"
)

// groupOrOtherWrite is the mode bits that let an account other than the owner
// change a file or a folder's entries.
const groupOrOtherWrite fs.FileMode = 0o022

// rootControls reports whether only root can change what info describes: root
// owns it and, unless it is a link, neither group nor others may write it. A
// link's own mode bits mean nothing, so only its owner counts.
func rootControls(info fs.FileInfo) bool {
	stat, isUnix := info.Sys().(*syscall.Stat_t)
	if !isUnix || stat.Uid != 0 {
		return false
	}

	return info.Mode()&fs.ModeSymlink != 0 || info.Mode().Perm()&groupOrOtherWrite == 0
}
