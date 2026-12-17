// Package vaulttest is the shared behavioral spec for vault.Store
// implementations. RunConformance is one suite every backend runs against a
// fresh store: the sqlite backend calls it, and the postgres backend calls it
// when a test DSN is configured. One spec, two backends, so a graph-traversal
// or backlink difference between them fails a test instead of going unnoticed.
package vaulttest

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"testing"

	cairnstore "github.com/chadit/CairnOS/internal/store"
	"github.com/chadit/CairnOS/internal/vault"
)

// Shared fixture values; goconst applies to tests in this repo's lint policy.
const (
	titleAlpha     = "alpha note"
	titleBravo     = "bravo note"
	bodyKafka      = "kafka consumer lag spiked during the friday deploy"
	tagInfra       = "infra"
	tagFinance     = "finance"
	projFinance    = "finance-app"
	projFinTag     = "project:finance-app"
	wordKafka      = "kafka"
	bodyLeaf       = "leaf"
	tagGoRules     = "go-rules"
	titleRenamed   = "renamed"
	bodyRevised    = "second body"
	bodySecond     = "second"
	bodyHub        = "hub"
	bodyRoot       = "root"
	titleLeftLeaf  = "left leaf"
	titleRightLeaf = "right leaf"
	defaultLimit   = 50
)

// twoDocs is the document count the list and roundtrip cases expect; a named
// constant keeps the magic-number check happy in test code.
const twoDocs = 2

// hopsToC is the link distance from a to c in linkChain's a->b->c->d, the
// depth the multi-hop cases query; d sits one hop past it.
const hopsToC = 2

// otherWorkspace is a second tenant for the link isolation case.
const otherWorkspace = "other-team"

// Sizes past the old per-statement limits. A Postgres statement binds at most
// 65,535 parameters, so the old link insert (three a link) failed past 21,845
// links and the old scope query failed past 65,535 ids; SQLite's old limits
// were lower. One more than each keeps both backends honest.
const (
	linksPastInsertLimit = 21_846
	idsPastScopeLimit    = 65_536
)

// invalidUTF8 carries a byte that is not valid UTF-8 in any position.
const invalidUTF8 = "bad\xffid"

// OpenFunc hands the suite a fresh, empty vault store. The implementation
// registers cleanup (t.Cleanup with Close) so each subtest gets an isolated
// database. S is the backend's own type, so a backend's opener returns what it
// opened while the suite drives only the vault.Store methods.
type OpenFunc[S vault.Store] func(t *testing.T) S

// RunConformance runs the full vault.Store behavioral suite against the store
// openFn hands out. Each named subtest opens its own store, so they are
// independent and the caller may run the suite under t.Parallel.
func RunConformance[S vault.Store](t *testing.T, openFn OpenFunc[S]) {
	t.Helper()

	cases := []struct {
		run  func(t *testing.T, openFn OpenFunc[S])
		name string
	}{
		{name: "SatisfiesInterface", run: testSatisfiesInterface},
		{name: "PutGetRoundTrip", run: testPutGetRoundTrip},
		{name: "PutOverwritesAndPreservesCreatedAt", run: testPutOverwrites},
		{name: "BacklinksDerived", run: testBacklinksDerived},
		{name: "DeleteRemovesDocumentAndLinks", run: testDeleteRemovesLinks},
		{name: "ListNewestFirst", run: testListNewestFirst},
		{name: "QueryByTag", run: testQueryByTag},
		{name: "QueryByProject", run: testQueryByProject},
		{name: "QueryOneHopTraversal", run: testQueryOneHop},
		{name: "QueryTwoHopTraversal", run: testQueryTwoHop},
		{name: "QueryHopBoundExcludesDistant", run: testQueryHopBound},
		{name: "QueryCombinesTagAndTraversal", run: testQueryCombined},
		{name: "QueryKeywordText", run: testQueryKeyword},
		{name: "SemanticQueryFallsBackToKeyword", run: testSemanticFallsBack},
		{name: "PutStoresEveryLink", run: testPutStoresEveryLink},
		{name: "RePutReplacesLinkSet", run: testRePutReplacesLinkSet},
		{name: "LinkRowsStayInWorkspace", run: testLinkRowsStayInWorkspace},
		{name: "QueryHopExpandsEverySource", run: testQueryHopExpandsEverySource},
		{name: "PutRejectsInvalidUTF8", run: testPutRejectsInvalidUTF8},
		{name: "SameIDPutAndGetPerWorkspace", run: testSameIDPutAndGetPerWorkspace},
		{name: "SameIDQueryAndLinksPerWorkspace", run: testSameIDQueryAndLinksPerWorkspace},
		{name: "SameIDDeleteLeavesOtherWorkspace", run: testSameIDDeleteLeavesOtherWorkspace},
		{name: "PutStoresLinksPastParameterLimits", run: testPutStoresLinksPastParameterLimits},
		{name: "QueryScopePastParameterLimits", run: testQueryScopePastParameterLimits},
	}

	for _, tt := range cases {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			tt.run(t, openFn)
		})
	}
}

