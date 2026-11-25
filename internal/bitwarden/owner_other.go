//go:build !unix

package bitwarden

import "io/fs"

// fileUID reports no owner off unix, where a file carries an ACL rather than a
// uid, so the owner check has nothing to compare.
func fileUID(fs.FileInfo) (int, bool) {
	return 0, false
}
