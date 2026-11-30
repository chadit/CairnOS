package nettest

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/chadit/CairnOS/internal/unixsock"
)

// socketFileName is short on purpose, since every byte of the path counts
// against the socket address limit.
const socketFileName = "socket"

// SocketPath returns a unix socket path in a fresh folder that the test's
// cleanup removes. On macOS a socket path must be shorter than 104 bytes, and
// t.TempDir adds up to 64 bytes of test name to a 49-byte TMPDIR, so bind fails
// with EINVAL. The folder comes from unixsock.Dir, as a plugin's does.
func SocketPath(t *testing.T) string {
	t.Helper()

	dir, err := unixsock.Dir("", socketFileName)
	if err != nil {
		t.Fatalf("make a socket directory: %v", err)
	}

	t.Cleanup(func() {
		if err := os.RemoveAll(dir); err != nil {
			t.Errorf("remove socket directory %s: %v", dir, err)
		}
	})

	return filepath.Join(dir, socketFileName)
}
