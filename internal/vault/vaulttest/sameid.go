package vaulttest

import (
	"errors"
	"slices"
	"testing"
	"time"

	cairnstore "github.com/chadit/CairnOS/internal/store"
	"github.com/chadit/CairnOS/internal/vault"
)

// sharedID is the explicit id both workspaces put in the same-id cases.
const sharedID = "shared-id"

// Fixture text for the other workspace's documents. wordLedger appears in no
// default-workspace document, so a keyword search that crosses workspaces
// shows up as an extra hit.
const (
	bodyLedger       = "ledger totals for the quarter"
	wordLedger       = "ledger"
	titleDefaultLeaf = "default leaf"
	titleOtherLeaf   = "other leaf"
)

// docIDs returns the ids of docs in order.
func docIDs(docs []vault.Document) []string {
	ids := make([]string, len(docs))
	for idx := range docs {
		ids[idx] = docs[idx].ID
	}

	return ids
}

// hit renders one query hit as id and title.
func hit(id, title string) string {
	return id + ": " + title
}

// hitSummary renders query hits as id and title pairs. The title catches a
// keyword index that answers with the other workspace's row under the same id.
func hitSummary(docs []vault.Document) []string {
	hits := make([]string, len(docs))
	for idx := range docs {
		hits[idx] = hit(docs[idx].ID, docs[idx].Title)
	}

	return hits
}

// testSameIDPutAndGetPerWorkspace puts sharedID in two workspaces with
// different fields. Each Get returns its own copy, an overwrite in one leaves
// the other alone, and List shows each workspace only its own. Only the
// default copy declares CreatedAt, so a created_at read that crossed
// workspaces would hand the other copy the default's date.
func testSameIDPutAndGetPerWorkspace[S vault.Store](t *testing.T, openFn OpenFunc[S]) {
	t.Helper()

	db := openFn(t)
	other := cairnstore.ContextWithWorkspace(t.Context(), otherWorkspace)
	declared := time.Date(2024, time.March, 1, 12, 0, 0, 0, time.UTC)

	put(t, db, &vault.Document{ID: sharedID, Title: titleAlpha, Body: bodyKafka, Tags: []string{tagInfra}, CreatedAt: declared})
	putIn(other, t, db, &vault.Document{ID: sharedID, Title: titleBravo, Body: bodyLedger, Tags: []string{tagFinance}})

	mine := get(t, db, sharedID)
	if mine.Title != titleAlpha || mine.Body != bodyKafka || !slices.Equal(mine.Tags, []string{tagInfra}) {
		t.Errorf("default copy = %q / %q / %v, want its own title, body and tags", mine.Title, mine.Body, mine.Tags)
	}

	if !mine.CreatedAt.Equal(declared) {
		t.Errorf("default copy created_at = %v, want the declared %v", mine.CreatedAt, declared)
	}

	theirs := getIn(other, t, db, sharedID)
	if theirs.Title != titleBravo || theirs.Body != bodyLedger || !slices.Equal(theirs.Tags, []string{tagFinance}) {
		t.Errorf("%s copy = %q / %q / %v, want its own title, body and tags", otherWorkspace, theirs.Title, theirs.Body, theirs.Tags)
	}

	if theirs.CreatedAt.Equal(declared) {
		t.Errorf("%s copy took the default copy's created_at %v", otherWorkspace, declared)
	}

	putIn(other, t, db, &vault.Document{ID: sharedID, Title: titleRenamed, Body: bodyRevised})

	if kept := get(t, db, sharedID); kept.Title != titleAlpha || kept.Body != bodyKafka {
		t.Errorf("default copy after the %s overwrite = %q / %q, want it unchanged", otherWorkspace, kept.Title, kept.Body)
	}

	if replaced := getIn(other, t, db, sharedID); replaced.Title != titleRenamed || replaced.Body != bodyRevised {
		t.Errorf("%s copy after its overwrite = %q / %q, want the new title and body", otherWorkspace, replaced.Title, replaced.Body)
	}

	wantListed := map[string]string{cairnstore.DefaultWorkspace: titleAlpha, otherWorkspace: titleRenamed}
	for workspace, title := range wantListed {
		listed, err := db.List(cairnstore.ContextWithWorkspace(t.Context(), workspace), defaultLimit)
		if err != nil {
			t.Fatalf("list %s: %v", workspace, err)
		}

		if got := hitSummary(listed); !slices.Equal(got, []string{hit(sharedID, title)}) {
			t.Errorf("list %s = %v, want only its own copy %q", workspace, got, hit(sharedID, title))
		}
	}
}

// sameIDGraph puts sharedID in the default and other workspaces, each copy
// linking to a leaf of its own, and returns the default leaf's id and then
// the other leaf's.
func sameIDGraph(t *testing.T, db vault.Store) (string, string) {
	t.Helper()

	other := cairnstore.ContextWithWorkspace(t.Context(), otherWorkspace)

	defaultLeaf := put(t, db, &vault.Document{Title: titleDefaultLeaf, Body: bodyLeaf})
	otherLeaf := putIn(other, t, db, &vault.Document{Title: titleOtherLeaf, Body: bodyLeaf})

	put(t, db, &vault.Document{ID: sharedID, Title: titleAlpha, Body: bodyKafka, Links: []string{defaultLeaf}})
	putIn(other, t, db, &vault.Document{ID: sharedID, Title: titleBravo, Body: bodyLedger, Links: []string{otherLeaf}})

	return defaultLeaf, otherLeaf
}

