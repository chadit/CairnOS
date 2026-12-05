//go:build integration

package integration_test

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/oklog/ulid/v2"

	"github.com/chadit/CairnOS/internal/store"
	"github.com/chadit/CairnOS/internal/store/postgres"
	"github.com/chadit/CairnOS/internal/store/storetest"
	"github.com/chadit/CairnOS/tests/integration"
)

// openStore opens a store in its own Postgres schema off the shared container,
// matching the per-case isolation the sqlite backend gets from a temp file. The
// schema is a fresh lowercased ULID; cleanup drops it and closes the pool.
func openStore(t *testing.T) *postgres.Store {
	t.Helper()

	ctx := t.Context()
	schema := "cairnos_store_test_" + strings.ToLower(ulid.Make().String())

	db, err := postgres.OpenSchema(ctx, integration.DSN(t), schema)
	if err != nil {
		t.Fatalf("open postgres store: %v", err)
	}

	t.Cleanup(func() {
		dropCtx := context.WithoutCancel(ctx)

		if dropErr := postgres.DropSchema(dropCtx, db, schema); dropErr != nil {
			t.Errorf("drop test schema: %v", dropErr)
		}

		if closeErr := db.Close(); closeErr != nil {
			t.Errorf("close postgres store: %v", closeErr)
		}
	})

	return db
}

// TestStoreConformance runs the behavioral spec shared with the sqlite backend
// (internal/store/storetest) against the live Postgres container.
func TestStoreConformance(t *testing.T) {
	t.Parallel()

	storetest.RunConformance(t, &storetest.Suites{
		Runs:        storetest.RunSuite(openStore),
		Approvals:   storetest.ApprovalSuite(openStore),
		Governance:  storetest.GovernanceSuite(openStore),
		Suggestions: storetest.SuggestionSuite(openStore),
		Versions:    storetest.VersionSuite(openStore),
		Chat:        storetest.ChatSuite(openStore),
		Bridges:     storetest.BridgeSuite(openStore),
		Threads:     storetest.ThreadSuite(openStore),
	})
}

// TestOpenReAddsParentRunIDColumn proves the guarded ALTER upgrades a Postgres
// database created before replay: dropping runs.parent_run_id and reopening
// re-adds it (ADD COLUMN IF NOT EXISTS), and a child run with ParentRunID set
// then round-trips.
func TestOpenReAddsParentRunIDColumn(t *testing.T) {
	t.Parallel()

	ctx := t.Context()
	schema := "cairnos_replay_test_" + strings.ToLower(ulid.Make().String())

	db, err := postgres.OpenSchema(ctx, integration.DSN(t), schema)
	if err != nil {
		t.Fatalf("open store: %v", err)
	}

	t.Cleanup(func() {
		dropCtx := context.WithoutCancel(ctx)

		if dropErr := postgres.DropSchema(dropCtx, db, schema); dropErr != nil {
			t.Errorf("drop test schema: %v", dropErr)
		}

		if closeErr := db.Close(); closeErr != nil {
			t.Errorf("close store: %v", closeErr)
		}
	})

	// Simulate a database from before replay by dropping the column the ALTER
	// added, then reopen so the guarded ALTER re-adds it.
	if _, execErr := db.Pool().Exec(ctx, "ALTER TABLE runs DROP COLUMN parent_run_id"); execErr != nil {
		t.Fatalf("drop parent_run_id: %v", execErr)
	}

	reopened, err := postgres.OpenSchema(ctx, integration.DSN(t), schema)
	if err != nil {
		t.Fatalf("reopen store: %v", err)
	}

	t.Cleanup(func() {
		if closeErr := reopened.Close(); closeErr != nil {
			t.Errorf("close reopened store: %v", closeErr)
		}
	})

	const parentRunID = "run-parent"

	child := &store.Run{
		ID:           "run-child",
		WorkflowName: "alpha",
		WorkflowHash: "hash",
		Status:       store.RunPending,
		Trigger:      "replay",
		ParentRunID:  parentRunID,
		CreatedAt:    time.Now(),
	}
	if createRunErr := reopened.CreateRun(ctx, child); createRunErr != nil {
		t.Fatalf("create child run after reopen: %v", createRunErr)
	}

	got, err := reopened.GetRun(ctx, "run-child")
	if err != nil {
		t.Fatalf("get child run: %v", err)
	}

	if got.ParentRunID != parentRunID {
		t.Errorf("child parent_run_id = %q, want run-parent", got.ParentRunID)
	}
}

// The workflow the inputs_redacted upgrade case stores its runs under.
const (
	redactUpgradeWorkflow = "redact_upgrade"
	redactUpgradeHash     = "hash-redact-upgrade"
)

// TestOpenReAddsInputsRedactedColumn proves the guarded ALTER upgrades a
// Postgres database whose runs table predates inputs_redacted: dropping the
// column, writing a row without it, and reopening re-adds it with the old row
// read back as not redacted, and a run with InputsRedacted set round-trips.
func TestOpenReAddsInputsRedactedColumn(t *testing.T) {
	t.Parallel()

	ctx := t.Context()
	schema := "cairnos_redacted_test_" + strings.ToLower(ulid.Make().String())

	db, err := postgres.OpenSchema(ctx, integration.DSN(t), schema)
	if err != nil {
		t.Fatalf("open store: %v", err)
	}

	t.Cleanup(func() {
		dropCtx := context.WithoutCancel(ctx)

		if dropErr := postgres.DropSchema(dropCtx, db, schema); dropErr != nil {
			t.Errorf("drop test schema: %v", dropErr)
		}

		if closeErr := db.Close(); closeErr != nil {
			t.Errorf("close store: %v", closeErr)
		}
	})

	if _, execErr := db.Pool().Exec(ctx, "ALTER TABLE runs DROP COLUMN inputs_redacted"); execErr != nil {
		t.Fatalf("drop inputs_redacted: %v", execErr)
	}

	if _, execErr := db.Pool().Exec(ctx,
		`INSERT INTO runs (id, workflow_name, workflow_hash, workspace_id, status, inputs_json, trigger, created_at)
		 VALUES ('run-old', $1, $2, 'default', 'held', '{}', 'cli', now())`, redactUpgradeWorkflow, redactUpgradeHash); execErr != nil {
		t.Fatalf("seed pre-upgrade run: %v", execErr)
	}

	reopened, err := postgres.OpenSchema(ctx, integration.DSN(t), schema)
	if err != nil {
		t.Fatalf("reopen store: %v", err)
	}

	t.Cleanup(func() {
		if closeErr := reopened.Close(); closeErr != nil {
			t.Errorf("close reopened store: %v", closeErr)
		}
	})

	old, err := reopened.GetRun(ctx, "run-old")
	if err != nil || old.InputsRedacted {
		t.Fatalf("pre-upgrade run = %+v (%v), want it read back as not redacted", old, err)
	}

	redacted := &store.Run{ID: "run-redacted", WorkflowName: redactUpgradeWorkflow, WorkflowHash: redactUpgradeHash, Status: store.RunHeld, Trigger: "cli", InputsRedacted: true, CreatedAt: time.Now()}
	if createRunErr := reopened.CreateRun(ctx, redacted); createRunErr != nil {
		t.Fatalf("create redacted run after reopen: %v", createRunErr)
	}

	got, err := reopened.GetRun(ctx, redacted.ID)
	if err != nil || !got.InputsRedacted {
		t.Fatalf("redacted run after reopen = %+v (%v), want inputs_redacted set", got, err)
	}
}
