package nettest_test

import (
	"errors"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"testing"

	"github.com/chadit/CairnOS/internal/nettest"
)

var errRefused = errors.New("connection refused")

// TestUnreachableFailsLikeADial proves a client over Unreachable sees what a
// failed dial gives it: one *url.Error, added by http.Client, around a
// *net.OpError that carries the cause.
func TestUnreachableFailsLikeADial(t *testing.T) {
	t.Parallel()

	client := &http.Client{Transport: nettest.Unreachable(errRefused)}

	request, err := http.NewRequestWithContext(t.Context(), http.MethodGet, nettest.BaseURL, http.NoBody)
	if err != nil {
		t.Fatalf("build request: %v", err)
	}

	response, err := client.Do(request)
	if response != nil {
		_ = response.Body.Close()
	}

	if !errors.Is(err, errRefused) {
		t.Fatalf("Do over Unreachable: %v, want an error carrying the cause", err)
	}

	urlErr, isURL := errors.AsType[*url.Error](err)
	if !isURL {
		t.Fatalf("error %v is not a *url.Error", err)
	}

	if _, isOp := errors.AsType[*net.OpError](urlErr.Err); !isOp {
		t.Fatalf("url.Error wraps %T, want the *net.OpError a dial returns", urlErr.Err)
	}
}

// TestSocketPathBindsUnderALongTestName binds a socket at SocketPath from a
// subtest whose name alone would push a t.TempDir socket past the macOS limit.
// The parent's cleanup runs after the subtest's, so it is where the folder must
// already be gone.
func TestSocketPathBindsUnderALongTestName(t *testing.T) {
	t.Parallel()

	var path string

	t.Cleanup(func() {
		if path == "" {
			return
		}

		if _, err := os.Stat(filepath.Dir(path)); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("socket folder after its test ended: %v, want it removed", err)
		}
	})

	t.Run("a socket fixture with a long descriptive name", func(t *testing.T) {
		t.Parallel()

		path = nettest.SocketPath(t)

		listenConfig := net.ListenConfig{}

		listener, err := listenConfig.Listen(t.Context(), "unix", path)
		if err != nil {
			t.Fatalf("listen on %s: %v", path, err)
		}

		if err := listener.Close(); err != nil {
			t.Fatalf("close the listener: %v", err)
		}
	})
}
