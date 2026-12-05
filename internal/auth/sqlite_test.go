package auth_test

import (
	"database/sql"
	"path/filepath"
	"testing"
	"time"

	"github.com/chadit/CairnOS/internal/auth"
	"github.com/chadit/CairnOS/internal/auth/authtest"
)

// TestSQLiteStoreConformance runs the one behavioral spec shared with the
// postgres backend (internal/auth/authtest): key CRUD, the denylist window,
// extend-not-shorten, sub-only lift, and expiry prune. Proving sqlite passes
// the same suite the postgres backend must pass is the point of the shared
// suite. The token and signing tests stay in token_test.go and key_test.go;
// those exercise the authenticator, not the store.
func TestSQLiteStoreConformance(t *testing.T) {
	t.Parallel()

	authtest.RunConformance(t, func(t *testing.T) auth.Store {
		t.Helper()

		return openTestStore(t)
	})
}

// teamWorkspace is a workspace other than the default, so a case can tell a
// recorded workspace from the column default.
const teamWorkspace = "teamA"

// TestSQLiteOpenUpgradesAnOldIssuedTable covers a database created before the
// ledger carried a workspace. Opening it adds the column, a row written before
// the upgrade reads as the default workspace, and a new row keeps its own.
func TestSQLiteOpenUpgradesAnOldIssuedTable(t *testing.T) {
	t.Parallel()

	path := filepath.Join(t.TempDir(), "auth.db")
	expires := baseTime().Add(time.Hour)

	old, err := sql.Open("sqlite", "file:"+path)
	if err != nil {
		t.Fatalf("open old database: %v", err)
	}

	// The auth_issued DDL as it stood before the workspace column.
	_, err = old.ExecContext(t.Context(), `CREATE TABLE auth_issued (
	    jti        TEXT PRIMARY KEY,
	    sub        TEXT NOT NULL DEFAULT '',
	    expires_at TIMESTAMP NOT NULL
	);
	INSERT INTO auth_issued (jti, sub, expires_at) VALUES ('jti-old', 'key-old', ?);`,
		expires.UTC().Format("2006-01-02T15:04:05.000000000Z"))
	if err != nil {
		t.Fatalf("build old auth_issued: %v", err)
	}

	if closeErr := old.Close(); closeErr != nil {
		t.Fatalf("close old database: %v", closeErr)
	}

	store, err := auth.OpenSQLite(path)
	if err != nil {
		t.Fatalf("OpenSQLite on an old database: %v", err)
	}

	t.Cleanup(func() { _ = store.Close() })

	oldRow, found, err := store.Issued(t.Context(), "jti-old")
	if err != nil || !found {
		t.Fatalf("Issued old row: found=%t err=%v", found, err)
	}

	if oldRow.Workspace != "default" {
		t.Fatalf("old row workspace = %q, want default", oldRow.Workspace)
	}

	fresh := auth.IssuedToken{JTI: "jti-new", Subject: "key-new", Workspace: teamWorkspace, Expires: expires}
	if recordErr := store.RecordIssued(t.Context(), fresh); recordErr != nil {
		t.Fatalf("RecordIssued after the upgrade: %v", recordErr)
	}

	newRow, found, err := store.Issued(t.Context(), "jti-new")
	if err != nil || !found {
		t.Fatalf("Issued new row: found=%t err=%v", found, err)
	}

	if newRow.Workspace != teamWorkspace {
		t.Fatalf("new row workspace = %q, want %s", newRow.Workspace, teamWorkspace)
	}
}
