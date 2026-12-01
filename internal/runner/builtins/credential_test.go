package builtins_test

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"testing"

	"github.com/chadit/CairnOS/internal/config"
	"github.com/chadit/CairnOS/internal/credentials"
	"github.com/chadit/CairnOS/internal/environ"
	"github.com/chadit/CairnOS/internal/nettest"
	"github.com/chadit/CairnOS/internal/runner/builtins"
	"github.com/chadit/CairnOS/internal/secrets"
	"github.com/chadit/CairnOS/pkg/runner"
)

// Shared fixtures for the credential (bearer token) tests across the http and
// mcp_client runners.
const (
	credentialKey     = "credential"
	defaultHeadersKey = "default_headers"
	authHeader        = "Authorization"
	bearerPrefix      = "Bearer "
	credName          = "saas_api"
	credToken         = "s3cr3t-bearer-value-xyz"
	unknownCred       = "no_such_cred"
)

// fakeTokenLookup is a test TokenLookup. It mints a fixed token per known
// credential name, counts Token calls, and can be set to fail, so runner tests
// drive bearer injection, header precedence, unknown-credential rejection, and
// the mint-failure path without a live OAuth2 endpoint. The internal Manager
// satisfies the same interface, so these tests exercise the real wiring seam.
type fakeTokenLookup struct {
	tokens map[string]string
	err    error

	mu    sync.Mutex
	calls int
}

// Token implements builtins.TokenLookup.
func (f *fakeTokenLookup) Token(_ context.Context, name string) (string, error) {
	f.mu.Lock()
	f.calls++
	f.mu.Unlock()

	if f.err != nil {
		return "", f.err
	}

	token, ok := f.tokens[name]
	if !ok {
		return "", fmt.Errorf("fake: no token for %q", name)
	}

	return token, nil
}

// Has implements builtins.TokenLookup.
func (f *fakeTokenLookup) Has(name string) bool {
	_, ok := f.tokens[name]

	return ok
}

// callCount reports how many times Token was minted, so a test can assert a
// credential was consulted (or, for the header-precedence case, was not).
func (f *fakeTokenLookup) callCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()

	return f.calls
}

// buildThroughRegistry registers factory under name and builds it with cfg
// through BuildAll, the path a real startup takes, so a credential rejection
// surfaces exactly where the runner one would.
func buildThroughRegistry(t *testing.T, name string, factory runner.Factory, cfg map[string]any) error {
	t.Helper()

	registry := runner.NewRegistry()
	if err := registry.Register(name, factory); err != nil {
		t.Fatalf("register %s: %v", name, err)
	}

	if err := registry.BuildAll(map[string]map[string]any{name: cfg}); err != nil {
		return fmt.Errorf("build all: %w", err)
	}

	return nil
}

// TestCredentialBuildRejectsUnknownAndUnwired proves both credential-aware
// factories fail at registry BuildAll when a runner names a credential the
// lookup does not know, or when no lookup is wired at all. A typo or a missing
// manager must surface at startup, not on the first request.
func TestCredentialBuildRejectsUnknownAndUnwired(t *testing.T) {
	t.Parallel()

	known := &fakeTokenLookup{tokens: map[string]string{credName: credToken}}

	cases := []struct {
		factory runner.Factory
		cfg     map[string]any
		name    string
		runner  string
	}{
		{
			name:    "http unknown credential",
			runner:  builtins.HTTPName,
			factory: builtins.HTTPFactoryWithCredentials(known),
			cfg:     map[string]any{credentialKey: unknownCred},
		},
		{
			name:    "http credential with no lookup wired",
			runner:  builtins.HTTPName,
			factory: builtins.HTTPFactoryWithCredentials(nil),
			cfg:     map[string]any{credentialKey: credName},
		},
		{
			name:    "mcp_client unknown credential",
			runner:  builtins.MCPClientName,
			factory: builtins.MCPClientFactoryWithCredentials(known, nil),
			cfg:     map[string]any{serverURLKey: exampleMCP, toolKey: echoTool, credentialKey: unknownCred, allowPrivateKey: true},
		},
		{
			name:    "mcp_client credential with no lookup wired",
			runner:  builtins.MCPClientName,
			factory: builtins.MCPClientFactoryWithCredentials(nil, nil),
			cfg:     map[string]any{serverURLKey: exampleMCP, toolKey: echoTool, credentialKey: credName, allowPrivateKey: true},
		},
	}

	for _, tt := range cases {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			err := buildThroughRegistry(t, tt.runner, tt.factory, tt.cfg)
			if !errors.Is(err, builtins.ErrConfigValue) {
				t.Fatalf("BuildAll error = %v, want ErrConfigValue", err)
			}
		})
	}
}

// tokenClientID and tokenClientSecretRef are the client id and secret ref of
// the credential whose token endpoint is unreachable, and the two addresses
// the runners that mint from it aim at.
const (
	tokenClientID        = "cairnos-runner"
	tokenClientSecretRef = "token_client_secret"
	credentialTarget     = "https://api.example.test/v1"
	credentialMCPServer  = "https://mcp.example.test/mcp"
)