// testSameIDQueryAndLinksPerWorkspace checks that keyword search, link
// traversal, outbound links and backlinks each answer from the caller's copy
// of sharedID only.
func testSameIDQueryAndLinksPerWorkspace[S vault.Store](t *testing.T, openFn OpenFunc[S]) {
	t.Helper()

	db := openFn(t)
	other := cairnstore.ContextWithWorkspace(t.Context(), otherWorkspace)
	defaultLeaf, otherLeaf := sameIDGraph(t, db)

	keywordCases := []struct {
		workspace string
		word      string
		want      []string
	}{
		{workspace: cairnstore.DefaultWorkspace, word: wordKafka, want: []string{hit(sharedID, titleAlpha)}},
		{workspace: cairnstore.DefaultWorkspace, word: wordLedger},
		{workspace: otherWorkspace, word: wordLedger, want: []string{hit(sharedID, titleBravo)}},
		{workspace: otherWorkspace, word: wordKafka},
	}

	for _, tt := range keywordCases {
		ctx := cairnstore.ContextWithWorkspace(t.Context(), tt.workspace)
		if got := hitSummary(queryIn(ctx, t, db, &vault.Query{Text: tt.word})); !slices.Equal(got, tt.want) {
			t.Errorf("keyword %q in %s = %v, want %v", tt.word, tt.workspace, got, tt.want)
		}
	}

	if ids := queryIDs(t, db, &vault.Query{LinkedFrom: sharedID, Hops: 1}); !slices.Equal(ids, []string{defaultLeaf}) {
		t.Errorf("one hop from the default copy = %v, want [%s]", ids, defaultLeaf)
	}

	if ids := docIDs(queryIn(other, t, db, &vault.Query{LinkedFrom: sharedID, Hops: 1})); !slices.Equal(ids, []string{otherLeaf}) {
		t.Errorf("one hop from the %s copy = %v, want [%s]", otherWorkspace, ids, otherLeaf)
	}

	if links := get(t, db, sharedID).Links; !slices.Equal(links, []string{defaultLeaf}) {
		t.Errorf("default copy links = %v, want [%s]", links, defaultLeaf)
	}

	if links := getIn(other, t, db, sharedID).Links; !slices.Equal(links, []string{otherLeaf}) {
		t.Errorf("%s copy links = %v, want [%s]", otherWorkspace, links, otherLeaf)
	}

	if backlinks := get(t, db, defaultLeaf).Backlinks; !slices.Equal(backlinks, []string{sharedID}) {
		t.Errorf("default leaf backlinks = %v, want [%s]", backlinks, sharedID)
	}

	if backlinks := getIn(other, t, db, otherLeaf).Backlinks; !slices.Equal(backlinks, []string{sharedID}) {
		t.Errorf("%s leaf backlinks = %v, want [%s]", otherWorkspace, backlinks, sharedID)
	}

	pointerID := put(t, db, &vault.Document{Title: "pointer", Body: bodyRoot, Links: []string{sharedID}})

	if backlinks := get(t, db, sharedID).Backlinks; !slices.Equal(backlinks, []string{pointerID}) {
		t.Errorf("default copy backlinks = %v, want [%s]", backlinks, pointerID)
	}

	if backlinks := getIn(other, t, db, sharedID).Backlinks; len(backlinks) != 0 {
		t.Errorf("%s copy backlinks = %v, want none from the default workspace's link", otherWorkspace, backlinks)
	}
}

// testSameIDDeleteLeavesOtherWorkspace deletes the other workspace's copy of
// sharedID and checks that the default copy, its links and its leaf's
// backlink survive while the other leaf loses its backlink.
func testSameIDDeleteLeavesOtherWorkspace[S vault.Store](t *testing.T, openFn OpenFunc[S]) {
	t.Helper()

	db := openFn(t)
	other := cairnstore.ContextWithWorkspace(t.Context(), otherWorkspace)
	defaultLeaf, otherLeaf := sameIDGraph(t, db)

	if err := db.Delete(other, sharedID); err != nil {
		t.Fatalf("delete the %s copy: %v", otherWorkspace, err)
	}

	if _, err := db.Get(other, sharedID); !errors.Is(err, vault.ErrDocumentNotFound) {
		t.Errorf("get the deleted %s copy: error = %v, want ErrDocumentNotFound", otherWorkspace, err)
	}

	kept := get(t, db, sharedID)
	if kept.Title != titleAlpha || !slices.Equal(kept.Links, []string{defaultLeaf}) {
		t.Errorf("default copy after the %s delete = %q linking %v, want %q linking [%s]",
			otherWorkspace, kept.Title, kept.Links, titleAlpha, defaultLeaf)
	}

	if backlinks := get(t, db, defaultLeaf).Backlinks; !slices.Equal(backlinks, []string{sharedID}) {
		t.Errorf("default leaf backlinks = %v, want [%s]", backlinks, sharedID)
	}

	if backlinks := getIn(other, t, db, otherLeaf).Backlinks; len(backlinks) != 0 {
		t.Errorf("%s leaf backlinks after the delete = %v, want none", otherWorkspace, backlinks)
	}
}
