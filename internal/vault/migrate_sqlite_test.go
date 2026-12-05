package vault_test

import (
	"database/sql"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/chadit/CairnOS/internal/vault"
	"github.com/chadit/CairnOS/internal/vault/vaulttest"
)

// idKeyedSchema is the vault schema as it stood while id alone was the
// documents key. Seeding through it gives a file like one an older binary
// left behind.
const idKeyedSchema = `
CREATE TABLE documents (
    id           TEXT PRIMARY KEY,
    workspace_id TEXT NOT NULL DEFAULT 'default',
    title        TEXT NOT NULL,
    body         TEXT NOT NULL,
    tags_json    TEXT NOT NULL DEFAULT '[]',
    created_at   TIMESTAMP NOT NULL,
    updated_at   TIMESTAMP NOT NULL
);

CREATE INDEX idx_documents_workspace ON documents(workspace_id, created_at DESC);

CREATE TABLE document_links (
    workspace_id TEXT NOT NULL DEFAULT 'default',
    doc_id       TEXT NOT NULL,
    target_id    TEXT NOT NULL,
    PRIMARY KEY (workspace_id, doc_id, target_id)
);

CREATE INDEX idx_document_links_target ON document_links(workspace_id, target_id);

CREATE VIRTUAL TABLE documents_fts USING fts5(
    title, body, tags, content='documents', content_rowid='rowid'
);

CREATE TRIGGER documents_fts_insert AFTER INSERT ON documents BEGIN
    INSERT INTO documents_fts(rowid, title, body, tags) VALUES (new.rowid, new.title, new.body, new.tags_json);
END;

CREATE TRIGGER documents_fts_delete AFTER DELETE ON documents BEGIN
    INSERT INTO documents_fts(documents_fts, rowid, title, body, tags) VALUES ('delete', old.rowid, old.title, old.body, old.tags_json);
END;

CREATE TRIGGER documents_fts_update AFTER UPDATE ON documents BEGIN
    INSERT INTO documents_fts(documents_fts, rowid, title, body, tags) VALUES ('delete', old.rowid, old.title, old.body, old.tags_json);
    INSERT INTO documents_fts(rowid, title, body, tags) VALUES (new.rowid, new.title, new.body, new.tags_json);
END;
`

// throwawayRow goes in before the legacy rows and is deleted after them, so
// the surviving rowids start at 2. A migration that renumbered the rows would
// move each one off the rowid its keyword index entry names.
const (
	insertThrowaway = `INSERT INTO documents (id, title, body, created_at, updated_at)
VALUES ('throwaway', 'throwaway', 'throwaway body', '2026-06-01T00:00:00.000000000Z', '2026-06-01T00:00:00.000000000Z')`
	deleteThrowaway = `DELETE FROM documents WHERE id = 'throwaway'`
)

// nullIDRow is a document the old key accepted and the new key cannot hold:
// SQLite lets a TEXT PRIMARY KEY column hold NULL, and the new id column is
// NOT NULL. Its copy fails after the migration has created documents_new, so
// the rollback has a table to undo.
const nullIDRow = `INSERT INTO documents (id, title, body, created_at, updated_at)
VALUES (NULL, 'no id', 'no id body', '2026-06-01T00:00:00.000000000Z', '2026-06-01T00:00:00.000000000Z')`

// Ids of LegacySeed's documents, as an older release's keyword search
// returns them.
const (
	seededHubID   = "legacy-hub"
	seededLeafID  = "legacy-leaf"
	seededOtherID = "legacy-other"
)

// oldReleasePut is the document upsert an older release runs. Its conflict
// target is id alone, which only the old key can answer.
const oldReleasePut = `INSERT INTO documents (id, workspace_id, title, body, tags_json, created_at, updated_at)
VALUES ('written-after', 'default', 'written after', 'zephyr gusts', '[]',
        '2026-06-02T00:00:00.000000000Z', '2026-06-02T00:00:00.000000000Z')
ON CONFLICT(id) DO UPDATE SET
    title = excluded.title, body = excluded.body, tags_json = excluded.tags_json,
    updated_at = excluded.updated_at`

// rawKeywordIDs runs a keyword search the way an older release does, through
// the index, and returns the ids it finds in id order.
func rawKeywordIDs(t *testing.T, db *sql.DB, word string) []string {
	t.Helper()

	rows, err := db.QueryContext(t.Context(),
		"SELECT id FROM documents WHERE rowid IN (SELECT rowid FROM documents_fts WHERE documents_fts MATCH ?) ORDER BY id", word)
	if err != nil {
		t.Fatalf("keyword %q: %v", word, err)
	}

	defer func() { _ = rows.Close() }()

	var ids []string

	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			t.Fatalf("keyword %q: read id: %v", word, err)
		}

		ids = append(ids, id)
	}

	if err := rows.Err(); err != nil {
		t.Fatalf("keyword %q: %v", word, err)
	}

	return ids
}

