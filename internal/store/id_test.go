package store_test

import (
	"testing"

	"github.com/chadit/CairnOS/internal/store"
)

// TestNewIDIsSortable checks NewID hands out the time-sortable ULIDs that
// "list recent runs" walks in order.
func TestNewIDIsSortable(t *testing.T) {
	t.Parallel()

	first := store.NewID()
	second := store.NewID()

	if first == second {
		t.Fatalf("NewID returned the same id twice: %s", first)
	}

	if first >= second {
		t.Fatalf("NewID ids not time-sortable: %s !< %s", first, second)
	}
}
