package mcp

import "errors"

// Sentinel errors for the MCP server and the registry client: a server or
// client built without a seam it needs, and a registry answer outside 2xx.
// Per-call auth failures travel as the canonical auth.* codes below instead.
var (
	// ErrNoManager reports a server built without a run manager, which the
	// run_workflow tool needs to start runs.
	ErrNoManager = errors.New("mcp: run manager is required")

	// ErrNoStore reports a server built without a run store, which the runs
	// resource and run_workflow's read-back need.
	ErrNoStore = errors.New("mcp: run store is required")

	// ErrNoMemory reports a server built without a memory store, which the
	// query_memory tool needs.
	ErrNoMemory = errors.New("mcp: memory store is required")

	// ErrNoResolver reports a server built without a workflow resolver, which
	// run_workflow needs to turn a name into a flow.
	ErrNoResolver = errors.New("mcp: workflow resolver is required")

	// ErrNoRegistryURL reports a registry client built without a base URL. The
	// publish and import commands gate on the configured registry URL before
	// constructing one, so this only fires on misuse.
	ErrNoRegistryURL = errors.New("mcp: registry url is required")

	// ErrRegistryStatus reports a non-2xx registry response. Its text opens the
	// message the CLI prints, "registry <op>: <status>[: <body>]", which is why
	// it carries no "mcp:" prefix.
	ErrRegistryStatus = errors.New("registry")
)

// Canonical auth errors, whose text is the code the gRPC interceptor answers
// with: a missing scope is auth.forbidden, every token failure collapses to
// auth.unauthenticated so an attacker learns nothing about which check tripped,
// and an expired token gets its own code so a client re-logs in. They live here
// rather than in internal/api to keep the import graph acyclic.
var (
	errAuthUnauthenticated = errors.New("auth.unauthenticated")
	errAuthForbidden       = errors.New("auth.forbidden")
	errAuthTokenExpired    = errors.New("auth.token_expired")
)
