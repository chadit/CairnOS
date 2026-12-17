package api

import (
	"context"
	"fmt"
	"log/slog"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	cairnosv1 "github.com/chadit/CairnOS/internal/api/gen/cairnos/v1"
	"github.com/chadit/CairnOS/internal/cairnerr"
	"github.com/chadit/CairnOS/internal/engine"
	"github.com/chadit/CairnOS/internal/store"
)

// Actor fallbacks when no authenticated subject is available: a request that
// carried no bearer token is recorded as "local".
const (
	actorLocal              = "local"
	msgWorkflowNameRequired = "workflow_name is required"
)

// governanceService implements cairnos.v1.GovernanceService over the pause,
// spend, and audit stores, the run manager (for terminate), and the workflow
// resolver (for budget state read from the file). Budgets are file-defined,
// so there is no SetBudget here: the service reads spend-versus-limit state and
// runs the admin control actions, each one audit-logged.
type governanceService struct {
	cairnosv1.UnimplementedGovernanceServiceServer

	pauses        store.WorkflowPauseStore
	spend         store.SpendLedger
	auditLog      store.AuditLog
	manager       *Manager
	resolver      *WorkflowResolver
	authenticator Authenticator
	logger        *slog.Logger
}

// GetWorkflowBudgetState reports the workflow's current-period spend, its
// configured limit and period, and whether it is paused. The budget spec
// comes from the workflow file; spend comes from the store; the period start
// is computed the same way the engine computes it, so the figure the UI sees
// is the figure enforcement uses.
func (s *governanceService) GetWorkflowBudgetState(ctx context.Context, req *cairnosv1.GetWorkflowBudgetStateRequest) (*cairnosv1.GetWorkflowBudgetStateResponse, error) {
	name := req.GetWorkflowName()
	if name == "" {
		return nil, errorStatus(codes.InvalidArgument, &cairnerr.Error{Code: CodeInvalidArgument, Message: msgWorkflowNameRequired})
	}

	_, paused, err := s.pauses.GetWorkflowPause(ctx, name)
	if err != nil {
		return nil, CanonicalStatus(err)
	}

	resp := &cairnosv1.GetWorkflowBudgetStateResponse{WorkflowName: name, Paused: paused}

	flow, resolveErr := s.resolver.Resolve(name)
	if resolveErr != nil {
		if status.Code(resolveErr) != codes.NotFound {
			return nil, resolveErr
		}

		// A workflow with no loadable file still answers the pause question,
		// with the budget fields zero and has_budget false. The resolver logs
		// and skips a file it cannot parse, so that case arrives as NotFound.
		return resp, nil
	}

	if flow.Budget == nil {
		return resp, nil
	}

	spend, err := s.spend.SpendSince(ctx, name, engine.PeriodStart(flow.Budget.Period, time.Now()))
	if err != nil {
		return nil, CanonicalStatus(err)
	}

	resp.HasBudget = true
	resp.Period = flow.Budget.Period
	resp.LimitUsd = flow.Budget.LimitUSD
	resp.OnExceed = flow.Budget.OnExceed
	resp.SpendUsd = spend

	return resp, nil
}

// PauseWorkflow blocks new runs of a workflow until it is resumed, writing an
// audit row naming the actor. In-flight runs finish; the engine and scheduler
// honor the flag for new runs.
func (s *governanceService) PauseWorkflow(ctx context.Context, req *cairnosv1.PauseWorkflowRequest) (*cairnosv1.PauseWorkflowResponse, error) {
	name := req.GetWorkflowName()
	if name == "" {
		return nil, errorStatus(codes.InvalidArgument, &cairnerr.Error{Code: CodeInvalidArgument, Message: msgWorkflowNameRequired})
	}

	actor := actorFromContext(ctx, s.authenticator)

	if err := s.pauses.SetWorkflowPause(ctx, &store.WorkflowPause{WorkflowName: name, Actor: actor, Reason: req.GetReason()}); err != nil {
		return nil, CanonicalStatus(err)
	}

	s.audit(ctx, &store.AuditEntry{Actor: actor, Action: store.AuditActionPause, Target: name, Detail: req.GetReason()})

	return &cairnosv1.PauseWorkflowResponse{WorkflowName: name, Paused: true}, nil
}

// ResumeWorkflow lifts a workflow's pause flag and audits the lift. The
// resumed flag is false when the workflow was not paused, so a redundant
// resume is a reported no-op rather than an error.
func (s *governanceService) ResumeWorkflow(ctx context.Context, req *cairnosv1.ResumeWorkflowRequest) (*cairnosv1.ResumeWorkflowResponse, error) {
	name := req.GetWorkflowName()
	if name == "" {
		return nil, errorStatus(codes.InvalidArgument, &cairnerr.Error{Code: CodeInvalidArgument, Message: msgWorkflowNameRequired})
	}

	actor := actorFromContext(ctx, s.authenticator)

	resumed, err := s.pauses.ClearWorkflowPause(ctx, name)
	if err != nil {
		return nil, CanonicalStatus(err)
	}

	s.audit(ctx, &store.AuditEntry{Actor: actor, Action: store.AuditActionResume, Target: name})

	return &cairnosv1.ResumeWorkflowResponse{WorkflowName: name, Resumed: resumed}, nil
}

// TerminateRun cancels an active run through the same manager path CancelRun
// uses, then audits the termination. A run not active here (finished or
// started elsewhere) answers FAILED_PRECONDITION, the same as CancelRun.
func (s *governanceService) TerminateRun(ctx context.Context, req *cairnosv1.TerminateRunRequest) (*cairnosv1.TerminateRunResponse, error) {
	runID := req.GetRunId()
	if runID == "" {
		return nil, errorStatus(codes.InvalidArgument, &cairnerr.Error{Code: CodeInvalidArgument, Message: "run_id is required"})
	}

	if !s.manager.Cancel(ctx, runID) {
		return nil, errorStatus(codes.FailedPrecondition,
			&cairnerr.Error{Code: CodeRunNotManaged, Message: fmt.Sprintf("run %s is not active on this server; terminate it where it was started", runID)})
	}

	s.audit(ctx, &store.AuditEntry{Actor: actorFromContext(ctx, s.authenticator), Action: store.AuditActionTerminate, Target: runID})

	return &cairnosv1.TerminateRunResponse{RunId: runID, Status: cancelAckStatus}, nil
}

// ListAudit lists governance audit rows newest-first under the request limit.
func (s *governanceService) ListAudit(ctx context.Context, req *cairnosv1.ListAuditRequest) (*cairnosv1.ListAuditResponse, error) {
	limit := int(req.GetLimit())
	if limit <= 0 {
		limit = defaultListLimit
	}

	entries, err := s.auditLog.ListAudit(ctx, limit)
	if err != nil {
		return nil, CanonicalStatus(err)
	}

	out := make([]*cairnosv1.AuditEntry, 0, len(entries))
	for _, entry := range entries {
		out = append(out, protoAuditEntry(entry))
	}

	return &cairnosv1.ListAuditResponse{Entries: out}, nil
}

// audit writes one append-only governance row, logging a write failure rather
// than failing the control action: the action already happened, and losing
// the audit row must not undo it or surface as the caller's error.
func (s *governanceService) audit(ctx context.Context, entry *store.AuditEntry) {
	if err := s.auditLog.AppendAudit(ctx, entry); err != nil {
		s.logger.Error("append governance audit", "action", entry.Action, "target", entry.Target, logKeyError, err)
	}
}
