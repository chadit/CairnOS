package api

import (
	"errors"
	"strings"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/structpb"

	cairnosv1 "github.com/chadit/CairnOS/internal/api/gen/cairnos/v1"
	"github.com/chadit/CairnOS/internal/cairnerr"
	"github.com/chadit/CairnOS/internal/engine"
)

// API-layer canonical codes (api.* prefix; see the package doc). Engine and
// workflow codes pass through untouched.
const (
	codeWorkflowNotFound   = "api.workflow_not_found"
	codeRunNotFound        = "api.run_not_found"
	codeMemoryNotFound     = "api.memory_not_found"
	codeDocumentNotFound   = "api.document_not_found"
	codeUnknownLanguage    = "api.unknown_language"
	codeBreakerNotFound    = "api.breaker_not_found"
	codeSuggestionNotFound = "api.suggestion_not_found"
	CodeRunFinished        = "api.run_finished"
	CodeRunNotManaged      = "api.run_not_managed"
	codeReplayHashMismatch = "api.replay_hash_mismatch"
	// codeRunNotHeld refuses an approval decision on a run that is not
	// parked: a finished run can still own an orphaned pending gate (a
	// failure or cancel beat the approval branch), and deciding it must not
	// resurrect the terminal run.
	codeRunNotHeld = "api.run_not_held"
	// codeNoPendingApproval reports an approval decision with no gate left
	// to decide.
	codeNoPendingApproval = "api.no_pending_approval"
	// codeApprovalNotFound reports a decision aimed at a gate the run does
	// not hold pending: an action_name that names no approval gate, or one a
	// concurrent decision already settled.
	codeApprovalNotFound = "api.approval_not_found"
	// codeApprovalAmbiguous reports an omitted action_name when several
	// gates are pending; the message lists them so the caller reruns with
	// one.
	codeApprovalAmbiguous = "api.approval_ambiguous"
	// codeWorkflowNameMismatch reports a save or inline run whose definition
	// name differs from the {workflow_name} path param. Without the check a
	// save could strand a file the resolver maps under a different name than
	// the URL the client used.
	codeWorkflowNameMismatch = "api.workflow_name_mismatch"
	// codeWorkflowSymlink reports a save whose target in the workflows
	// directory is a symlink. Writing through it would let the API edit the
	// file it points at, which may be an operator file the exec gate trusts.
	codeWorkflowSymlink = "api.workflow_symlink"
	// codeWorkflowsDirNotWritable reports a save into a workflows directory the
	// server's user cannot create files in. A save replaces the file through a
	// new one beside it, so a writable file in a read-only directory is not
	// enough.
	codeWorkflowsDirNotWritable = "api.workflows_dir_not_writable"
	// codeRevokeTargetNotFound reports a Revoke of a token or key id with no
	// record in the caller's workspace. A missing id and one in another
	// workspace share it, so one tenant cannot probe another's ids.
	codeRevokeTargetNotFound = "api.revoke_target_not_found"
	// CodeIdentityNotFound reports a send addressed to a messaging identity
	// the registry never held: the caller named an identity this serve was
	// not configured with, which is a caller mistake rather than a transport
	// failure.
	CodeIdentityNotFound = "api.identity_not_found"
	// CodeChatDisabled reports a conversational request on a node whose chat
	// surface is off. The peer asked for something this serve is not configured
	// to do, which is a precondition rather than a missing route.
	CodeChatDisabled    = "api.chat_disabled"
	CodeInvalidArgument = "api.invalid_argument"
	codeUnimplemented   = "api.unimplemented"
	codeInternal        = "api.internal"
)

// Canonical agent.* codes the agent loop's errors map onto.
const (
	codeAgentBudgetExhausted = "agent.budget_exhausted"
	codeAgentMaxIterations   = "agent.max_iterations"
	codeAgentBadToolCall     = "agent.bad_tool_call"
	codeAgentDriverIncapable = "agent.driver_incapable"
)

// Canonical auth.* codes: a missing or bad token is auth.unauthenticated, a
// token past exp is auth.token_expired (both UNAUTHENTICATED), a valid token
// without the method's scope is auth.forbidden (PERMISSION_DENIED via the
// auth.* prefix fallback), and a login against a server running with auth
// disabled is auth.disabled (FAILED_PRECONDITION).
const (
	codeAuthUnauthenticated = "auth.unauthenticated"
	codeAuthTokenExpired    = "auth.token_expired" // #nosec G101 -- holds the error code a client gets when its token has expired, not a token
	codeAuthForbidden       = "auth.forbidden"
	codeAuthDisabled        = "auth.disabled"

	// codeAuthTooManyLogins maps to RESOURCE_EXHAUSTED: an unauthenticated
	// Login flood that the concurrency cap or the per-peer rate limit refused
	// before it could pin memory in argon2id work.
	codeAuthTooManyLogins = "auth.too_many_logins"
)

// Canonical code prefixes used by the family fallback in grpcCodeFor.
const (
	prefixWorkflow = "workflow."
	prefixConfig   = "config."
	prefixAuth     = "auth."
	prefixAPI      = "api."
)

