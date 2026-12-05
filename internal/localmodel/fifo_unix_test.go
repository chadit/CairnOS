//go:build unix

package localmodel_test

import (
	"errors"
	"net/http"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"github.com/chadit/CairnOS/internal/localmodel"
	"github.com/chadit/CairnOS/internal/nettest"
	"github.com/chadit/CairnOS/internal/rootfile"
)

// fifoBound is how long a FIFO case waits for the refusal. It comes back in
// milliseconds, and a blocked open would never come back at all.
const fifoBound = 30 * time.Second

// fifoResults sizes a case's result channel for its one send, so the reader
// never blocks when the case has already failed on the bound.
const fifoResults = 1

// stageFIFO makes a FIFO with no writer at path.
func stageFIFO(t *testing.T, path string) {
	t.Helper()

	if err := syscall.Mkfifo(path, 0o600); err != nil {
		t.Fatalf("mkfifo: %v", err)
	}
}

// awaitRefusal runs call and requires it to fail at once as not a regular
// file, rather than block on the FIFO.
func awaitRefusal(t *testing.T, call func() error) {
	t.Helper()

	done := make(chan error, fifoResults)

	go func() { done <- call() }()

	select {
	case err := <-done:
		if !errors.Is(err, rootfile.ErrNotRegular) {
			t.Fatalf("error = %v, want %v", err, rootfile.ErrNotRegular)
		}
	case <-time.After(fifoBound):
		t.Fatalf("still blocked on a FIFO after %s", fifoBound)
	}
}

// TestFetchRefusesAFIFOAtTheDestination proves a FIFO where the cached
// artifact should be fails Fetch at once, without a request, instead of
// hanging the hash.
func TestFetchRefusesAFIFOAtTheDestination(t *testing.T) {
	t.Parallel()

	dest := filepath.Join(t.TempDir(), "weights.gguf")
	stageFIFO(t, dest)

	var hits int

	server := nettest.New(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { hits++ }))
	art := localmodel.Artifact{Name: artifactName, URL: server.URL, SHA256: digestOf([]byte("weights"))}

	awaitRefusal(t, func() error {
		_, err := localmodel.Fetch(t.Context(), &art, dest, localmodel.FetchOptions{Client: server.Client()})

		return err
	})

	if hits != 0 {
		t.Errorf("server saw %d requests, want 0", hits)
	}
}

// TestExtractServerRefusesAFIFOArchive proves a FIFO where the release archive
// should be fails extraction at once in either format.
func TestExtractServerRefusesAFIFOArchive(t *testing.T) {
	t.Parallel()

	for _, testCase := range []struct {
		build *localmodel.Build
		name  string
	}{
		{name: formatTarball, build: posixBuild()},
		{name: formatZip, build: &localmodel.Build{Format: localmodel.FormatZip, Binary: localmodel.ServerBinaryWin}},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()

			archive := filepath.Join(t.TempDir(), "release-archive")
			stageFIFO(t, archive)

			extraction := localmodel.Extraction{Build: testCase.build, DestDir: filepath.Join(t.TempDir(), "runtime"), Limit: localmodel.MaxMemberBytes}

			awaitRefusal(t, func() error { return localmodel.ExtractServer(archive, extraction) })
		})
	}
}
