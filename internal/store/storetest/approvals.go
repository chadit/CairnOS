package storetest

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/chadit/CairnOS/internal/store"
)

// Approval conformance fixtures; goconst applies to library code in this
// repo's lint policy, so the repeated literals are named.
const (
	approvalActor      = "alice"
	approvalOtherActor = "mallory"
	approvalComment    = "looks good"
	approvalMessage    = "approve sending 3 emails?"
)

// approvalSuite is what the approval cases call: the gates, the runs they
// hang off, and the reconcile a held run must survive.
type approvalSuite interface {
	store.ApprovalStore
	store.RunWriter
	store.RunReader
	store.Maintainer
}

// ApprovalSuite binds the approval-gate cases to openFn.
func ApprovalSuite[S approvalSuite](openFn OpenFunc[S]) Suite {
	return bind(suiteApprovals, openFn, []conformanceCase[S]{
		{name: "ApprovalRoundTrip", run: testApprovalRoundTrip},
		{name: "ApprovalNotFound", run: testApprovalNotFound},
		{name: "ApprovalDecideOnce", run: testApprovalDecideOnce},
		{name: "ApprovalListPending", run: testApprovalListPending},
		{name: "ApprovalIsolatesByWorkspace", run: testApprovalIsolatesByWorkspace},
		{name: "ApprovalHeldSurvivesReconcile", run: testApprovalHeldSurvivesReconcile},
		{name: "PruneDeletesApprovalsOfPrunedRuns", run: testPruneDeletesApprovalsOfPrunedRuns},
	})
}

// testApprovalRoundTrip proves a pending gate persists with its message, reads
// back, and moves once to a decided state carrying the actor and comment.
func testApprovalRoundTrip[S approvalSuite](t *testing.T, openFn OpenFunc[S]) {
	t.Helper()

	db := openFn(t)
	ctx := t.Context()
	created := time.Date(2026, 6, 20, 9, 0, 0, microFixtureNS, time.UTC)

	runID := store.NewID()
	createRun(t, db, &store.Run{ID: runID, WorkflowName: workflowAlpha, Status: store.RunHeld, CreatedAt: created})

	err := db.CreateApproval(ctx, &store.Approval{
		RunID:      runID,
		ActionName: actionFetch,
		Message:    approvalMessage,
		CreatedAt:  created,
	})
	if err != nil {
		t.Fatalf("create approval: %v", err)
	}

	got, err := db.GetApproval(ctx, runID, actionFetch)
	if err != nil {
		t.Fatalf("get approval: %v", err)
	}

	if got.Status != store.ApprovalPending {
		t.Errorf("status = %q, want pending", got.Status)
	}

	if got.Message != approvalMessage {
		t.Errorf("message = %q, want %q", got.Message, approvalMessage)
	}

	if got.WorkspaceID != store.DefaultWorkspace {
		t.Errorf("workspace = %q, want default", got.WorkspaceID)
	}

	if !got.CreatedAt.Equal(created) {
		t.Errorf("created_at = %v, want %v", got.CreatedAt, created)
	}

	if !got.DecidedAt.IsZero() {
		t.Errorf("pending approval has decided_at %v", got.DecidedAt)
	}

	if decideApprovalErr := db.DecideApproval(ctx, runID, actionFetch, store.Decision{Status: store.ApprovalApproved, Actor: approvalActor, Comment: approvalComment}); decideApprovalErr != nil {
		t.Fatalf("decide approval: %v", decideApprovalErr)
	}

	decided, err := db.GetApproval(ctx, runID, actionFetch)
	if err != nil {
		t.Fatalf("get decided approval: %v", err)
	}

	if decided.Status != store.ApprovalApproved {
		t.Errorf("decided status = %q, want approved", decided.Status)
	}

	if decided.Actor != approvalActor || decided.Comment != approvalComment {
		t.Errorf("decided actor/comment = %q/%q, want %q/%q",
			decided.Actor, decided.Comment, approvalActor, approvalComment)
	}

	if decided.DecidedAt.IsZero() {
		t.Error("decided approval has no decided_at stamp")
	}
}

// testApprovalNotFound proves GetApproval and DecideApproval report the
// not-found sentinel for a gate that has no pending row, so callers classify
// it instead of seeing a silent no-op.
func testApprovalNotFound[S approvalSuite](t *testing.T, openFn OpenFunc[S]) {
	t.Helper()

	db := openFn(t)
	ctx := t.Context()

	if _, err := db.GetApproval(ctx, absentID, actionFetch); !errors.Is(err, store.ErrApprovalNotFound) {
		t.Errorf("GetApproval error = %v, want ErrApprovalNotFound", err)
	}

	err := db.DecideApproval(ctx, absentID, actionFetch, store.Decision{Status: store.ApprovalApproved, Actor: approvalActor})
	if !errors.Is(err, store.ErrApprovalNotFound) {
		t.Errorf("DecideApproval error = %v, want ErrApprovalNotFound", err)
	}
}

