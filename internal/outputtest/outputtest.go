// Package outputtest holds SyncBuffer, the buffer a test hands to a logger or a
// child process when other goroutines write to it while the test reads. It sits
// apart from every domain's own test package because the webhook, bridge, and
// CLI suites all need it and none of them should import another's fixtures.
package outputtest

import (
	"bytes"
	"fmt"
	"sync"
)

// SyncBuffer is a mutex-guarded buffer for output that background goroutines
// write while a test reads it, such as a logger shared with workers and
// timers. The zero value is ready to use.
type SyncBuffer struct {
	buf bytes.Buffer
	mu  sync.Mutex
}

// Write appends data under the lock.
func (b *SyncBuffer) Write(data []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()

	written, err := b.buf.Write(data)
	if err != nil {
		return written, fmt.Errorf("sync buffer write: %w", err)
	}

	return written, nil
}

// String copies everything written so far under the lock.
func (b *SyncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()

	return b.buf.String()
}
