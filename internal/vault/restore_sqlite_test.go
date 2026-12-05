package vault_test

import (
	"database/sql"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	cairnstore "github.com/chadit/CairnOS/internal/store"
	"github.com/chadit/CairnOS/internal/vault"
)

// schemaObject is one sqlite_master row the restore replays. columns holds a
// table's declared columns, quoted and comma separated; a rowid that no column
// aliases is not among them.
type schemaObject struct {
	kind    string
	name    string
	sql     string
	columns string
}

// readSchemaQuery lists the attached source database's schema in creation
// order. Automatic indexes have no SQL and come back with their table.
const readSchemaQuery = `SELECT m.type, m.name, m.sql, coalesce((
    SELECT group_concat('"' || replace(p.name, '"', '""') || '"', ', ' ORDER BY p.cid)
    FROM pragma_table_info(m.name, 'source') p
), '')
FROM source.sqlite_master m WHERE m.sql IS NOT NULL ORDER BY m.rowid`

func readSchema(t *testing.T, conn *sql.Conn) []schemaObject {
	t.Helper()

	rows, err := conn.QueryContext(t.Context(), readSchemaQuery)
	if err != nil {
		t.Fatalf("read source schema: %v", err)
	}

	defer func() { _ = rows.Close() }()

	var objects []schemaObject

	for rows.Next() {
		var object schemaObject
		if err := rows.Scan(&object.kind, &object.name, &object.sql, &object.columns); err != nil {
			t.Fatalf("read source schema row: %v", err)
		}

		objects = append(objects, object)
	}

	if err := rows.Err(); err != nil {
		t.Fatalf("read source schema: %v", err)
	}

	return objects
}

// isVirtualTable reports whether object is a virtual table, whose CREATE also
// creates the shadow tables that hold its index.
func isVirtualTable(object schemaObject) bool {
	return strings.HasPrefix(object.sql, "CREATE VIRTUAL TABLE")
}

// isRowTable reports whether object is an ordinary table, shadow tables
// included, whose rows the restore copies.
func isRowTable(object schemaObject) bool {
	return object.kind == "table" && !isVirtualTable(object)
}

// restoreScript loads every table's rows before any CREATE TRIGGER or CREATE
// INDEX runs, as a dump does, so loading the rows fires nothing. Virtual
// tables go first because they create their shadow tables. Rows are copied
// by declared column, because for INSERT ... SELECT * SQLite may copy the
// stored records with their rowids, which a dump does not do.
func restoreScript(objects []schemaObject) string {
	var virtuals, tables, copies, finals []string

	for _, object := range objects {
		quoted := `"` + strings.ReplaceAll(object.name, `"`, `""`) + `"`

		switch {
		case isVirtualTable(object):
			virtuals = append(virtuals, object.sql)
		case isRowTable(object):
			tables = append(tables, "CREATE TABLE IF NOT EXISTS "+strings.TrimPrefix(object.sql, "CREATE TABLE "))
			copies = append(copies,
				"DELETE FROM main."+quoted,
				"INSERT INTO main."+quoted+" SELECT "+object.columns+" FROM source."+quoted)
		default:
			finals = append(finals, object.sql)
		}
	}

	return strings.Join(slices.Concat(virtuals, tables, copies, finals), ";\n")
}

// dumpRestore copies the database at sourcePath into a new file at
// restoredPath the way a plain sqlite3 .dump and restore does. Each table's
// rows are copied by their declared columns, so a rowid that no column names
// is renumbered. The search index's shadow tables are copied as stored.
func dumpRestore(t *testing.T, sourcePath, restoredPath string) {
	t.Helper()

	ctx := t.Context()
	restored := openRawVault(t, restoredPath)

	defer func() { _ = restored.Close() }()

	conn, err := restored.Conn(ctx)
	if err != nil {
		t.Fatalf("take a restore connection: %v", err)
	}

	defer func() { _ = conn.Close() }()

	if _, err := conn.ExecContext(ctx, "ATTACH DATABASE ? AS source", sourcePath); err != nil {
		t.Fatalf("attach the source database: %v", err)
	}

	if _, err := conn.ExecContext(ctx, restoreScript(readSchema(t, conn))); err != nil {
		t.Fatalf("restore the source database: %v", err)
	}

	if _, err := conn.ExecContext(ctx, "DETACH DATABASE source"); err != nil {
		t.Fatalf("detach the source database: %v", err)
	}
}

