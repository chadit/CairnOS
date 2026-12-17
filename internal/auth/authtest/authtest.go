// Package authtest is the shared behavioral spec for auth.Store
// implementations. RunConformance is one suite every backend runs against a
// fresh store: the sqlite backend calls it, and the postgres backend calls
// it when a test DSN is configured. One spec, two backends, so a key CRUD or
// denylist-window difference between them fails a test instead of going
// unnoticed.
//
// It also holds Clock, the advanceable clock that the auth, API, and
// OpenAI-compatible suites inject into an authenticator, so each of them
// drives token expiry through the same type.
package authtest

import (
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/chadit/CairnOS/internal/auth"
)

// Denylist fixture names shared across the table cases; unrelated and noMatch
// stand in for any value with no denylist row.
const (
	deniedJTI        = "jti-1"
	deniedKey        = "key-1"
	unrelated        = "other"
	noMatch          = "none"
	testLabel        = "ci-key"
	workspaceAcme    = "acme"
	defaultWorkspace = "default"

	// Window multipliers named so the suite reads as code rather than
	// tripping the magic-number check (this is library code, not _test.go).
	wantTwoKeys = 2
	twoHours    = 2
	threeHours  = 3
	fourHours   = 4

	// floorMemoryKiB is the smallest argon2id memory cost x/crypto accepts for
	// one lane.
	floorMemoryKiB = 8
)

// FloorHashCost is the cheapest argon2id cost x/crypto accepts. A suite that
// mints or logs in with many keys under the race detector passes it, because
// every production-cost derivation holds 64 MiB.
func FloorHashCost() auth.HashCost {
	return auth.HashCost{MemoryKiB: floorMemoryKiB, Time: 1, Threads: 1}
}

// baseTime anchors the denylist windows so expiry math needs no real clock.
func baseTime() time.Time {
	return time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
}

// OpenFunc hands the suite a fresh, empty auth store. The implementation
// registers cleanup (t.Cleanup with Close) so each subtest gets an isolated
// database. S is the backend's own type, so a backend's opener returns what it
// opened while the suite drives only the auth.Store methods.
type OpenFunc[S auth.Store] func(t *testing.T) S

// RunConformance runs the full auth.Store behavioral suite against the store
// openFn hands out. Each named subtest opens its own store, so they are
// independent and the caller may run the suite under t.Parallel.
func RunConformance[S auth.Store](t *testing.T, openFn OpenFunc[S]) {
	t.Helper()

	cases := []struct {
		run  func(t *testing.T, openFn OpenFunc[S])
		name string
	}{
		{name: "KeyCRUD", run: testKeyCRUD},
		{name: "KeyWorkspaceRoundTrip", run: testKeyWorkspaceRoundTrip},
		{name: "GetKeyNotFound", run: testGetKeyNotFound},
		{name: "CreateKeyRejectsDuplicateID", run: testCreateKeyRejectsDuplicateID},
		{name: "SetKeyEnabled", run: testSetKeyEnabled},
		{name: "IsDeniedWindow", run: testIsDeniedWindow},
		{name: "DenyExtendsButNeverShortens", run: testDenyExtendsButNeverShortens},
		{name: "RemoveKeyDenialsLiftsOnlySubRows", run: testRemoveKeyDenialsLiftsOnlySubRows},
		{name: "PruneDenylistDropsExpiredRows", run: testPruneDenylistDropsExpiredRows},
		{name: "IssuedRoundTrip", run: testIssuedRoundTrip},
		{name: "MaxIssuedExp", run: testMaxIssuedExp},
		{name: "DenyKeySinceSparesFreshTokens", run: testDenyKeySinceSparesFreshTokens},
		{name: "PruneDropsExpiredIssuedRows", run: testPruneDropsExpiredIssuedRows},
	}

	for _, tt := range cases {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			tt.run(t, openFn)
		})
	}
}

// seedKey mints and stores one enabled key, returning it with its plaintext.
func seedKey(t *testing.T, store auth.Store, scopes []string) (*auth.Key, string) {
	t.Helper()

	key, plaintext := auth.NewKey(auth.KeySpec{Label: testLabel, Scopes: scopes}, baseTime(), FloorHashCost())

	if err := store.CreateKey(t.Context(), key); err != nil {
		t.Fatalf("CreateKey: %v", err)
	}

	return key, plaintext
}