// put stages one document in the default workspace and returns its id.
func put(t *testing.T, store vault.Store, doc *vault.Document) string {
	t.Helper()

	return putIn(t.Context(), t, store, doc)
}

// putIn stages one document in the workspace on ctx and returns its id.
func putIn(ctx context.Context, t *testing.T, store vault.Store, doc *vault.Document) string {
	t.Helper()

	id, err := store.Put(ctx, doc)
	if err != nil {
		t.Fatalf("put %q in %s: %v", doc.Title, cairnstore.WorkspaceFromContext(ctx), err)
	}

	return id
}

// get fetches one document by id in the default workspace.
func get(t *testing.T, store vault.Store, id string) vault.Document {
	t.Helper()

	return getIn(t.Context(), t, store, id)
}

// getIn fetches one document by id in the workspace on ctx.
func getIn(ctx context.Context, t *testing.T, store vault.Store, id string) vault.Document {
	t.Helper()

	doc, err := store.Get(ctx, id)
	if err != nil {
		t.Fatalf("get %s in %s: %v", id, cairnstore.WorkspaceFromContext(ctx), err)
	}

	return doc
}

// queryIDs runs a query in the default workspace and returns the hit ids in
// result order. The query is taken by pointer so the wide vault.Query struct
// does not copy per call (gocritic hugeParam); callers pass &vault.Query{...}.
func queryIDs(t *testing.T, store vault.Store, query *vault.Query) []string {
	t.Helper()

	return docIDs(queryIn(t.Context(), t, store, query))
}

// queryIn runs a query in the workspace on ctx and returns the matched
// documents in result order, for cases that check more than the ids.
func queryIn(ctx context.Context, t *testing.T, store vault.Store, query *vault.Query) []vault.Document {
	t.Helper()

	result, err := store.Query(ctx, query)
	if err != nil {
		t.Fatalf("query %+v in %s: %v", query, cairnstore.WorkspaceFromContext(ctx), err)
	}

	return result.Documents
}

func testSatisfiesInterface[S vault.Store](t *testing.T, openFn OpenFunc[S]) {
	t.Helper()

	store := openFn(t)

	if _, err := store.List(t.Context(), defaultLimit); err != nil {
		t.Fatalf("list through interface: %v", err)
	}
}

func testPutGetRoundTrip[S vault.Store](t *testing.T, openFn OpenFunc[S]) {
	t.Helper()

	store := openFn(t)
	tags := []string{tagInfra, tagFinance}

	id := put(t, store, &vault.Document{
		Title: titleAlpha,
		Body:  bodyKafka,
		Tags:  tags,
	})
	if id == "" {
		t.Fatal("Put returned an empty id")
	}

	got, err := store.Get(t.Context(), id)
	if err != nil {
		t.Fatalf("get document: %v", err)
	}

	if got.ID != id || got.Title != titleAlpha || got.Body != bodyKafka {
		t.Errorf("document = %+v, want staged values", got)
	}

	if !reflect.DeepEqual(got.Tags, tags) {
		t.Errorf("tags = %v, want %v", got.Tags, tags)
	}

	if got.CreatedAt.IsZero() || got.UpdatedAt.IsZero() {
		t.Errorf("timestamps not stamped: created=%v updated=%v", got.CreatedAt, got.UpdatedAt)
	}

	if _, err := store.Get(t.Context(), "missing-id"); !errors.Is(err, vault.ErrDocumentNotFound) {
		t.Errorf("get missing = %v, want ErrDocumentNotFound", err)
	}
}

