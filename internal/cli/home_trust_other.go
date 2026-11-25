//go:build !unix

package cli

import "io/fs"

// rootControls reports true off unix, where no run has effective uid 0, so a
// run is never restricted and the answer is never asked for.
func rootControls(fs.FileInfo) bool {
	return true
}
