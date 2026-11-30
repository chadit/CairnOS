package store_test

import (
	"testing"

	"github.com/chadit/CairnOS/internal/store"
)

// TestMessageThreadStringNamesEveryPart pins the identity/target/key form both
// backends' bind and lookup errors name a thread by.
func TestMessageThreadStringNamesEveryPart(t *testing.T) {
	t.Parallel()

	thread := store.MessageThread{Identity: "ops", Target: "#usage", Key: "usage:build_box"}

	if got, want := thread.String(), "ops/#usage/usage:build_box"; got != want {
		t.Fatalf("String() = %q, want %q", got, want)
	}
}
