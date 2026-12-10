//go:build integration

package integration_test

import (
	"context"
	"strings"
	"sync"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/oklog/ulid/v2"

	"github.com/chadit/CairnOS/internal/vault"
	"github.com/chadit/CairnOS/internal/vault/vaulttest"
	"github.com/chadit/CairnOS/tests/integration"
)

// openVault opens a vault store in its own Postgres schema off the shared
// container, matching the per-case isolation the sqlite backend gets from a temp
// file. The schema is a fresh lowercased ULID; cleanup drops it.
func openVault(t *testing.T) *vault.Postgres {
	t.Helper()

	return openVaultSchema(t, "cairnos_vault_test_"+strings.ToLower(ulid.Make().String()))
}

// openVaultSchema opens a vault store in the named Postgres schema, creating
// it when missing; cleanup drops the schema and closes the store.
func openVaultSchema(t *testing.T, schema string) *vault.Postgres {
	t.Helper()

	ctx := t.Context()

	store, err := vault.OpenPostgresSchema(ctx, integration.DSN(t), schema)
	if err != nil {
		t.Fatalf("open postgres vault store: %v", err)
	}

	t.Cleanup(func() {
		dropCtx := context.WithoutCancel(ctx)

		if dropErr := vault.DropPostgresSchema(dropCtx, store, schema); dropErr != nil {
			t.Errorf("drop test schema: %v", dropErr)
		}

		if closeErr := store.Close(); closeErr != nil {
			t.Errorf("close postgres vault store: %v", closeErr)
		}
	})

	return store
}

// TestVaultConformance runs the behavioral spec shared with the sqlite backend
// against the live Postgres container, proving the two vault backends agree on
// graph traversal, backlink derivation, keyword search, and the semantic
// fallback flag.
func TestVaultConformance(t *testing.T) {
	t.Parallel()

	vaulttest.RunConformance(t, openVault)
}

// pgIDKeyedSchema is the vault schema as it stood while id alone was the
// documents key, the shape an older binary left in the database.
const pgIDKeyedSchema = `
CREATE TABLE documents (
    id           TEXT PRIMARY KEY,
    workspace_id TEXT NOT NULL DEFAULT 'default',
    title        TEXT NOT NULL,
    body         TEXT NOT NULL,
    tags_json    JSONB NOT NULL DEFAULT '[]',
    created_at   TIMESTAMPTZ NOT NULL,
    updated_at   TIMESTAMPTZ NOT NULL
);

CREATE INDEX idx_documents_workspace ON documents(workspace_id, created_at DESC);

CREATE INDEX idx_documents_fts ON documents
    USING GIN (to_tsvector('simple', title || ' ' || body));

CREATE TABLE document_links (
    workspace_id TEXT NOT NULL DEFAULT 'default',
    doc_id       TEXT NOT NULL,
    target_id    TEXT NOT NULL,
    PRIMARY KEY (workspace_id, doc_id, target_id)
);

CREATE INDEX idx_document_links_target ON document_links(workspace_id, target_id);
`

// seedPGIDKeyed creates schema holding the old vault tables and LegacySeed's
// rows through a plain connection, so the store's open finds an older
// database. Without arguments pgx sends the text as one simple query, so the
// SET applies to the statements after it.
func seedPGIDKeyed(t *testing.T, schema string) {
	t.Helper()

	ctx := t.Context()

	// The shared DSN carries pool_max_conns, which only the pool parser removes.
	// A plain connect would send it to the server as a setting it rejects.
	cfg, err := pgxpool.ParseConfig(integration.DSN(t))
	if err != nil {
		t.Fatalf("parse the seed connection address: %v", err)
	}

	conn, err := pgx.ConnectConfig(ctx, cfg.ConnConfig)
	if err != nil {
		t.Fatalf("connect to seed the old vault schema: %v", err)
	}

	defer func() {
		if closeErr := conn.Close(context.WithoutCancel(ctx)); closeErr != nil {
			t.Errorf("close seed connection: %v", closeErr)
		}
	}()

	quoted := pgx.Identifier{schema}.Sanitize()

	seed := "CREATE SCHEMA " + quoted + "; SET search_path TO " + quoted + ";" + pgIDKeyedSchema + vaulttest.LegacySeed
	if _, err := conn.Exec(ctx, seed); err != nil {
		t.Fatalf("seed the old vault schema: %v", err)
	}
}

// TestOpenPostgresSchemaMigratesIDKeyedDatabase opens a database written while
// ids were unique across workspaces. Documents, links, backlinks and keyword
// search must survive the move to the per-workspace key, the orphan link row
// must go, and other-team must be able to put the hub's id. A second open
// must find nothing left to do.
func TestOpenPostgresSchemaMigratesIDKeyedDatabase(t *testing.T) {
	t.Parallel()

	schema := "cairnos_vault_migrate_" + strings.ToLower(ulid.Make().String())
	seedPGIDKeyed(t, schema)

	vaulttest.CheckLegacyMigration(t, openVaultSchema(t, schema))
	vaulttest.CheckLegacyMigration(t, openVaultSchema(t, schema))
}

// TestOpenPostgresSchemaConcurrentOpensAllSucceedWithDataIntact opens one old
// database from several pools at once, the way nodes restarting together do.
// Every open must succeed, and the migrated data must be intact.
func TestOpenPostgresSchemaConcurrentOpensAllSucceedWithDataIntact(t *testing.T) {
	t.Parallel()

	const opens = 4

	ctx := t.Context()
	dsn := integration.DSN(t)
	schema := "cairnos_vault_race_" + strings.ToLower(ulid.Make().String())
	seedPGIDKeyed(t, schema)

	stores := make([]*vault.Postgres, opens)
	errs := make([]error, opens)

	var group sync.WaitGroup
	for idx := range opens {
		group.Go(func() {
			stores[idx], errs[idx] = vault.OpenPostgresSchema(ctx, dsn, schema)
		})
	}

	group.Wait()

	for idx, store := range stores {
		if store == nil {
			continue
		}

		t.Cleanup(func() {
			if dropErr := vault.DropPostgresSchema(context.WithoutCancel(ctx), store, schema); dropErr != nil {
				t.Errorf("drop test schema: %v", dropErr)
			}

			if closeErr := store.Close(); closeErr != nil {
				t.Errorf("close postgres vault store %d: %v", idx, closeErr)
			}
		})
	}

	for idx, err := range errs {
		if err != nil {
			t.Fatalf("concurrent open %d: %v", idx, err)
		}
	}

	vaulttest.CheckLegacyMigration(t, stores[0])
}