func testKeyCRUD[S auth.Store](t *testing.T, openFn OpenFunc[S]) {
	t.Helper()

	store := openFn(t)

	first, _ := seedKey(t, store, []string{auth.ScopeReadRun})
	second, _ := seedKey(t, store, []string{auth.ScopeAdmin})

	got, err := store.GetKey(t.Context(), first.ID)
	if err != nil {
		t.Fatalf("GetKey: %v", err)
	}

	if got.Label != first.Label || got.Hash != first.Hash || !got.Enabled {
		t.Fatalf("round trip lost fields: %+v", got)
	}

	if !slices.Equal(got.Scopes, first.Scopes) {
		t.Fatalf("scopes = %v, want %v", got.Scopes, first.Scopes)
	}

	keys, err := store.ListKeys(t.Context())
	if err != nil {
		t.Fatalf("ListKeys: %v", err)
	}

	if len(keys) != wantTwoKeys {
		t.Fatalf("listed %d keys, want 2", len(keys))
	}

	_ = second
}

// testKeyWorkspaceRoundTrip pins the multi-tenancy column on the key store: a
// key created with a workspace reads it back, so login can mint the workspace
// claim, while an empty-workspace key reads back the default workspace.
func testKeyWorkspaceRoundTrip[S auth.Store](t *testing.T, openFn OpenFunc[S]) {
	t.Helper()

	store := openFn(t)

	scoped, _ := auth.NewKey(auth.KeySpec{Label: testLabel, Workspace: workspaceAcme, Scopes: []string{auth.ScopeReadRun}}, baseTime(), FloorHashCost())

	if err := store.CreateKey(t.Context(), scoped); err != nil {
		t.Fatalf("CreateKey scoped: %v", err)
	}

	got, err := store.GetKey(t.Context(), scoped.ID)
	if err != nil {
		t.Fatalf("GetKey scoped: %v", err)
	}

	if got.Workspace != workspaceAcme {
		t.Fatalf("workspace = %q, want %q", got.Workspace, workspaceAcme)
	}

	defaulted, _ := auth.NewKey(auth.KeySpec{Label: testLabel, Scopes: []string{auth.ScopeReadRun}}, baseTime(), FloorHashCost())

	if err = store.CreateKey(t.Context(), defaulted); err != nil {
		t.Fatalf("CreateKey default: %v", err)
	}

	gotDefault, err := store.GetKey(t.Context(), defaulted.ID)
	if err != nil {
		t.Fatalf("GetKey default: %v", err)
	}

	if gotDefault.Workspace != defaultWorkspace {
		t.Fatalf("default key workspace = %q, want %q", gotDefault.Workspace, defaultWorkspace)
	}
}

func testGetKeyNotFound[S auth.Store](t *testing.T, openFn OpenFunc[S]) {
	t.Helper()

	store := openFn(t)

	if _, err := store.GetKey(t.Context(), "absent"); !errors.Is(err, auth.ErrKeyNotFound) {
		t.Fatalf("GetKey error = %v, want ErrKeyNotFound", err)
	}
}

func testCreateKeyRejectsDuplicateID[S auth.Store](t *testing.T, openFn OpenFunc[S]) {
	t.Helper()

	store := openFn(t)
	key, _ := seedKey(t, store, []string{auth.ScopeReadRun})

	if err := store.CreateKey(t.Context(), key); err == nil {
		t.Fatal("duplicate CreateKey succeeded, want an error")
	}
}

func testSetKeyEnabled[S auth.Store](t *testing.T, openFn OpenFunc[S]) {
	t.Helper()

	store := openFn(t)
	key, _ := seedKey(t, store, []string{auth.ScopeReadRun})

	if err := store.SetKeyEnabled(t.Context(), key.ID, false); err != nil {
		t.Fatalf("disable: %v", err)
	}

	got, err := store.GetKey(t.Context(), key.ID)
	if err != nil {
		t.Fatalf("GetKey: %v", err)
	}

	if got.Enabled {
		t.Fatal("key still enabled after disable")
	}

	if err := store.SetKeyEnabled(t.Context(), "absent", false); !errors.Is(err, auth.ErrKeyNotFound) {
		t.Fatalf("disable absent key error = %v, want ErrKeyNotFound", err)
	}
}