// testApprovalDecideOnce proves a gate moves exactly once: a second decision
// on an already-decided gate reads as not-found, so a late denial cannot
// overturn an approval.
func testApprovalDecideOnce[S approvalSuite](t *testing.T, openFn OpenFunc[S]) {
	t.Helper()

	db := openFn(t)
	ctx := t.Context()

	runID := store.NewID()
	createRun(t, db, &store.Run{ID: runID, WorkflowName: workflowAlpha, Status: store.RunHeld, CreatedAt: time.Now()})
	seedApproval(ctx, t, db, runID, actionFetch)

	if err := db.DecideApproval(ctx, runID, actionFetch, store.Decision{Status: store.ApprovalApproved, Actor: approvalActor}); err != nil {
		t.Fatalf("first decide: %v", err)
	}

	err := db.DecideApproval(ctx, runID, actionFetch, store.Decision{Status: store.ApprovalDenied, Actor: approvalOtherActor})
	if !errors.Is(err, store.ErrApprovalNotFound) {
		t.Fatalf("second decide error = %v, want ErrApprovalNotFound", err)
	}

	got, err := db.GetApproval(ctx, runID, actionFetch)
	if err != nil {
		t.Fatalf("get approval: %v", err)
	}

	if got.Status != store.ApprovalApproved || got.Actor != approvalActor {
		t.Errorf("gate = %s by %q, want approved by %q; the second decision overwrote it",
			got.Status, got.Actor, approvalActor)
	}
}

// testApprovalListPending proves ListPendingApprovals returns a run's pending
// gates ordered by action name and drops a gate once it is decided, the
// listing the name-omitted decision path relies on.
func testApprovalListPending[S approvalSuite](t *testing.T, openFn OpenFunc[S]) {
	t.Helper()

	db := openFn(t)
	ctx := t.Context()

	runID := store.NewID()
	createRun(t, db, &store.Run{ID: runID, WorkflowName: workflowAlpha, Status: store.RunHeld, CreatedAt: time.Now()})

	// actionBrain sorts before actionFetch, so the listing proves the order.
	seedApproval(ctx, t, db, runID, actionFetch)
	seedApproval(ctx, t, db, runID, actionBrain)

	pending, err := db.ListPendingApprovals(ctx, runID)
	if err != nil {
		t.Fatalf("list pending approvals: %v", err)
	}

	if len(pending) != twoUnits {
		t.Fatalf("listed %d pending approvals, want 2", len(pending))
	}

	if pending[0].ActionName != actionBrain || pending[1].ActionName != actionFetch {
		t.Errorf("pending order = %q,%q, want %q,%q",
			pending[0].ActionName, pending[1].ActionName, actionBrain, actionFetch)
	}

	if decideApprovalErr := db.DecideApproval(ctx, runID, actionBrain, store.Decision{Status: store.ApprovalApproved, Actor: approvalActor}); decideApprovalErr != nil {
		t.Fatalf("decide brain: %v", decideApprovalErr)
	}

	remaining, err := db.ListPendingApprovals(ctx, runID)
	if err != nil {
		t.Fatalf("list pending after decide: %v", err)
	}

	if len(remaining) != 1 || remaining[0].ActionName != actionFetch {
		t.Errorf("remaining pending = %v, want only %s", approvalActionNames(remaining), actionFetch)
	}
}

// testApprovalIsolatesByWorkspace proves a gate created in one workspace is
// invisible to another: a cross-tenant read, decision, or listing never touches
// it.
func testApprovalIsolatesByWorkspace[S approvalSuite](t *testing.T, openFn OpenFunc[S]) {
	t.Helper()

	db := openFn(t)
	base := time.Date(2026, 6, 20, 9, 0, 0, 0, time.UTC)

	acmeCtx := store.ContextWithWorkspace(t.Context(), workspaceAcme)
	globexCtx := store.ContextWithWorkspace(t.Context(), workspaceGlobex)

	acmeRun := store.NewID()
	createRunIn(acmeCtx, t, db, acmeRun, base)
	seedApproval(acmeCtx, t, db, acmeRun, actionFetch)

	if _, err := db.GetApproval(globexCtx, acmeRun, actionFetch); !errors.Is(err, store.ErrApprovalNotFound) {
		t.Fatalf("globex GetApproval(acme gate) error = %v, want ErrApprovalNotFound", err)
	}

	decideErr := db.DecideApproval(globexCtx, acmeRun, actionFetch, store.Decision{Status: store.ApprovalApproved, Actor: approvalOtherActor})
	if !errors.Is(decideErr, store.ErrApprovalNotFound) {
		t.Fatalf("globex DecideApproval(acme gate) error = %v, want ErrApprovalNotFound", decideErr)
	}

	globexPending, err := db.ListPendingApprovals(globexCtx, acmeRun)
	if err != nil {
		t.Fatalf("globex ListPendingApprovals: %v", err)
	}

	if len(globexPending) != 0 {
		t.Fatalf("globex saw %d of acme's approvals, want 0", len(globexPending))
	}

	own, err := db.GetApproval(acmeCtx, acmeRun, actionFetch)
	if err != nil {
		t.Fatalf("acme GetApproval(own gate): %v", err)
	}

	if own.Status != store.ApprovalPending {
		t.Errorf("acme gate = %s, want still pending after the cross-tenant decide attempt", own.Status)
	}
}

