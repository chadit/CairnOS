package sqlite

import (
	"errors"
	"fmt"

	sqlitedrv "modernc.org/sqlite"
	sqlite3 "modernc.org/sqlite/lib"

	"github.com/chadit/CairnOS/internal/store"
)

// missingRunErr renders an action-write failure, folding in
// store.ErrRunNotFound when sqlite reports the foreign key to runs failed, the
// signal that the action names a run nothing created. The result code is read
// here so callers classify the miss without importing modernc's error type.
func missingRunErr(runID, action string, err error) error {
	sqliteErr, ok := errors.AsType[*sqlitedrv.Error](err)
	if ok && sqliteErr.Code() == sqlite3.SQLITE_CONSTRAINT_FOREIGNKEY {
		return fmt.Errorf("upsert action %s/%s: %w: %w", runID, action, store.ErrRunNotFound, err)
	}

	return fmt.Errorf("upsert action %s/%s: %w", runID, action, err)
}