func testIsDeniedWindow[S auth.Store](t *testing.T, openFn OpenFunc[S]) {
	t.Helper()

	store := openFn(t)
	until := baseTime().Add(time.Hour)
	revokedAt := baseTime()

	if err := store.DenyToken(t.Context(), deniedJTI, until); err != nil {
		t.Fatalf("DenyToken: %v", err)
	}

	if err := store.DenyKeySince(t.Context(), deniedKey, revokedAt, until); err != nil {
		t.Fatalf("DenyKeySince: %v", err)
	}

	// iat at or before the revoked-at instant is denied by a sub row; iat
	// strictly after it (a fresh token) passes.
	preRevoke := revokedAt
	postRevoke := revokedAt.Add(time.Second)

	cases := []struct {
		iat  time.Time
		now  time.Time
		name string
		jti  string
		sub  string
		want bool
	}{
		{name: "live jti row denies", jti: deniedJTI, sub: unrelated, iat: postRevoke, now: baseTime(), want: true},
		{name: "sub row denies pre-revoke token", jti: unrelated, sub: deniedKey, iat: preRevoke, now: baseTime(), want: true},
		{name: "sub row spares fresh token", jti: unrelated, sub: deniedKey, iat: postRevoke, now: baseTime(), want: false},
		{name: "unrelated token passes", jti: unrelated, sub: "another", iat: preRevoke, now: baseTime(), want: false},
		{name: "expired row stops denying", jti: deniedJTI, sub: deniedKey, iat: preRevoke, now: until.Add(time.Second), want: false},
		{name: "jti checked against jti rows only", jti: deniedKey, sub: deniedJTI, iat: preRevoke, now: baseTime(), want: false},
	}

	for _, tt := range cases {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			denied, err := store.IsDenied(t.Context(), auth.DenyQuery{IssuedAt: tt.iat, JTI: tt.jti, Subject: tt.sub}, tt.now)
			if err != nil {
				t.Fatalf("IsDenied: %v", err)
			}

			if denied != tt.want {
				t.Fatalf("IsDenied(%q, %q) = %t, want %t", tt.jti, tt.sub, denied, tt.want)
			}
		})
	}
}

func testDenyExtendsButNeverShortens[S auth.Store](t *testing.T, openFn OpenFunc[S]) {
	t.Helper()

	store := openFn(t)
	long := baseTime().Add(twoHours * time.Hour)
	short := baseTime().Add(time.Hour)

	if err := store.DenyToken(t.Context(), "jti-x", long); err != nil {
		t.Fatalf("first DenyToken: %v", err)
	}

	// A second revocation with a shorter window must not shrink the first.
	if err := store.DenyToken(t.Context(), "jti-x", short); err != nil {
		t.Fatalf("second DenyToken: %v", err)
	}

	denied, err := store.IsDenied(t.Context(), auth.DenyQuery{IssuedAt: baseTime(), JTI: "jti-x", Subject: noMatch}, short.Add(time.Minute))
	if err != nil {
		t.Fatalf("IsDenied: %v", err)
	}

	if !denied {
		t.Fatal("re-deny with a shorter window shortened the denial")
	}
}