// testApprovalHeldSurvivesReconcile proves a parked run is untouched by
// ReconcileInterrupted: its held status, its waiting action row, and its pending
// gate all survive a restart sweep, because a held run never looks running.
func testApprovalHeldSurvivesReconcile[S approvalSuite](t *testing.T, openFn OpenFunc[S]) {
	t.Helper()

	db := openFn(t)
	ctx := t.Context()
	now := time.Date(2026, 6, 20, 9, 0, 0, 0, time.UTC)

	runID := store.NewID()
	createRun(t, db, &store.Run{ID: runID, WorkflowName: workflowAlpha, Status: store.RunHeld, CreatedAt: now})

	waiting := &store.ActionResult{
		RunID:      runID,
		ActionName: actionFetch,
		Runner:     runnerMock,
		Status:     store.ActionWaiting,
	}
	if err := db.UpsertActionResult(ctx, waiting); err != nil {
		t.Fatalf("stage waiting action: %v", err)
	}

	seedApproval(ctx, t, db, runID, actionFetch)

	if _, err := db.ReconcileInterrupted(ctx); err != nil {
		t.Fatalf("reconcile: %v", err)
	}

	run, err := db.GetRun(ctx, runID)
	if err != nil {
		t.Fatalf("get held run: %v", err)
	}

	if run.Status != store.RunHeld || !run.FinishedAt.IsZero() {
		t.Errorf("held run = %s finished=%v, want held and unfinished after reconcile", run.Status, run.FinishedAt)
	}

	results, err := db.ListActionResults(ctx, runID)
	if err != nil {
		t.Fatalf("list actions: %v", err)
	}

	if len(results) != 1 || results[0].Status != store.ActionWaiting {
		t.Errorf("action rows = %#v, want one still waiting", results)
	}

	gate, err := db.GetApproval(ctx, runID, actionFetch)
	if err != nil {
		t.Fatalf("get gate: %v", err)
	}

	if gate.Status != store.ApprovalPending {
		t.Errorf("gate = %s, want still pending after reconcile", gate.Status)
	}
}

// seedApproval stages one pending gate on a run in the workspace ctx carries,
// so the isolation and listing cases have a gate to find in the right tenant.
func seedApproval(ctx context.Context, t *testing.T, db store.ApprovalStore, runID, action string) {
	t.Helper()

	err := db.CreateApproval(ctx, &store.Approval{
		RunID:       runID,
		ActionName:  action,
		WorkspaceID: store.WorkspaceFromContext(ctx),
		Message:     approvalMessage,
	})
	if err != nil {
		t.Fatalf("seed approval %s/%s: %v", runID, action, err)
	}
}

// approvalActionNames extracts action names for a failure message.
func approvalActionNames(approvals []*store.Approval) []string {
	names := make([]string, len(approvals))
	for i, approval := range approvals {
		names[i] = approval.ActionName
	}

	return names
}

// testPruneDeletesApprovalsOfPrunedRuns proves a gate goes with the run it
// belongs to: pruning an old run removes its approval and its message, while a
// recent run's approval stays.
func testPruneDeletesApprovalsOfPrunedRuns[S approvalSuite](t *testing.T, openFn OpenFunc[S]) {
	t.Helper()

	db := openFn(t)
	ctx := t.Context()
	now := time.Date(2026, 6, 10, 0, 0, 0, 0, time.UTC)

	oldRun, recentRun := store.NewID(), store.NewID()

	for runID, created := range map[string]time.Time{oldRun: now.Add(-100 * day), recentRun: now.Add(-day)} {
		createRun(t, db, &store.Run{ID: runID, WorkflowName: workflowAlpha, Status: store.RunHeld, CreatedAt: created})

		if err := db.CreateApproval(ctx, &store.Approval{RunID: runID, ActionName: actionFetch, Message: approvalMessage, CreatedAt: created}); err != nil {
			t.Fatalf("create approval for run %s: %v", runID, err)
		}
	}

	if _, err := db.Prune(ctx, store.PruneOptions{RunsOlderThan: retentionWindow, Now: now}); err != nil {
		t.Fatalf("prune: %v", err)
	}

	if _, err := db.GetApproval(ctx, oldRun, actionFetch); !errors.Is(err, store.ErrApprovalNotFound) {
		t.Errorf("pruned run's approval: err = %v, want ErrApprovalNotFound", err)
	}

	if _, err := db.GetApproval(ctx, recentRun, actionFetch); err != nil {
		t.Errorf("recent run's approval after prune: %v, want it kept", err)
	}
}
