// Package symlinktest holds Link, the one way a test in this module creates a
// symlink. Windows lets an account create one only with Developer Mode on or
// the create-symbolic-link privilege, so a case that needs a link skips there
// instead of failing. It is its own package because the suites that need it
// share no other test helper.
package symlinktest

import (
	"os"
	"runtime"
	"testing"
)

// Link makes link point at target. On Windows a refused link skips the test;
// anywhere else it fails the test.
func Link(t *testing.T, target, link string) {
	t.Helper()

	err := os.Symlink(target, link)
	if err != nil && runtime.GOOS == "windows" {
		t.Skipf("symlink %s: %v; Windows creates symlinks only with Developer Mode on or the create-symbolic-link privilege", link, err)
	}

	if err != nil {
		t.Fatalf("symlink %s: %v", link, err)
	}
}