func testRemoveKeyDenialsLiftsOnlySubRows[S auth.Store](t *testing.T, openFn OpenFunc[S]) {
	t.Helper()

	store := openFn(t)
	until := baseTime().Add(time.Hour)

	if err := store.DenyKeySince(t.Context(), deniedKey, baseTime(), until); err != nil {
		t.Fatalf("DenyKeySince: %v", err)
	}

	if err := store.DenyToken(t.Context(), deniedJTI, until); err != nil {
		t.Fatalf("DenyToken: %v", err)
	}

	if err := store.RemoveKeyDenials(t.Context(), deniedKey); err != nil {
		t.Fatalf("RemoveKeyDenials: %v", err)
	}

	subDenied, err := store.IsDenied(t.Context(), auth.DenyQuery{IssuedAt: baseTime(), JTI: noMatch, Subject: deniedKey}, baseTime())
	if err != nil {
		t.Fatalf("IsDenied sub: %v", err)
	}

	if subDenied {
		t.Fatal("sub denial survived RemoveKeyDenials")
	}

	jtiDenied, err := store.IsDenied(t.Context(), auth.DenyQuery{IssuedAt: baseTime(), JTI: deniedJTI, Subject: noMatch}, baseTime())
	if err != nil {
		t.Fatalf("IsDenied jti: %v", err)
	}

	if !jtiDenied {
		t.Fatal("jti denial was removed by RemoveKeyDenials; it must only lift sub rows")
	}
}

func testPruneDenylistDropsExpiredRows[S auth.Store](t *testing.T, openFn OpenFunc[S]) {
	t.Helper()

	store := openFn(t)
	ctx := t.Context()

	expired := baseTime().Add(time.Hour)
	live := baseTime().Add(threeHours * time.Hour)

	if err := store.DenyToken(ctx, "jti-expired", expired); err != nil {
		t.Fatalf("DenyToken expired: %v", err)
	}

	if err := store.DenyKeySince(ctx, "key-live", baseTime(), live); err != nil {
		t.Fatalf("DenyKeySince live: %v", err)
	}

	// Prune at a moment past the first window but before the second: only the
	// expired row goes.
	pruned, err := store.PruneDenylist(ctx, expired.Add(time.Minute))
	if err != nil {
		t.Fatalf("PruneDenylist: %v", err)
	}

	if pruned != 1 {
		t.Fatalf("pruned %d rows, want 1", pruned)
	}

	stillExpired, err := store.IsDenied(ctx, auth.DenyQuery{IssuedAt: baseTime(), JTI: "jti-expired", Subject: noMatch}, baseTime())
	if err != nil {
		t.Fatalf("IsDenied expired after prune: %v", err)
	}

	if stillExpired {
		t.Fatal("expired row survived prune")
	}

	stillLive, err := store.IsDenied(ctx, auth.DenyQuery{IssuedAt: baseTime(), JTI: noMatch, Subject: "key-live"}, baseTime())
	if err != nil {
		t.Fatalf("IsDenied live after prune: %v", err)
	}

	if !stillLive {
		t.Fatal("prune dropped a live denylist row")
	}
}

// testIssuedRoundTrip records one token and reads every field back, the
// workspace included, since a scoped revoke compares it, and confirms an
// unknown jti reports not-found rather than an error.
func testIssuedRoundTrip[S auth.Store](t *testing.T, openFn OpenFunc[S]) {
	t.Helper()

	store := openFn(t)
	ctx := t.Context()
	want := auth.IssuedToken{
		JTI: deniedJTI, Subject: deniedKey, Workspace: "teamA", Expires: baseTime().Add(threeHours * time.Hour),
	}

	if err := store.RecordIssued(ctx, want); err != nil {
		t.Fatalf("RecordIssued: %v", err)
	}

	got, found, err := store.Issued(ctx, deniedJTI)
	if err != nil {
		t.Fatalf("Issued: %v", err)
	}

	if !found {
		t.Fatal("Issued reported no record for a token just recorded")
	}

	if got.JTI != want.JTI || got.Subject != want.Subject || got.Workspace != want.Workspace ||
		!got.Expires.Equal(want.Expires) {
		t.Fatalf("Issued = %+v, want %+v", got, want)
	}

	_, found, err = store.Issued(ctx, "no-such-jti")
	if err != nil {
		t.Fatalf("Issued unknown: %v", err)
	}

	if found {
		t.Fatal("Issued reported a record for an unknown jti")
	}
}

// issuedTo is a default-workspace ledger row for deniedKey, for the cases that
// only read the exp back.
func issuedTo(jti string, exp time.Time) auth.IssuedToken {
	return auth.IssuedToken{JTI: jti, Subject: deniedKey, Workspace: defaultWorkspace, Expires: exp}
}

