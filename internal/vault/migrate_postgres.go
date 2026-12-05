package vault

import (
	"context"
	"fmt"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// pgDocumentsKeyProbe names the documents primary key and counts its columns.
// The regclass cast follows search_path, so each schema probes its own table.
const pgDocumentsKeyProbe = `SELECT conname, cardinality(conkey) FROM pg_constraint
WHERE conrelid = 'documents'::regclass AND contype = 'p'`

// idOnlyKeyColumns is the documents key width in a database created while id
// alone was the key.
const idOnlyKeyColumns = 1

// applyPGSchema creates the vault tables and moves an older database onto the
// (workspace_id, id) key. OpenPostgres and OpenPostgresSchema both call it, so
// the integration tests reach the migration through the same path a node does.
func applyPGSchema(ctx context.Context, pool *pgxpool.Pool) error {
	if _, err := pool.Exec(ctx, pgVaultSchema); err != nil {
		return fmt.Errorf("run vault schema: %w", err)
	}

	return migratePGDocumentsKey(ctx, pool)
}

// migratePGDocumentsKey replaces an id-only documents key with (workspace_id,
// id). Postgres DDL is transactional, so a failure partway rolls back to the
// old key. The table lock makes a second node wait and then find the new key.
// lock_timeout bounds that wait: a queued exclusive lock holds up every later
// vault query, so a stuck migration fails the open instead.
func migratePGDocumentsKey(ctx context.Context, pool *pgxpool.Pool) error {
	_, columns, err := scanPGDocumentsKey(pool.QueryRow(ctx, pgDocumentsKeyProbe))
	if err != nil {
		return err
	}

	if columns != idOnlyKeyColumns {
		return nil
	}

	tx, err := pool.Begin(ctx)
	if err != nil {
		return fmt.Errorf("begin documents key migration: %w", err)
	}
	defer rollbackPG(ctx, tx)

	if _, timeoutErr := tx.Exec(ctx, "SET LOCAL lock_timeout = '10s'"); timeoutErr != nil {
		return fmt.Errorf("set documents key migration lock timeout: %w", timeoutErr)
	}

	if _, lockErr := tx.Exec(ctx, "LOCK TABLE documents IN ACCESS EXCLUSIVE MODE"); lockErr != nil {
		return fmt.Errorf("lock documents for key migration: %w", lockErr)
	}

	keyName, columns, err := scanPGDocumentsKey(tx.QueryRow(ctx, pgDocumentsKeyProbe))
	if err != nil {
		return err
	}

	if columns != idOnlyKeyColumns {
		return nil
	}

	if _, err := tx.Exec(ctx, "ALTER TABLE documents DROP CONSTRAINT "+pgx.Identifier{keyName}.Sanitize()); err != nil {
		return fmt.Errorf("drop id-only documents key: %w", err)
	}

	if _, err := tx.Exec(ctx,
		"ALTER TABLE documents ADD CONSTRAINT documents_pkey PRIMARY KEY (workspace_id, id)"); err != nil {
		return fmt.Errorf("add workspace documents key: %w", err)
	}

	if _, err := tx.Exec(ctx, sweepOrphanLinks); err != nil {
		return fmt.Errorf("sweep orphan links: %w", err)
	}

	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("commit documents key migration: %w", err)
	}

	return nil
}

// scanPGDocumentsKey reads one pgDocumentsKeyProbe row: the key's constraint
// name and its column count.
func scanPGDocumentsKey(row pgx.Row) (string, int, error) {
	var (
		keyName string
		columns int
	)

	if err := row.Scan(&keyName, &columns); err != nil {
		return "", 0, fmt.Errorf("read documents key: %w", err)
	}

	return keyName, columns, nil
}
