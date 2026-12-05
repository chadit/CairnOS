package scheduler_test

import (
	"fmt"
	"path/filepath"
	"testing"
	"time"

	"github.com/chadit/CairnOS/internal/scheduler"
)

// sqliteVariableLimit is SQLite's default cap on bound variables in one
// statement.
const sqliteVariableLimit = 32766

// TestSQLiteQueueLeasesBatchPastVariableLimit claims and renews more items than
// SQLite allows bound variables in one statement. Both calls used to bind one
// variable per id and failed with "too many SQL variables" past the limit.
func TestSQLiteQueueLeasesBatchPastVariableLimit(t *testing.T) {
	t.Parallel()

	queue := openQueueAt(t, filepath.Join(t.TempDir(), "queue.db"))
	total := sqliteVariableLimit + 1
	now := time.Now()

	for idx := range total {
		item := &scheduler.WorkItem{DedupKey: fmt.Sprintf("bulk-%d", idx), Payload: []byte(`{}`), AvailableAt: now}
		if _, err := queue.Enqueue(t.Context(), item); err != nil {
			t.Fatalf("enqueue item %d: %v", idx, err)
		}
	}

	claimed, err := queue.Claim(t.Context(), now.Add(time.Second), time.Minute, total)
	if err != nil {
		t.Fatalf("Claim(%d): %v", total, err)
	}

	if len(claimed) != total {
		t.Fatalf("Claim leased %d items, want %d", len(claimed), total)
	}

	ids := make([]string, 0, len(claimed))
	for idx := range claimed {
		ids = append(ids, claimed[idx].ID)
	}

	err = queue.Renew(t.Context(), ids, now.Add(time.Hour))
	if err != nil {
		t.Fatalf("Renew(%d ids): %v", len(ids), err)
	}

	// The claim's own lease has run out by this sweep and the renewed one has
	// not, so any item the renewal missed would come back as reclaimed.
	reclaimed, dead, err := queue.SweepExpired(t.Context(), now.Add(2*time.Minute), total)
	if err != nil {
		t.Fatalf("SweepExpired: %v", err)
	}

	if reclaimed != 0 || dead != 0 {
		t.Errorf("SweepExpired reclaimed %d and dead-lettered %d, want 0 and 0", reclaimed, dead)
	}
}