// testMaxIssuedExp confirms MaxIssuedExp returns the latest exp across a
// subject's tokens and reports not-found for a subject with none.
func testMaxIssuedExp[S auth.Store](t *testing.T, openFn OpenFunc[S]) {
	t.Helper()

	store := openFn(t)
	ctx := t.Context()

	early := baseTime().Add(time.Hour)
	late := baseTime().Add(fourHours * time.Hour)

	if err := store.RecordIssued(ctx, issuedTo("jti-early", early)); err != nil {
		t.Fatalf("RecordIssued early: %v", err)
	}

	if err := store.RecordIssued(ctx, issuedTo("jti-late", late)); err != nil {
		t.Fatalf("RecordIssued late: %v", err)
	}

	got, found, err := store.MaxIssuedExp(ctx, deniedKey)
	if err != nil {
		t.Fatalf("MaxIssuedExp: %v", err)
	}

	if !found {
		t.Fatal("MaxIssuedExp reported no records for a subject with tokens")
	}

	if !got.Equal(late) {
		t.Fatalf("MaxIssuedExp = %v, want the later exp %v", got, late)
	}

	_, found, err = store.MaxIssuedExp(ctx, "subject-with-no-tokens")
	if err != nil {
		t.Fatalf("MaxIssuedExp empty: %v", err)
	}

	if found {
		t.Fatal("MaxIssuedExp reported a record for a subject with no tokens")
	}
}

// testDenyKeySinceSparesFreshTokens is the revoke-by-key store invariant: a key
// revoked at an instant denies tokens minted at or before it but spares
// tokens minted after, so a still-enabled key keeps issuing usable tokens.
func testDenyKeySinceSparesFreshTokens[S auth.Store](t *testing.T, openFn OpenFunc[S]) {
	t.Helper()

	store := openFn(t)
	ctx := t.Context()

	revokedAt := baseTime().Add(twoHours * time.Hour)
	until := baseTime().Add(fourHours * time.Hour)

	if err := store.DenyKeySince(ctx, deniedKey, revokedAt, until); err != nil {
		t.Fatalf("DenyKeySince: %v", err)
	}

	preDenied, err := store.IsDenied(ctx, auth.DenyQuery{IssuedAt: revokedAt.Add(-time.Minute), JTI: unrelated, Subject: deniedKey}, baseTime())
	if err != nil {
		t.Fatalf("IsDenied pre-revoke: %v", err)
	}

	if !preDenied {
		t.Fatal("a token minted before the revoke instant slipped through")
	}

	freshDenied, err := store.IsDenied(ctx, auth.DenyQuery{IssuedAt: revokedAt.Add(time.Minute), JTI: unrelated, Subject: deniedKey}, baseTime())
	if err != nil {
		t.Fatalf("IsDenied fresh: %v", err)
	}

	if freshDenied {
		t.Fatal("a token minted after the revoke instant was denied; the key must keep minting")
	}
}

// testPruneDropsExpiredIssuedRows confirms PruneDenylist also clears expired
// issued-token records, so the issued-token lookup table does not grow without bound.
func testPruneDropsExpiredIssuedRows[S auth.Store](t *testing.T, openFn OpenFunc[S]) {
	t.Helper()

	store := openFn(t)
	ctx := t.Context()

	expired := baseTime().Add(time.Hour)
	live := baseTime().Add(threeHours * time.Hour)

	if err := store.RecordIssued(ctx, issuedTo("jti-expired", expired)); err != nil {
		t.Fatalf("RecordIssued expired: %v", err)
	}

	if err := store.RecordIssued(ctx, issuedTo("jti-live", live)); err != nil {
		t.Fatalf("RecordIssued live: %v", err)
	}

	if _, err := store.PruneDenylist(ctx, expired.Add(time.Minute)); err != nil {
		t.Fatalf("PruneDenylist: %v", err)
	}

	if _, ok, err := store.Issued(ctx, "jti-expired"); err != nil || ok {
		t.Fatalf("expired issued row survived prune (ok=%t, err=%v)", ok, err)
	}

	if _, ok, err := store.Issued(ctx, "jti-live"); err != nil || !ok {
		t.Fatalf("prune dropped a live issued row (ok=%t, err=%v)", ok, err)
	}
}