func testPutOverwrites[S vault.Store](t *testing.T, openFn OpenFunc[S]) {
	t.Helper()

	store := openFn(t)
	ctx := t.Context()

	id := put(t, store, &vault.Document{Title: titleAlpha, Body: "first body", Tags: []string{tagInfra}})

	before, err := store.Get(ctx, id)
	if err != nil {
		t.Fatalf("get before overwrite: %v", err)
	}

	if _, innerErr := store.Put(ctx, &vault.Document{ID: id, Title: titleRenamed, Body: bodyRevised}); innerErr != nil {
		t.Fatalf("overwrite: %v", innerErr)
	}

	after, err := store.Get(ctx, id)
	if err != nil {
		t.Fatalf("get after overwrite: %v", err)
	}

	if after.Title != titleRenamed || after.Body != bodyRevised {
		t.Errorf("overwritten document = %+v, want renamed/second body", after)
	}

	if !after.CreatedAt.Equal(before.CreatedAt) {
		t.Errorf("overwrite moved created_at from %v to %v", before.CreatedAt, after.CreatedAt)
	}

	if len(after.Tags) != 0 {
		t.Errorf("overwrite kept stale tags %v, want cleared", after.Tags)
	}
}

func testBacklinksDerived[S vault.Store](t *testing.T, openFn OpenFunc[S]) {
	t.Helper()

	store := openFn(t)
	ctx := t.Context()

	// hub links to leaf; the backlink on leaf is derived, never stored on it.
	leafID := put(t, store, &vault.Document{Title: titleBravo, Body: bodyLeaf})
	hubID := put(t, store, &vault.Document{Title: titleAlpha, Body: bodyHub, Links: []string{leafID}})

	leaf, err := store.Get(ctx, leafID)
	if err != nil {
		t.Fatalf("get leaf: %v", err)
	}

	if !slices.Contains(leaf.Backlinks, hubID) {
		t.Errorf("leaf backlinks = %v, want to include hub %s", leaf.Backlinks, hubID)
	}

	hub, err := store.Get(ctx, hubID)
	if err != nil {
		t.Fatalf("get hub: %v", err)
	}

	if !slices.Contains(hub.Links, leafID) {
		t.Errorf("hub links = %v, want to include leaf %s", hub.Links, leafID)
	}

	if len(hub.Backlinks) != 0 {
		t.Errorf("hub has unexpected backlinks %v", hub.Backlinks)
	}
}

func testDeleteRemovesLinks[S vault.Store](t *testing.T, openFn OpenFunc[S]) {
	t.Helper()

	store := openFn(t)
	ctx := t.Context()

	leafID := put(t, store, &vault.Document{Title: titleBravo, Body: bodyLeaf})
	hubID := put(t, store, &vault.Document{Title: titleAlpha, Body: bodyHub, Links: []string{leafID}})

	if err := store.Delete(ctx, hubID); err != nil {
		t.Fatalf("delete hub: %v", err)
	}

	if _, err := store.Get(ctx, hubID); !errors.Is(err, vault.ErrDocumentNotFound) {
		t.Errorf("get deleted hub = %v, want ErrDocumentNotFound", err)
	}

	// Deleting the hub must drop the inbound link so the leaf has no dangling
	// backlink to a document that no longer exists.
	leaf, err := store.Get(ctx, leafID)
	if err != nil {
		t.Fatalf("get leaf after hub delete: %v", err)
	}

	if len(leaf.Backlinks) != 0 {
		t.Errorf("leaf kept dangling backlink %v after hub delete", leaf.Backlinks)
	}

	if err := store.Delete(ctx, hubID); !errors.Is(err, vault.ErrDocumentNotFound) {
		t.Errorf("second delete = %v, want ErrDocumentNotFound", err)
	}
}

