package postgres

import (
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/chadit/CairnOS/internal/store"
)

// sqlStateForeignKeyViolation is the SQLSTATE a write raises when a foreign key
// names a missing row, spelled out because pgconn reports it as a bare string.
const sqlStateForeignKeyViolation = "23503"

// errNoRows is pgx's "query returned no rows", aliased so the rest of the
// package classifies a missing row without importing pgx everywhere.
var errNoRows = pgx.ErrNoRows

// missingRunErr renders an action-write failure, folding in
// store.ErrRunNotFound when Postgres reports the foreign key to runs failed,
// the signal that the action names a run nothing created. The SQLSTATE is read
// here so callers classify the miss without importing pgconn.
func missingRunErr(runID, action string, err error) error {
	pgErr, ok := errors.AsType[*pgconn.PgError](err)
	if ok && pgErr.Code == sqlStateForeignKeyViolation {
		return fmt.Errorf("upsert action %s/%s: %w: %w", runID, action, store.ErrRunNotFound, err)
	}

	return fmt.Errorf("upsert action %s/%s: %w", runID, action, err)
}