// openRawVault opens the database file without vault.OpenSQLite, so a test can
// stage and inspect states the store never writes. WAL matches the journal
// mode every older binary left the file in.
func openRawVault(t *testing.T, path string) *sql.DB {
	t.Helper()

	db, err := sql.Open("sqlite", "file:"+path+"?_pragma=journal_mode(WAL)")
	if err != nil {
		t.Fatalf("open raw vault database: %v", err)
	}

	return db
}

// seedIDKeyed writes the old schema, LegacySeed's rows and any extra
// statements through a raw connection, then closes it before the store opens
// the file.
func seedIDKeyed(t *testing.T, path string, extra ...string) {
	t.Helper()

	db := openRawVault(t, path)

	statements := append([]string{idKeyedSchema, insertThrowaway, vaulttest.LegacySeed, deleteThrowaway}, extra...)
	if _, err := db.ExecContext(t.Context(), strings.Join(statements, ";\n")); err != nil {
		t.Fatalf("seed old vault schema: %v", err)
	}

	if err := db.Close(); err != nil {
		t.Fatalf("close raw vault database: %v", err)
	}
}

// TestOpenSQLiteMigratesIDKeyedDatabase opens a database written while ids
// were unique across workspaces. Documents, links, backlinks and keyword
// search must survive the move to the per-workspace key, the orphan link row
// must go, and other-team must be able to put the hub's id. A second open
// must find nothing left to do.
func TestOpenSQLiteMigratesIDKeyedDatabase(t *testing.T) {
	t.Parallel()

	path := filepath.Join(t.TempDir(), "vault.db")
	seedIDKeyed(t, path)

	vaulttest.CheckLegacyMigration(t, openVaultAt(t, path))
	vaulttest.CheckLegacyMigration(t, openVaultAt(t, path))
}

// TestOpenSQLiteConcurrentOpensAllSucceedWithDataIntact opens one old database
// from several stores at once, the way a serve and a CLI command can start
// together. Every open must succeed, and the migrated data must be intact.
func TestOpenSQLiteConcurrentOpensAllSucceedWithDataIntact(t *testing.T) {
	t.Parallel()

	const opens = 4

	path := filepath.Join(t.TempDir(), "vault.db")
	seedIDKeyed(t, path)

	stores := make([]*vault.SQLite, opens)
	errs := make([]error, opens)

	var group sync.WaitGroup
	for idx := range opens {
		group.Go(func() {
			stores[idx], errs[idx] = vault.OpenSQLite(path)
		})
	}

	group.Wait()

	for idx, store := range stores {
		if store == nil {
			continue
		}

		t.Cleanup(func() {
			if err := store.Close(); err != nil {
				t.Errorf("close vault store %d: %v", idx, err)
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

// TestOpenSQLiteFailedMigrationLeavesOldDatabaseWorking stops the migration
// with a row the new key refuses. The open must fail, and an older release
// must still find every row by keyword and put a new one that keyword search
// finds. Once the bad row is gone, the next open migrates.
func TestOpenSQLiteFailedMigrationLeavesOldDatabaseWorking(t *testing.T) {
	t.Parallel()

	path := filepath.Join(t.TempDir(), "vault.db")
	seedIDKeyed(t, path, nullIDRow)

	if store, err := vault.OpenSQLite(path); err == nil {
		_ = store.Close()

		t.Fatal("open over a NULL id succeeded, want the migration to fail")
	}

	raw := openRawVault(t, path)
	t.Cleanup(func() { _ = raw.Close() })

	if _, err := raw.ExecContext(t.Context(), oldReleasePut); err != nil {
		t.Fatalf("put through the older release's upsert: %v", err)
	}

	keywordCases := []struct {
		word string
		want []string
	}{
		{word: "kafka", want: []string{seededHubID}},
		{word: "ledger", want: []string{seededOtherID}},
		{word: "legacy", want: []string{seededHubID, seededLeafID, seededOtherID}},
		{word: "zephyr", want: []string{"written-after"}},
	}

	for _, tt := range keywordCases {
		if got := rawKeywordIDs(t, raw, tt.word); !slices.Equal(got, tt.want) {
			t.Errorf("keyword %q after the failed open = %v, want %v", tt.word, got, tt.want)
		}
	}

	if _, err := raw.ExecContext(t.Context(), "DELETE FROM documents WHERE id IS NULL"); err != nil {
		t.Fatalf("remove the NULL id row: %v", err)
	}

	vaulttest.CheckLegacyMigration(t, openVaultAt(t, path))
}