func testListNewestFirst[S vault.Store](t *testing.T, openFn OpenFunc[S]) {
	t.Helper()

	store := openFn(t)

	firstID := put(t, store, &vault.Document{Title: titleAlpha, Body: "first"})
	secondID := put(t, store, &vault.Document{Title: titleBravo, Body: bodySecond})

	docs, err := store.List(t.Context(), defaultLimit)
	if err != nil {
		t.Fatalf("list: %v", err)
	}

	if len(docs) != twoDocs {
		t.Fatalf("list returned %d docs, want 2", len(docs))
	}

	// ULIDs are monotonic within a process, so the second put sorts newest;
	// the list orders by created_at DESC then id DESC, so it leads.
	if docs[0].ID != secondID || docs[1].ID != firstID {
		t.Errorf("list order = [%s %s], want newest %s first", docs[0].ID, docs[1].ID, secondID)
	}
}

func testQueryByTag[S vault.Store](t *testing.T, openFn OpenFunc[S]) {
	t.Helper()

	store := openFn(t)

	infraID := put(t, store, &vault.Document{Title: titleAlpha, Body: bodyKafka, Tags: []string{tagInfra}})
	put(t, store, &vault.Document{Title: titleBravo, Body: "report", Tags: []string{tagFinance}})

	ids := queryIDs(t, store, &vault.Query{Tags: []string{tagInfra}})
	if !reflect.DeepEqual(ids, []string{infraID}) {
		t.Errorf("tag query ids = %v, want [%s]", ids, infraID)
	}
}

func testQueryByProject[S vault.Store](t *testing.T, openFn OpenFunc[S]) {
	t.Helper()

	store := openFn(t)

	// A project is the "project:<name>" tag convention; the rules doc's
	// "all documents tagged python-rules for project finance-app".
	finID := put(t, store, &vault.Document{
		Title: titleAlpha, Body: "go rules", Tags: []string{tagGoRules, projFinTag},
	})
	put(t, store, &vault.Document{Title: titleBravo, Body: "other", Tags: []string{tagGoRules}})

	ids := queryIDs(t, store, &vault.Query{Tags: []string{tagGoRules}, Project: projFinance})
	if !reflect.DeepEqual(ids, []string{finID}) {
		t.Errorf("project query ids = %v, want [%s]", ids, finID)
	}
}

// linkChain builds a -> b -> c -> d and returns the four ids in order, so the
// traversal tests share one fixture.
func linkChain(t *testing.T, store vault.Store) (string, string, string, string) {
	t.Helper()

	dID := put(t, store, &vault.Document{Title: "d", Body: bodyLeaf})
	cID := put(t, store, &vault.Document{Title: "c", Body: "third", Links: []string{dID}})
	bID := put(t, store, &vault.Document{Title: "b", Body: bodySecond, Links: []string{cID}})
	aID := put(t, store, &vault.Document{Title: "a", Body: bodyRoot, Links: []string{bID}})

	return aID, bID, cID, dID
}

func testQueryOneHop[S vault.Store](t *testing.T, openFn OpenFunc[S]) {
	t.Helper()

	store := openFn(t)
	aID, bID, _, _ := linkChain(t, store)

	ids := queryIDs(t, store, &vault.Query{LinkedFrom: aID, Hops: 1})
	if !reflect.DeepEqual(ids, []string{bID}) {
		t.Errorf("one-hop from %s = %v, want [%s]", aID, ids, bID)
	}
}

func testQueryTwoHop[S vault.Store](t *testing.T, openFn OpenFunc[S]) {
	t.Helper()

	store := openFn(t)
	aID, bID, cID, _ := linkChain(t, store)

	ids := queryIDs(t, store, &vault.Query{LinkedFrom: aID, Hops: hopsToC})
	want := slices.Clone([]string{bID, cID})
	slices.Sort(want)
	slices.Sort(ids)

	if !reflect.DeepEqual(ids, want) {
		t.Errorf("two-hop from %s = %v, want %v", aID, ids, want)
	}
}

