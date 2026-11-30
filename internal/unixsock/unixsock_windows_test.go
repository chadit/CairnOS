//go:build windows

package unixsock_test

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/chadit/CairnOS/internal/unixsock"
)

// TestDirFailsWhenTheTempFolderIsTooDeep covers Windows, which has no /tmp to
// fall back to: the error names the limit and the deep folder keeps nothing.
func TestDirFailsWhenTheTempFolderIsTooDeep(t *testing.T) {
	deep := filepath.Join(t.TempDir(), strings.Repeat("d", 120))
	if err := os.Mkdir(deep, 0o700); err != nil {
		t.Fatalf("make the deep folder: %v", err)
	}

	t.Setenv("TMP", deep)

	_, err := unixsock.Dir("cairnos-", "plugin.sock")
	if !errors.Is(err, unixsock.ErrPathTooLong) {
		t.Fatalf("Dir error = %v, want ErrPathTooLong", err)
	}

	entries, err := os.ReadDir(deep)
	if err != nil {
		t.Fatalf("read %s: %v", deep, err)
	}

	if len(entries) != 0 {
		t.Errorf("%s still holds %d entries after Dir gave up", deep, len(entries))
	}
}