// keywordHits runs a keyword search in workspace and returns each hit as
// "id: title", so a hit on the wrong row shows its title.
func keywordHits(t *testing.T, store *vault.SQLite, workspace, word string) []string {
	t.Helper()

	result, err := store.Query(cairnstore.ContextWithWorkspace(t.Context(), workspace), &vault.Query{Text: word})
	if err != nil {
		t.Fatalf("keyword %q in %s: %v", word, workspace, err)
	}

	hits := make([]string, 0, len(result.Documents))
	for idx := range result.Documents {
		hits = append(hits, result.Documents[idx].ID+": "+result.Documents[idx].Title)
	}

	return hits
}

// Words that each appear in one document of the restore test, so a keyword
// hit shows which row the index entry points at.
const (
	restoreWordHarbor  = "harbor"
	restoreWordOrchard = "orchard"
	restoreWordGlacier = "glacier"
)

// Ids and workspace of the restore test's documents. gapDocID is deleted
// before the dump, so the rowids that survive have a gap.
const (
	gapDocID         = "gap"
	sharedDocID      = "shared"
	restoreOtherTeam = "other-team"
)

// TestOpenSQLiteAfterDumpAndRestoreFindsEveryDocumentByKeyword restores a
// vault whose rowids have a gap, the way a plain dump and restore rebuilds
// it, and checks that keyword search still finds each document in its own
// workspace and nowhere else.
func TestOpenSQLiteAfterDumpAndRestoreFindsEveryDocumentByKeyword(t *testing.T) {
	t.Parallel()

	ctx := t.Context()
	dir := t.TempDir()
	sourcePath := filepath.Join(dir, "vault.db")

	source, err := vault.OpenSQLite(sourcePath)
	if err != nil {
		t.Fatalf("open source vault: %v", err)
	}

	puts := []struct {
		workspace string
		doc       vault.Document
	}{
		{workspace: cairnstore.DefaultWorkspace, doc: vault.Document{ID: gapDocID, Title: "removed row", Body: "deleted before the dump"}},
		{workspace: cairnstore.DefaultWorkspace, doc: vault.Document{ID: sharedDocID, Title: "default copy", Body: restoreWordHarbor + " cranes"}},
		{workspace: restoreOtherTeam, doc: vault.Document{ID: sharedDocID, Title: "other copy", Body: restoreWordOrchard + " rows"}},
		{workspace: cairnstore.DefaultWorkspace, doc: vault.Document{ID: "forecast", Title: "mountain forecast", Body: restoreWordGlacier + " melt"}},
	}

	for _, tt := range puts {
		if _, err := source.Put(cairnstore.ContextWithWorkspace(ctx, tt.workspace), &tt.doc); err != nil {
			t.Fatalf("put %s in %s: %v", tt.doc.ID, tt.workspace, err)
		}
	}

	if err := source.Delete(ctx, gapDocID); err != nil {
		t.Fatalf("delete %s: %v", gapDocID, err)
	}

	if err := source.Close(); err != nil {
		t.Fatalf("close source vault: %v", err)
	}

	restoredPath := filepath.Join(dir, "restored.db")
	dumpRestore(t, sourcePath, restoredPath)
	restored := openVaultAt(t, restoredPath)

	cases := []struct {
		workspace string
		word      string
		want      []string
	}{
		{workspace: cairnstore.DefaultWorkspace, word: restoreWordHarbor, want: []string{"shared: default copy"}},
		{workspace: restoreOtherTeam, word: restoreWordOrchard, want: []string{"shared: other copy"}},
		{workspace: cairnstore.DefaultWorkspace, word: restoreWordGlacier, want: []string{"forecast: mountain forecast"}},
		{workspace: cairnstore.DefaultWorkspace, word: restoreWordOrchard},
		{workspace: restoreOtherTeam, word: restoreWordHarbor},
	}

	for _, tt := range cases {
		if got := keywordHits(t, restored, tt.workspace, tt.word); !slices.Equal(got, tt.want) {
			t.Errorf("keyword %q in %s after restore = %v, want %v", tt.word, tt.workspace, got, tt.want)
		}
	}
}