func testQueryHopBound[S vault.Store](t *testing.T, openFn OpenFunc[S]) {
	t.Helper()

	store := openFn(t)
	aID, _, _, dID := linkChain(t, store)

	// Two hops from a reaches b and c, never d (three hops out). The bound is
	// what keeps a deep chain from returning the whole graph.
	ids := queryIDs(t, store, &vault.Query{LinkedFrom: aID, Hops: hopsToC})
	if slices.Contains(ids, dID) {
		t.Errorf("two-hop from %s reached distant %s: %v", aID, dID, ids)
	}
}

func testQueryCombined[S vault.Store](t *testing.T, openFn OpenFunc[S]) {
	t.Helper()

	store := openFn(t)

	// root links to two docs; only one carries the finance tag, so a combined
	// traversal-plus-tag query returns exactly that one.
	taggedID := put(t, store, &vault.Document{Title: titleBravo, Body: "tagged child", Tags: []string{tagFinance}})
	plainID := put(t, store, &vault.Document{Title: "plain", Body: "plain child"})
	rootID := put(t, store, &vault.Document{Title: titleAlpha, Body: bodyRoot, Links: []string{taggedID, plainID}})

	ids := queryIDs(t, store, &vault.Query{LinkedFrom: rootID, Hops: 1, Tags: []string{tagFinance}})
	if !reflect.DeepEqual(ids, []string{taggedID}) {
		t.Errorf("combined query = %v, want [%s] (plain %s should be filtered)", ids, taggedID, plainID)
	}
}

func testQueryKeyword[S vault.Store](t *testing.T, openFn OpenFunc[S]) {
	t.Helper()

	store := openFn(t)

	kafkaID := put(t, store, &vault.Document{Title: titleAlpha, Body: bodyKafka})
	put(t, store, &vault.Document{Title: titleBravo, Body: "quarterly report numbers"})

	ids := queryIDs(t, store, &vault.Query{Text: wordKafka})
	if !reflect.DeepEqual(ids, []string{kafkaID}) {
		t.Errorf("keyword query ids = %v, want [%s]", ids, kafkaID)
	}
}

func testSemanticFallsBack[S vault.Store](t *testing.T, openFn OpenFunc[S]) {
	t.Helper()

	store := openFn(t)
	kafkaID := put(t, store, &vault.Document{Title: titleAlpha, Body: bodyKafka})

	result, err := store.Query(t.Context(), &vault.Query{Text: wordKafka, Semantic: true})
	if err != nil {
		t.Fatalf("semantic query: %v", err)
	}

	if !result.Fallback {
		t.Error("semantic query without a vector backend did not set Fallback")
	}

	if len(result.Documents) != 1 || result.Documents[0].ID != kafkaID {
		t.Errorf("fallback keyword query returned %+v, want the kafka document", result.Documents)
	}

	plain, err := store.Query(t.Context(), &vault.Query{Text: wordKafka})
	if err != nil {
		t.Fatalf("keyword query: %v", err)
	}

	if plain.Fallback {
		t.Error("plain keyword query set Fallback")
	}
}

// sortedCopy returns the ids sorted, so a link set compares without regard to
// the order a backend returns it in.
func sortedCopy(ids []string) []string {
	return slices.Sorted(slices.Values(ids))
}

// testPutStoresEveryLink writes one document with several links and checks
// that each link comes back on Get and each target derives the backlink.
func testPutStoresEveryLink[S vault.Store](t *testing.T, openFn OpenFunc[S]) {
	t.Helper()

	db := openFn(t)

	targets := []string{
		put(t, db, &vault.Document{Title: "target one", Body: bodyLeaf}),
		put(t, db, &vault.Document{Title: "target two", Body: bodyLeaf}),
		put(t, db, &vault.Document{Title: "target three", Body: bodyLeaf}),
	}
	hubID := put(t, db, &vault.Document{Title: titleAlpha, Body: bodyHub, Links: targets})

	if got := sortedCopy(get(t, db, hubID).Links); !slices.Equal(got, sortedCopy(targets)) {
		t.Errorf("hub links = %v, want %v", got, sortedCopy(targets))
	}

	for _, targetID := range targets {
		if backlinks := get(t, db, targetID).Backlinks; !slices.Equal(backlinks, []string{hubID}) {
			t.Errorf("target %s backlinks = %v, want [%s]", targetID, backlinks, hubID)
		}
	}
}

