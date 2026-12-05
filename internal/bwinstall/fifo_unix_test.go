//go:build unix

package bwinstall_test

import (
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"github.com/chadit/CairnOS/internal/bwinstall"
)

// fifoBound is how long the FIFO case waits for the refusal. It comes back in
// milliseconds, and a blocked open would never come back at all.
const fifoBound = 30 * time.Second

// fifoResults sizes the result channel for its one send, so the reader never
// blocks when the case has already failed on the bound.
const fifoResults = 1

// TestFileDigestRefusesAFIFO covers a FIFO with no writer where the binary
// should be. Hashing it would hang the vault command, so it is a checksum
// failure at once.
func TestFileDigestRefusesAFIFO(t *testing.T) {
	t.Parallel()

	path := filepath.Join(t.TempDir(), "bw")

	if err := syscall.Mkfifo(path, 0o600); err != nil {
		t.Fatalf("mkfifo: %v", err)
	}

	done := make(chan error, fifoResults)

	go func() {
		_, err := bwinstall.FileDigest(path)
		done <- err
	}()

	select {
	case err := <-done:
		assertCode(t, err, bwinstall.CodeChecksum)
	case <-time.After(fifoBound):
		t.Fatalf("FileDigest was still blocked on a FIFO after %s", fifoBound)
	}
}
