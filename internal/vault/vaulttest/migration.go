package vaulttest

import (
	"slices"
	"testing"
	"time"

	cairnstore "github.com/chadit/CairnOS/internal/store"
	"github.com/chadit/CairnOS/internal/vault"
)

// LegacySeed writes rows the way a database from before ids were scoped to a
// workspace holds them. A backend's migration test runs it after creating that
// backend's old schema; the text is valid SQL on both backends. The last link
// row is an orphan: other-team's link from the default hub, left when an older
// release let other-team overwrite that hub.
const LegacySeed = `
INSERT INTO documents (id, workspace_id, title, body, tags_json, created_at, updated_at) VALUES
    ('legacy-leaf', 'default', 'legacy leaf', 'leaf body', '[]',
     '2026-06-01T00:00:00.000000000Z', '2026-06-01T00:00:00.000000000Z'),
    ('legacy-hub', 'default', 'legacy hub', 'kafka consumer lag on the hub', '["infra"]',
     '2026-06-01T00:00:00.000000000Z', '2026-06-01T00:00:00.000000000Z'),
    ('legacy-other', 'other-team', 'legacy other', 'ledger totals for the quarter', '[]',
     '2026-06-01T00:00:00.000000000Z', '2026-06-01T00:00:00.000000000Z');

INSERT INTO document_links (workspace_id, doc_id, target_id) VALUES
    ('default', 'legacy-hub', 'legacy-leaf'),
    ('default', 'legacy-hub', 'legacy-missing'),
    ('other-team', 'legacy-hub', 'legacy-other');
`

// Ids and titles LegacySeed writes. legacyMissingID is a link target with no
// document, which the migration must keep.
const (
	legacyHubID      = "legacy-hub"
	legacyHubTitle   = "legacy hub"
	legacyLeafID     = "legacy-leaf"
	legacyMissingID  = "legacy-missing"
	legacyOtherID    = "legacy-other"
	legacyOtherTitle = "legacy other"
)

// CheckLegacyMigration asserts what a store opened on LegacySeed's rows must
// show: each document, link, backlink and keyword match intact in its own
// workspace, the orphan link gone, and other-team able to put the hub's id
// beside the default copy and find it by keyword. A second pass on a reopened
// store shows that the second open changed nothing.
func CheckLegacyMigration(t *testing.T, store vault.Store) {
	t.Helper()

	other := cairnstore.ContextWithWorkspace(t.Context(), otherWorkspace)
	seededAt := time.Date(2026, time.June, 1, 0, 0, 0, 0, time.UTC)

	hub := get(t, store, legacyHubID)
	if hub.Title != legacyHubTitle || !slices.Equal(hub.Tags, []string{tagInfra}) || !hub.CreatedAt.Equal(seededAt) {
		t.Errorf("hub = %q / %v / %v, want the seeded title, tags and created_at", hub.Title, hub.Tags, hub.CreatedAt)
	}

	if want := []string{legacyLeafID, legacyMissingID}; !slices.Equal(hub.Links, want) {
		t.Errorf("hub links = %v, want %v", hub.Links, want)
	}

	if backlinks := get(t, store, legacyLeafID).Backlinks; !slices.Equal(backlinks, []string{legacyHubID}) {
		t.Errorf("leaf backlinks = %v, want [%s]", backlinks, legacyHubID)
	}

	if hits := hitSummary(queryIn(t.Context(), t, store, &vault.Query{Text: wordKafka})); !slices.Equal(hits, []string{hit(legacyHubID, legacyHubTitle)}) {
		t.Errorf("keyword %q = %v, want only the hub", wordKafka, hits)
	}

	if ids := queryIDs(t, store, &vault.Query{LinkedFrom: legacyHubID, Hops: 1}); !slices.Equal(ids, []string{legacyLeafID}) {
		t.Errorf("one hop from the hub = %v, want [%s]", ids, legacyLeafID)
	}

	if backlinks := getIn(other, t, store, legacyOtherID).Backlinks; len(backlinks) != 0 {
		t.Errorf("%s document backlinks = %v, want none: the orphan link row should be gone", otherWorkspace, backlinks)
	}

	if hits := hitSummary(queryIn(other, t, store, &vault.Query{Text: wordLedger})); !slices.Equal(hits, []string{hit(legacyOtherID, legacyOtherTitle)}) {
		t.Errorf("keyword %q in %s = %v, want only its own document", wordLedger, otherWorkspace, hits)
	}

	putIn(other, t, store, &vault.Document{ID: legacyHubID, Title: titleRenamed, Body: bodyRevised})

	if hits := hitSummary(queryIn(other, t, store, &vault.Query{Text: bodySecond})); !slices.Equal(hits, []string{hit(legacyHubID, titleRenamed)}) {
		t.Errorf("keyword %q in %s after its put = %v, want only its copy of the hub id", bodySecond, otherWorkspace, hits)
	}

	if kept := get(t, store, legacyHubID); kept.Title != legacyHubTitle || kept.Body != hub.Body {
		t.Errorf("default hub after %s put its id = %q / %q, want it unchanged", otherWorkspace, kept.Title, kept.Body)
	}

	if theirs := getIn(other, t, store, legacyHubID); theirs.Title != titleRenamed {
		t.Errorf("%s copy of the hub id = %q, want %q", otherWorkspace, theirs.Title, titleRenamed)
	}
}
