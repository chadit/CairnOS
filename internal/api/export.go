package api

import (
	"google.golang.org/grpc/codes"

	"github.com/chadit/CairnOS/internal/cairnerr"
)

// The constructors below build the errors internal/a2a and internal/messaging
// answer with. Both are protocol adapters over behavior this package fronts, so
// they reuse this one error-mapping path, CanonicalStatus included, rather than
// duplicating the status table, and the canonical code strings stay in
// status.go where the gRPC mapping reads them.

// WireRunFinished builds the FailedPrecondition error returned when a cancel
// targets a run that already reached a terminal state.
func WireRunFinished(runID, status string) error {
	return errorStatus(codes.FailedPrecondition,
		cairnerr.Newf(codeRunFinished, "run %s already finished as %s", runID, status))
}

// WireRunNotManaged builds the FailedPrecondition error returned when a cancel
// targets a run this server did not start (finished, unknown, or started on
// another node).
func WireRunNotManaged(runID string) error {
	return errorStatus(codes.FailedPrecondition,
		cairnerr.Newf(codeRunNotManaged, "run %s was not started by this server; cancel it where it was started", runID))
}

// WireInvalidArgument builds the InvalidArgument error for a request the
// messaging service rejects before any transport call: an unparseable target
// or an empty body. Callers get the same api.invalid_argument code a
// native handler produces for a malformed field.
func WireInvalidArgument(format string, args ...any) error {
	return errorStatus(codes.InvalidArgument, cairnerr.Newf(codeInvalidArgument, format, args...))
}

// WireIdentityNotFound builds the NotFound error for a send addressed to an
// identity the messaging registry does not hold.
func WireIdentityNotFound(name string) error {
	return errorStatus(codes.NotFound,
		cairnerr.Newf(codeIdentityNotFound, "no messaging identity named %q is configured", name))
}

// WireChatDisabled builds the FailedPrecondition error for an A2A conversation
// request on a node whose chat surface is off. A peer gets a precondition
// rather than an empty reply, so a misconfigured node is distinguishable from
// an agent with nothing to say.
func WireChatDisabled() error {
	return errorStatus(codes.FailedPrecondition,
		cairnerr.New(codeChatDisabled, "chat is not enabled on this node; no conversational surface is configured"))
}
