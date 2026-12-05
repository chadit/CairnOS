package vault

import (
	"context"
	"database/sql"
	"fmt"
)

// sweepOrphanLinks deletes link rows whose source document is not in the
// link's workspace. An older release let one workspace overwrite another's
// document and keep its own link rows, which would read as phantom backlinks
// once ids are per workspace. A link may name an id with no document, so only
// the source is checked.
const sweepOrphanLinks = `DELETE FROM document_links WHERE NOT EXISTS (
    SELECT 1 FROM documents d
    WHERE d.workspace_id = document_links.workspace_id AND d.id = document_links.doc_id
)`

// documentsSeqProbe counts the documents table's seq column. Every released
// shape lacks it, and so does a (workspace_id, id) primary key shape that
// never shipped. The rebuild reads the same columns from each.
const documentsSeqProbe = "SELECT count(*) FROM pragma_table_info('documents') WHERE name = 'seq'"

// rebuildDocuments follows SQLite's documented order for changing a key:
// create, copy, drop, rename. The FTS index is keyed only by rowid, so the
// copy keeps every rowid as seq. The FTS 'rebuild' command cannot repair a
// renumbered table here, because the FTS column is tags while the content
// column is tags_json.
const rebuildDocuments = `
INSERT INTO documents_new (seq, id, workspace_id, title, body, tags_json, created_at, updated_at)
    SELECT rowid, id, workspace_id, title, body, tags_json, created_at, updated_at FROM documents;
DROP TABLE documents;
ALTER TABLE documents_new RENAME TO documents;
`

// migrateDocumentsKey moves a database created while ids were unique across
// workspaces onto the (workspace_id, id) key and the seq column. It runs in
// one transaction, so a failure or a killed process leaves the old table for
// the next open to retry. The change is one-way: an older binary's upsert
// names a conflict target the new table no longer has.
func migrateDocumentsKey(ctx context.Context, db *sql.DB) error {
	current, err := documentsHasSeq(db.QueryRowContext(ctx, documentsSeqProbe))
	if err != nil {
		return err
	}

	if current {
		return nil
	}

	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin documents key migration: %w", err)
	}
	defer rollback(tx)

	// Writing before reading takes the write lock first. A second process then
	// waits on busy_timeout, where a read first would fail with SQLITE_BUSY
	// when it tried to write after another writer committed.
	if _, createErr := tx.ExecContext(ctx, "CREATE TABLE documents_new "+documentsColumns); createErr != nil {
		return fmt.Errorf("create documents table with the workspace key: %w", createErr)
	}

	// Another process may have migrated while this one waited for the lock.
	current, err = documentsHasSeq(tx.QueryRowContext(ctx, documentsSeqProbe))
	if err != nil {
		return err
	}

	if current {
		return nil
	}

	if _, err := tx.ExecContext(ctx, rebuildDocuments); err != nil {
		return fmt.Errorf("rebuild documents with the workspace key: %w", err)
	}

	// The drop took the workspace index and the triggers with the old table.
	if _, err := tx.ExecContext(ctx, vaultSchema); err != nil {
		return fmt.Errorf("recreate documents index and search triggers: %w", err)
	}

	if _, err := tx.ExecContext(ctx, sweepOrphanLinks); err != nil {
		return fmt.Errorf("sweep orphan links: %w", err)
	}

	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit documents key migration: %w", err)
	}

	return nil
}

// documentsHasSeq reports whether the documents table has the seq column,
// read from one documentsSeqProbe row.
func documentsHasSeq(row *sql.Row) (bool, error) {
	var columns int

	if err := row.Scan(&columns); err != nil {
		return false, fmt.Errorf("read documents shape: %w", err)
	}

	return columns != 0, nil
}
