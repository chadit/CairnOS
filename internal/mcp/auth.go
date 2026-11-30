package mcp

import (
	"context"
	"errors"
	"fmt"

	"github.com/chadit/CairnOS/internal/auth"
	"github.com/chadit/CairnOS/internal/store"
)

// Authenticator is the slice of internal/auth the MCP server needs;
// *auth.Authenticator satisfies it. A nil Authenticator means auth is disabled:
// every call authorizes and reads the default workspace, matching the rest of
// the API.
type Authenticator interface {
	// Verify checks a bearer token end to end (signature, claims, denylist)
	// and returns its claims for scope enforcement.
	Verify(ctx context.Context, token string) (*auth.Claims, error)
}

// authorize runs the same verify-then-scope path the gRPC interceptor runs:
// with auth disabled it passes on the default workspace, otherwise the token
// must verify and its scopes must cover the required one. It returns the
// caller's workspace so the handler's store queries filter by the right tenant,
// the same property the gRPC guard gives unary handlers.
func (s *Service) authorize(ctx context.Context, token, requiredScope string) (string, error) {
	if s.authenticator == nil {
		return store.DefaultWorkspace, nil
	}

	if token == "" {
		return store.DefaultWorkspace, fmt.Errorf("%w: missing bearer token: present Authorization: Bearer <token>", errAuthUnauthenticated)
	}

	claims, err := s.authenticator.Verify(ctx, token)
	if err != nil {
		return store.DefaultWorkspace, verifyError(err)
	}

	if !auth.HasScope(claims.Scopes, requiredScope) {
		return store.DefaultWorkspace, fmt.Errorf("%w: this call requires the %s scope", errAuthForbidden, requiredScope)
	}

	return claims.Workspace, nil
}

// verifyError maps a token verification failure onto the canonical wire shape,
// the same split the gRPC guard makes: expiry gets its own code so the client
// re-logs in, every other failure collapses to one opaque auth.unauthenticated
// that tells an attacker nothing about which check tripped.
func verifyError(err error) error {
	if errors.Is(err, auth.ErrTokenExpired) {
		return fmt.Errorf("%w: token expired: exchange your access key for a fresh one", errAuthTokenExpired)
	}

	return fmt.Errorf("%w: invalid token", errAuthUnauthenticated)
}
