//go:build unix

package rootfile_test

import (
	"errors"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"github.com/chadit/CairnOS/internal/rootfile"
	"github.com/chadit/CairnOS/internal/symlinktest"
)

// fifoBound is how long a FIFO case waits for the refusal. It comes back in
// milliseconds, and a blocked open would never come back at all.
const fifoBound = 30 * time.Second

// fifoResults sizes the result channel for the one send, so the reader never
// blocks when the case has already failed on the bound.
const fifoResults = 1

// The reads both FIFO cases run, named once so the two tables agree.
const (
	confinedRead      = "confined read"
	readRefusingLinks = "read refusing links"
)

// TestEveryReadRefusesAFIFOWithoutBlocking covers a FIFO with no writer at the
// name, reached directly or through a link. A blocking open would hang the
// caller for good, so each read must come back with a refusal that says what
// the file is.
func TestEveryReadRefusesAFIFOWithoutBlocking(t *testing.T) {
	t.Parallel()

	for _, testCase := range []struct {
		read func(dir string) error
		name string
	}{
		{name: confinedRead, read: func(dir string) error {
			_, err := rootfile.ReadIn(dir, "inbox.fifo")

			return err
		}},
		{name: readRefusingLinks, read: func(dir string) error {
			_, err := rootfile.ReadInRefusingLinks(dir, "inbox.fifo")

			return err
		}},
		{name: "read following a link", read: func(dir string) error {
			file, err := rootfile.OpenFollowingLinks(filepath.Join(dir, "inbox-link"))
			if err == nil {
				_ = file.Close()
			}

			return err
		}},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()

			dir := t.TempDir()

			if err := syscall.Mkfifo(filepath.Join(dir, "inbox.fifo"), 0o600); err != nil {
				t.Fatalf("mkfifo: %v", err)
			}

			symlinktest.Link(t, "inbox.fifo", filepath.Join(dir, "inbox-link"))

			done := make(chan error, fifoResults)

			go func() { done <- testCase.read(dir) }()

			select {
			case err := <-done:
				if !errors.Is(err, rootfile.ErrNotRegular) {
					t.Fatalf("error = %v, want %v", err, rootfile.ErrNotRegular)
				}

				assertMessage(t, err, "inbox.fifo", "is a named pipe: not a regular file")
			case <-time.After(fifoBound):
				t.Fatalf("the read was still blocked on a FIFO after %s", fifoBound)
			}
		})
	}
}

// TestEveryReadRefusesAFIFOWhereTheDirectoryShouldBe covers a FIFO at the
// directory a read is confined to. Opening it as a root would block with no
// writer, so each read refuses it at once as not a directory.
func TestEveryReadRefusesAFIFOWhereTheDirectoryShouldBe(t *testing.T) {
	t.Parallel()

	for _, testCase := range []struct {
		read func(dir string) error
		name string
	}{
		{name: confinedRead, read: func(dir string) error {
			_, err := rootfile.ReadIn(dir, "creds.json")

			return err
		}},
		{name: "confined open", read: func(dir string) error {
			file, err := rootfile.OpenIn(dir, "creds.json")
			if err == nil {
				_ = file.Close()
			}

			return err
		}},
		{name: readRefusingLinks, read: func(dir string) error {
			_, err := rootfile.ReadInRefusingLinks(dir, "creds.json")

			return err
		}},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()

			dir := filepath.Join(t.TempDir(), "provider")

			if err := syscall.Mkfifo(dir, 0o600); err != nil {
				t.Fatalf("mkfifo: %v", err)
			}

			done := make(chan error, fifoResults)

			go func() { done <- testCase.read(dir) }()

			select {
			case err := <-done:
				if !errors.Is(err, rootfile.ErrNotDirectory) {
					t.Fatalf("error = %v, want %v", err, rootfile.ErrNotDirectory)
				}
			case <-time.After(fifoBound):
				t.Fatalf("the read was still blocked on a FIFO directory after %s", fifoBound)
			}
		})
	}
}