// testRePutReplacesLinkSet overwrites a document with a different link set:
// the dropped target loses its backlink and the added one gains it.
func testRePutReplacesLinkSet[S vault.Store](t *testing.T, openFn OpenFunc[S]) {
	t.Helper()

	db := openFn(t)

	droppedID := put(t, db, &vault.Document{Title: "dropped target", Body: bodyLeaf})
	keptID := put(t, db, &vault.Document{Title: "kept target", Body: bodyLeaf})
	addedID := put(t, db, &vault.Document{Title: "added target", Body: bodyLeaf})

	hubID := put(t, db, &vault.Document{Title: titleAlpha, Body: bodyHub, Links: []string{droppedID, keptID}})
	put(t, db, &vault.Document{ID: hubID, Title: titleAlpha, Body: bodyHub, Links: []string{keptID, addedID}})

	want := sortedCopy([]string{keptID, addedID})
	if got := sortedCopy(get(t, db, hubID).Links); !slices.Equal(got, want) {
		t.Errorf("hub links after re-put = %v, want %v", got, want)
	}

	if backlinks := get(t, db, droppedID).Backlinks; len(backlinks) != 0 {
		t.Errorf("dropped target kept backlinks %v", backlinks)
	}

	if backlinks := get(t, db, addedID).Backlinks; !slices.Equal(backlinks, []string{hubID}) {
		t.Errorf("added target backlinks = %v, want [%s]", backlinks, hubID)
	}
}

// testLinkRowsStayInWorkspace links to the same target from two workspaces.
// Each workspace's link rows must stay its own: the target's backlinks name
// only its own workspace's hub, and no traversal follows a link row written
// in the other workspace.
func testLinkRowsStayInWorkspace[S vault.Store](t *testing.T, openFn OpenFunc[S]) {
	t.Helper()

	db := openFn(t)
	other := cairnstore.ContextWithWorkspace(t.Context(), otherWorkspace)

	leafID := put(t, db, &vault.Document{Title: titleBravo, Body: bodyLeaf})
	hubID := put(t, db, &vault.Document{Title: titleAlpha, Body: bodyHub, Links: []string{leafID}})

	strayID, err := db.Put(other, &vault.Document{Title: "stray hub", Body: bodyHub, Links: []string{leafID}})
	if err != nil {
		t.Fatalf("put in %s: %v", otherWorkspace, err)
	}

	if backlinks := get(t, db, leafID).Backlinks; !slices.Equal(backlinks, []string{hubID}) {
		t.Errorf("leaf backlinks = %v, want only the same-workspace hub %s", backlinks, hubID)
	}

	fromStray, err := db.Query(other, &vault.Query{LinkedFrom: strayID, Hops: 1})
	if err != nil {
		t.Fatalf("query from the stray hub: %v", err)
	}

	if len(fromStray.Documents) != 0 {
		t.Errorf("query from the stray hub returned %d documents, want none", len(fromStray.Documents))
	}

	fromHub, err := db.Query(other, &vault.Query{LinkedFrom: hubID, Hops: 1})
	if err != nil {
		t.Fatalf("query from the default hub in %s: %v", otherWorkspace, err)
	}

	if len(fromHub.Documents) != 0 {
		t.Errorf("query from the default hub in %s returned %d documents, want none", otherWorkspace, len(fromHub.Documents))
	}

	// startID links to the stray hub, whose own link rows live in the other
	// workspace and point back at the default leaf. Reaching that leaf in two
	// hops would mean the traversal read the other workspace's link rows.
	startID := put(t, db, &vault.Document{Title: "start", Body: bodyRoot, Links: []string{strayID}})
	if ids := queryIDs(t, db, &vault.Query{LinkedFrom: startID, Hops: hopsToC}); len(ids) != 0 {
		t.Errorf("two-hop from %s through the stray hub = %v, want none", startID, ids)
	}
}

