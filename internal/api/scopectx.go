package api

import (
	"context"

	"github.com/chadit/CairnOS/internal/auth"
)

// scopesCtxKey is the unexported type for the granted-scopes context value, so
// no other package can collide with this key. The interceptor stores the
// verified token's scopes under it so a handler can make a finer check the
// method table cannot express: a confirmed workflow trigger needs
// write:workflow on top of chat:session.
type scopesCtxKey struct{}

// scopesFromContext reads the granted scopes off the context. The second result
// is false when no scopes were stamped, which is the auth-disabled case: every
// in-handler scope check then passes, matching the interceptor's behavior of
// not running at all when auth is off.
func scopesFromContext(ctx context.Context) ([]string, bool) {
	scopes, ok := ctx.Value(scopesCtxKey{}).([]string)

	return scopes, ok
}

// HasScope reports whether the handler's context carries a scope. When no
// scopes were stamped (auth disabled) it returns true, so a handler-level check
// never blocks a node running without auth, the same posture the interceptor
// takes.
func HasScope(ctx context.Context, required string) bool {
	scopes, present := scopesFromContext(ctx)
	if !present {
		return true
	}

	return auth.HasScope(scopes, required)
}

// subjectCtxKey is the unexported type for the caller-subject context value:
// the key id for an access-key token, the IdP subject for an OAuth login. The
// A2A path needs it to match a proposal against the peer that opened it, since
// the workspace cannot tell two callers in one tenant apart.
type subjectCtxKey struct{}

// SubjectFromContext reads the caller's subject off the context. The second
// result is false when no token rode the call, which is the auth-disabled and
// public-method case.
func SubjectFromContext(ctx context.Context) (string, bool) {
	subject, ok := ctx.Value(subjectCtxKey{}).(string)

	return subject, ok
}