// unreachableTokenManager builds a real credentials manager with one
// client_credentials credential, credName, whose token endpoint carries the
// secret path and query markers and whose transport never reaches a host, so
// every mint fails at the transport level.
func unreachableTokenManager(t *testing.T) *credentials.Manager {
	t.Helper()

	tokenURL := "https://auth.example.test/oauth/" + secretPath + "/token?" + secretQueryKey + "=" + secretQuery
	creds := map[string]config.Credential{credName: {
		Grant: config.GrantClientCredentials, TokenURL: tokenURL, ClientID: tokenClientID, ClientSecretRef: tokenClientSecretRef,
	}}
	resolver := secrets.NewEnvWith(environ.Map(map[string]string{secrets.EnvPrefix + strings.ToUpper(tokenClientSecretRef): "client-secret"}))

	manager, err := credentials.New(t.Context(), creds, resolver, func(bool) *http.Client {
		return &http.Client{Transport: nettest.Unreachable(errNoRoute)}
	})
	if err != nil {
		t.Fatalf("new credentials manager: %v", err)
	}

	return manager
}

// TestCredentialMintFailureKeepsTheTokenEndpointOut covers a token mint that
// fails at the transport level, through the http runner and the mcp_client
// bearer transport. Each failure keeps its runner's code and the transport
// failure in its chain, and its text prints no piece of the token endpoint.
func TestCredentialMintFailureKeepsTheTokenEndpointOut(t *testing.T) {
	t.Parallel()

	cases := []struct {
		run      func(t *testing.T, manager *credentials.Manager) error
		name     string
		wantCode string
	}{
		{name: builtins.HTTPName, wantCode: builtins.HTTPName + ".credential", run: func(t *testing.T, manager *credentials.Manager) error {
			t.Helper()

			fetch, err := builtins.NewHTTPWithCredentials(map[string]any{credentialKey: credName}, &http.Client{Transport: nettest.Unreachable(errNoRoute)}, manager)
			if err != nil {
				t.Fatalf("new http: %v", err)
			}

			_, err = fetch.Execute(t.Context(), httpTask(map[string]any{urlKey: credentialTarget}))

			return err
		}},
		{name: builtins.MCPClientName, wantCode: builtins.MCPClientName + ".network", run: func(t *testing.T, manager *credentials.Manager) error {
			t.Helper()

			client, err := builtins.NewMCPClient(map[string]any{serverURLKey: credentialMCPServer, toolKey: echoTool, credentialKey: credName},
				manager, nettest.Unreachable(errNoRoute))
			if err != nil {
				t.Fatalf("new mcp client: %v", err)
			}

			_, err = client.Execute(t.Context(), mcpTask(map[string]any{textKey: echoInput}))

			return err
		}},
	}

	for _, tt := range cases {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			err := tt.run(t, unreachableTokenManager(t))

			classified := classifiedError(t, err)
			if classified.Code != tt.wantCode {
				t.Fatalf("code = %q, want %s (%v)", classified.Code, tt.wantCode, err)
			}

			if !errors.Is(err, errNoRoute) {
				t.Fatalf("errors.Is(%v, errNoRoute) = false, want the transport failure kept", err)
			}

			requireOmitsAddressSecrets(t, err)
		})
	}
}

// TestCredentialMintTheCallerEndedIsUnclassified covers a token mint under a
// context the caller already ended, through the http runner and the mcp_client
// bearer transport. The caller already knows why it stopped, so each comes back
// unclassified with the context's error kept, not as a transient credential or
// network failure.
func TestCredentialMintTheCallerEndedIsUnclassified(t *testing.T) {
	t.Parallel()

	paths := []struct {
		run  func(ctx context.Context, t *testing.T, manager *credentials.Manager) error
		name string
	}{
		{name: builtins.HTTPName, run: func(ctx context.Context, t *testing.T, manager *credentials.Manager) error {
			t.Helper()

			fetch, err := builtins.NewHTTPWithCredentials(map[string]any{credentialKey: credName}, &http.Client{Transport: nettest.Unreachable(errNoRoute)}, manager)
			if err != nil {
				t.Fatalf("new http: %v", err)
			}

			_, err = fetch.Execute(ctx, httpTask(map[string]any{urlKey: credentialTarget}))

			return err
		}},
		{name: builtins.MCPClientName, run: func(ctx context.Context, t *testing.T, manager *credentials.Manager) error {
			t.Helper()

			client, err := builtins.NewMCPClient(map[string]any{serverURLKey: credentialMCPServer, toolKey: echoTool, credentialKey: credName},
				manager, nettest.Unreachable(errNoRoute))
			if err != nil {
				t.Fatalf("new mcp client: %v", err)
			}

			_, err = client.Execute(ctx, mcpTask(map[string]any{textKey: echoInput}))

			return err
		}},
	}

	for _, path := range paths {
		for _, stop := range stopCases() {
			t.Run(path.name+"/"+stop.name, func(t *testing.T) {
				t.Parallel()

				ended := &handEnded{done: make(chan struct{}), err: stop.cause}
				close(ended.done)

				requireCallerStop(t, path.run(ended, t, unreachableTokenManager(t)), stop.cause)
			})
		}
	}
}