// testQueryHopExpandsEverySource reaches two sources in the first hop and
// needs the second hop to expand both of them.
func testQueryHopExpandsEverySource[S vault.Store](t *testing.T, openFn OpenFunc[S]) {
	t.Helper()

	db := openFn(t)

	leftLeafID := put(t, db, &vault.Document{Title: titleLeftLeaf, Body: bodyLeaf})
	rightLeafID := put(t, db, &vault.Document{Title: titleRightLeaf, Body: bodyLeaf})
	leftID := put(t, db, &vault.Document{Title: "left", Body: bodySecond, Links: []string{leftLeafID}})
	rightID := put(t, db, &vault.Document{Title: "right", Body: bodySecond, Links: []string{rightLeafID}})
	rootID := put(t, db, &vault.Document{Title: titleAlpha, Body: bodyRoot, Links: []string{leftID, rightID}})

	want := sortedCopy([]string{leftID, rightID, leftLeafID, rightLeafID})
	if got := sortedCopy(queryIDs(t, db, &vault.Query{LinkedFrom: rootID, Hops: hopsToC})); !slices.Equal(got, want) {
		t.Errorf("two-hop from %s = %v, want %v", rootID, got, want)
	}
}

// testPutRejectsInvalidUTF8 refuses an id or a link that is not valid UTF-8,
// and writes nothing for either.
func testPutRejectsInvalidUTF8[S vault.Store](t *testing.T, openFn OpenFunc[S]) {
	t.Helper()

	db := openFn(t)

	cases := []struct {
		doc  *vault.Document
		name string
	}{
		{name: "id", doc: &vault.Document{ID: invalidUTF8, Title: titleAlpha, Body: bodyLeaf}},
		{name: "link", doc: &vault.Document{Title: titleAlpha, Body: bodyHub, Links: []string{invalidUTF8}}},
	}

	for _, tt := range cases {
		if _, err := db.Put(t.Context(), tt.doc); !errors.Is(err, vault.ErrInvalidText) {
			t.Errorf("put with an invalid %s: error = %v, want ErrInvalidText", tt.name, err)
		}
	}

	listed, err := db.List(t.Context(), defaultLimit)
	if err != nil {
		t.Fatalf("list: %v", err)
	}

	if len(listed) != 0 {
		t.Errorf("list after refused puts = %d documents, want none", len(listed))
	}
}

// manyLinks returns count distinct link targets that name no stored document.
func manyLinks(count int) []string {
	links := make([]string, 0, count)
	for idx := range count {
		links = append(links, fmt.Sprintf("unstored-target-%d", idx))
	}

	return links
}

// testPutStoresLinksPastParameterLimits writes one document with more links
// than the old link insert could bind, and checks every link comes back.
func testPutStoresLinksPastParameterLimits[S vault.Store](t *testing.T, openFn OpenFunc[S]) {
	t.Helper()

	db := openFn(t)
	links := manyLinks(linksPastInsertLimit)

	hubID := put(t, db, &vault.Document{Title: titleAlpha, Body: bodyHub, Links: links})

	if got := sortedCopy(get(t, db, hubID).Links); !slices.Equal(got, sortedCopy(links)) {
		t.Errorf("Get returned %d links, want the %d that Put wrote", len(got), len(links))
	}
}

// testQueryScopePastParameterLimits links one document to more ids than the old
// scope query could bind. Two of them are stored documents, and a one-hop query
// must return exactly those two.
func testQueryScopePastParameterLimits[S vault.Store](t *testing.T, openFn OpenFunc[S]) {
	t.Helper()

	db := openFn(t)

	leftID := put(t, db, &vault.Document{Title: titleLeftLeaf, Body: bodyLeaf})
	rightID := put(t, db, &vault.Document{Title: titleRightLeaf, Body: bodyLeaf})
	links := append(manyLinks(idsPastScopeLimit), leftID, rightID)
	rootID := put(t, db, &vault.Document{Title: titleAlpha, Body: bodyRoot, Links: links})

	want := sortedCopy([]string{leftID, rightID})
	if got := sortedCopy(queryIDs(t, db, &vault.Query{LinkedFrom: rootID, Hops: 1})); !slices.Equal(got, want) {
		t.Errorf("one-hop from %s over %d links = %v, want %v", rootID, len(links), got, want)
	}
}