// grpcCodeFor maps a canonical dotted code to its gRPC status code. Exact codes
// first, then family prefixes, then INTERNAL.
func grpcCodeFor(code string) codes.Code {
	if mapped, exact := exactGRPCCode(code); exact {
		return mapped
	}

	switch {
	case strings.HasPrefix(code, prefixWorkflow), strings.HasPrefix(code, prefixConfig):
		return codes.InvalidArgument
	case strings.HasPrefix(code, prefixAuth):
		return codes.PermissionDenied
	case strings.HasPrefix(code, prefixAPI):
		return apiGRPCCode(code)
	default:
		return codes.Internal
	}
}

// exactGRPCCode covers the table rows keyed by a specific code.
func exactGRPCCode(code string) (codes.Code, bool) {
	switch code {
	case engine.CodeRunnerRateLimited, codeAgentBudgetExhausted, codeAgentMaxIterations, codeAuthTooManyLogins:
		return codes.ResourceExhausted, true
	case engine.CodeCircuitOpen:
		return codes.Unavailable, true
	case engine.CodeActionTimeout, engine.CodeRunTimeout:
		return codes.DeadlineExceeded, true
	case engine.CodeCanceled:
		return codes.Canceled, true
	case engine.CodePreconditionFailed, codeAgentBadToolCall, codeAgentDriverIncapable:
		return codes.FailedPrecondition, true
	case engine.CodeRunnerPermanent:
		return codes.InvalidArgument, true
	case codeAuthUnauthenticated, codeAuthTokenExpired:
		return codes.Unauthenticated, true
	case codeAuthDisabled:
		return codes.FailedPrecondition, true
	default:
		return codes.Internal, false
	}
}

// apiGRPCCode maps the API-layer codes the transport itself produces.
func apiGRPCCode(code string) codes.Code {
	switch code {
	case codeWorkflowNotFound, codeRunNotFound, codeMemoryNotFound, codeBreakerNotFound,
		codeSuggestionNotFound, CodeIdentityNotFound, codeApprovalNotFound:
		return codes.NotFound
	case CodeRunFinished, CodeRunNotManaged, CodeChatDisabled:
		return codes.FailedPrecondition
	case CodeInvalidArgument, codeWorkflowNameMismatch:
		return codes.InvalidArgument
	case codeUnimplemented:
		return codes.Unimplemented
	default:
		return codes.Internal
	}
}

// ProtoError renders a canonical error for the wire: status details on gRPC,
// the error envelope over HTTP, RunEvent.error in streams, and the A2A task
// error. Details that cannot become a Struct (non-JSON values) are dropped
// rather than failing the whole response; the code and message still travel.
func ProtoError(cerr *cairnerr.Error) *cairnosv1.Error {
	if cerr == nil {
		return nil
	}

	out := &cairnosv1.Error{Code: cerr.Code, Message: cerr.Message}

	if len(cerr.Details) > 0 {
		if details, err := structpb.NewStruct(cerr.Details); err == nil {
			out.Details = details
		}
	}

	return out
}

// grpcStatusError is a canonical failure in its gRPC shape. status.FromError
// asks for GRPCStatus before anything else, so the code and details reach the
// client as built. Error leaves out the "rpc error: code = ..." framing, so a
// caller's fmt.Errorf prefix reaches the wire as "<operation>: <message>".
type grpcStatusError struct {
	status *status.Status
}

// Error returns the status message alone.
func (e *grpcStatusError) Error() string {
	return e.status.Message()
}

// GRPCStatus hands status.FromError, status.Code, and status.Convert the
// status as built.
func (e *grpcStatusError) GRPCStatus() *status.Status {
	return e.status
}

// errorStatus builds the gRPC error for one canonical failure, carrying the
// full structured error in the status details so gRPC and HTTP clients see the
// same code.
func errorStatus(grpcCode codes.Code, cerr *cairnerr.Error) error {
	base := status.New(grpcCode, cerr.Message)

	detailed, err := base.WithDetails(ProtoError(cerr))
	if err != nil {
		// The detail failed to marshal; the bare status still carries the
		// right gRPC code and message.
		return &grpcStatusError{status: base}
	}

	return &grpcStatusError{status: detailed}
}

// CanonicalStatus classifies any error into the canonical gRPC shape:
// cairnerr values map through the code table, everything else is INTERNAL.
// The A2A and messaging adapters funnel their errors through it so their
// clients see the same codes a native API client does.
func CanonicalStatus(err error) error {
	if list, isList := errors.AsType[cairnerr.Errors](err); isList && len(list) > 0 {
		return errorStatus(grpcCodeFor(list[0].Code), aggregateError(list))
	}

	if cerr, isCanonical := errors.AsType[*cairnerr.Error](err); isCanonical {
		return errorStatus(grpcCodeFor(cerr.Code), cerr)
	}

	return errorStatus(codes.Internal, &cairnerr.Error{Code: codeInternal, Message: err.Error()})
}

// aggregateError folds a validation error list into one canonical error: the
// first code leads (it decides the gRPC code), and every individual problem
// rides in details.errors so clients can fix a file in one pass.
func aggregateError(list cairnerr.Errors) *cairnerr.Error {
	items := make([]any, 0, len(list))
	for _, item := range list {
		items = append(items, map[string]any{"code": item.Code, "message": item.Message})
	}

	return &cairnerr.Error{
		Code:    list[0].Code,
		Message: list.Error(),
		Details: map[string]any{"errors": items},
	}
}
