package builtins_test

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/chadit/CairnOS/internal/nettest"
	"github.com/chadit/CairnOS/internal/runner/builtins"
	"github.com/chadit/CairnOS/pkg/runner"
)

// guardTimeout is the token client's bound in these tests; the value is
// immaterial because the guard refuses or allows at dial, well before it.
const guardTimeout = 5 * time.Second

// allowPrivateKey is the per-runner opt-out config key under test.
const allowPrivateKey = "allow_private_targets"

// blockedTargetSuffix is the dotted suffix every runner's egress refusal
// carries, so a test can assert the classification without hardcoding the
// runner name.
const blockedTargetSuffix = ".blocked_target"

// fileTarget is the file:// URL the scheme-guard cases aim a runner at.
const fileTarget = "file:///etc/passwd"

// loopbackServer starts an httptest server (bound to 127.0.0.1) that answers
// every request with a 200, so a fetch that reaches it is observable as a
// success and a fetch that the guard refuses never lands. Real sockets on
// purpose: the guard under test refuses at dial, and there is no dial to
// refuse when the fixture answers in memory.
func loopbackServer(t *testing.T) *httptest.Server {
	t.Helper()

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
		writeBody(t, w, "ok")
	}))
	t.Cleanup(server.Close)

	return server
}

// loopbackMCPServer puts the echo MCP server on a real loopback listener, for
// the same reason loopbackServer opens one.
func loopbackMCPServer(t *testing.T) string {
	t.Helper()

	server := httptest.NewServer(newMCPHandler())
	t.Cleanup(server.Close)

	return server.URL
}

// assertBlocked fails unless err is the permanent blocked_target a runner
// returns when the egress guard refuses a destination.
func assertBlocked(t *testing.T, err error) {
	t.Helper()

	if err == nil {
		t.Fatal("fetch to a blocked target succeeded; want it refused")
	}

	classified, isClassified := errors.AsType[*runner.Error](err)
	if !isClassified {
		t.Fatalf("blocked target error = %v, want a classified *runner.Error", err)
	}

	if classified.Class != runner.ClassPermanent {
		t.Fatalf("blocked target class = %v, want permanent", classified.Class)
	}

	if !strings.HasSuffix(classified.Code, blockedTargetSuffix) {
		t.Fatalf("blocked target code = %q, want a *%s code", classified.Code, blockedTargetSuffix)
	}
}

// TestHTTPRefusesLoopbackByDefault proves the SSRF guard: a fetch to the
// loopback test server is refused with a permanent blocked_target unless the
// operator opts in with allow_private_targets.
func TestHTTPRefusesLoopbackByDefault(t *testing.T) {
	t.Parallel()

	server := loopbackServer(t)

	guarded, err := builtins.HTTPFactoryWithCredentials(nil)(nil)
	if err != nil {
		t.Fatalf("build guarded http runner: %v", err)
	}

	_, err = guarded.Execute(t.Context(), httpTask(map[string]any{urlKey: server.URL}))
	assertBlocked(t, err)
}

// TestHTTPAllowsLoopbackWhenOptedIn proves the opt-out: with
// allow_private_targets = true the IP guard is off and the same loopback fetch
// reaches the server.
func TestHTTPAllowsLoopbackWhenOptedIn(t *testing.T) {
	t.Parallel()

	server := loopbackServer(t)

	guarded, err := builtins.HTTPFactoryWithCredentials(nil)(map[string]any{allowPrivateKey: true})
	if err != nil {
		t.Fatalf("build opted-in http runner: %v", err)
	}

	result, err := guarded.Execute(t.Context(), httpTask(map[string]any{urlKey: server.URL}))
	if err != nil {
		t.Fatalf("opted-in fetch to loopback: %v", err)
	}

	output, isMap := result.Output.(map[string]any)
	if !isMap || output[statusField] != http.StatusOK {
		t.Fatalf("opted-in fetch output = %#v, want a 200 result", result.Output)
	}
}

// TestHTTPRefusesRedirectToLoopback proves the dialer guard covers redirect
// hops: a public-looking first hop that 302s onto a loopback URL is refused,
// because every dial (including the redirect's) routes through the guarded
// dialer's Control. The default-guard client blocks the loopback hop with a
// blocked_target.
func TestHTTPRefusesRedirectToLoopback(t *testing.T) {
	t.Parallel()

	loopback := loopbackServer(t)

	redirector := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, loopback.URL, http.StatusFound)
	}))
	t.Cleanup(redirector.Close)

	guarded, err := builtins.HTTPFactoryWithCredentials(nil)(nil)
	if err != nil {
		t.Fatalf("build guarded http runner: %v", err)
	}

	_, err = guarded.Execute(t.Context(), httpTask(map[string]any{urlKey: redirector.URL}))
	assertBlocked(t, err)
}

// TestHTTPRefusesRedirectToFileScheme proves the redirect scheme re-check: with
// the IP guard opted out (so the loopback redirector is reachable), a redirect
// to a file:// URL is still refused by CheckRedirect, the hop the dialer never
// sees because no dial happens for a file scheme.
func TestHTTPRefusesRedirectToFileScheme(t *testing.T) {
	t.Parallel()

	redirector := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Location", fileTarget)
		w.WriteHeader(http.StatusFound)
	}))
	t.Cleanup(redirector.Close)

	guarded, err := builtins.HTTPFactoryWithCredentials(nil)(map[string]any{allowPrivateKey: true})
	if err != nil {
		t.Fatalf("build opted-in http runner: %v", err)
	}

	_, err = guarded.Execute(t.Context(), httpTask(map[string]any{urlKey: redirector.URL}))
	assertBlocked(t, err)
}

// TestHTTPRefusesFileScheme proves the scheme allowlist: a file:// target is
// refused at request build with a permanent blocked_target, before any dial.
func TestHTTPRefusesFileScheme(t *testing.T) {
	t.Parallel()

	guarded, err := builtins.HTTPFactoryWithCredentials(nil)(nil)
	if err != nil {
		t.Fatalf("build guarded http runner: %v", err)
	}

	_, err = guarded.Execute(t.Context(), httpTask(map[string]any{urlKey: fileTarget}))
	assertBlocked(t, err)
}

// TestWebhookRefusesLoopbackByDefault proves the same guard covers the webhook
// runner: a post to loopback is refused unless allow_private_targets opts in.
func TestWebhookRefusesLoopbackByDefault(t *testing.T) {
	t.Parallel()

	server := loopbackServer(t)

	guarded, err := builtins.WebhookFactory()(nil)
	if err != nil {
		t.Fatalf("build guarded webhook runner: %v", err)
	}

	_, err = guarded.Execute(t.Context(), webhookTask(server.URL, "payload"))
	assertBlocked(t, err)
}

// TestWebhookAllowsLoopbackWhenOptedIn proves the webhook opt-out reaches an
// internal endpoint the operator declared safe.
func TestWebhookAllowsLoopbackWhenOptedIn(t *testing.T) {
	t.Parallel()

	server := loopbackServer(t)

	guarded, err := builtins.WebhookFactory()(map[string]any{allowPrivateKey: true})
	if err != nil {
		t.Fatalf("build opted-in webhook runner: %v", err)
	}

	if _, err := guarded.Execute(t.Context(), webhookTask(server.URL, "payload")); err != nil {
		t.Fatalf("opted-in webhook post to loopback: %v", err)
	}
}

// TestMCPClientRefusesLoopbackByDefault proves the guard covers the MCP
// client's streamable HTTP transport: a server_url at the loopback echo
// server is refused with a permanent blocked_target unless the operator opts
// in with allow_private_targets.
func TestMCPClientRefusesLoopbackByDefault(t *testing.T) {
	t.Parallel()

	guarded, err := builtins.MCPClientFactoryWithCredentials(nil, nil)(map[string]any{
		serverURLKey: loopbackMCPServer(t),
		toolKey:      echoTool,
	})
	if err != nil {
		t.Fatalf("build guarded mcp client: %v", err)
	}

	_, err = guarded.Execute(t.Context(), mcpTask(map[string]any{textKey: echoInput}))
	assertBlocked(t, err)
}

// TestMCPClientAllowsLoopbackWhenOptedIn proves the opt-out: with
// allow_private_targets = true the same loopback call reaches the echo tool
// and returns its output.
func TestMCPClientAllowsLoopbackWhenOptedIn(t *testing.T) {
	t.Parallel()

	guarded, err := builtins.MCPClientFactoryWithCredentials(nil, nil)(map[string]any{
		serverURLKey:    loopbackMCPServer(t),
		toolKey:         echoTool,
		allowPrivateKey: true,
	})
	if err != nil {
		t.Fatalf("build opted-in mcp client: %v", err)
	}

	result, err := guarded.Execute(t.Context(), mcpTask(map[string]any{textKey: echoInput}))
	if err != nil {
		t.Fatalf("opted-in mcp call to loopback: %v", err)
	}

	if result.Output != "echo: "+echoInput {
		t.Fatalf("opted-in mcp call output = %#v, want the echo", result.Output)
	}
}

// TestMCPClientRefusesFileScheme proves the scheme allowlist runs at
// Validate: a file:// server_url fails as a permanent
// mcp_client.blocked_target before any request is built, so nothing dials.
// The opt-out does not weaken it: allow_private_targets drops only the IP
// guard, never the scheme guard.
func TestMCPClientRefusesFileScheme(t *testing.T) {
	t.Parallel()

	guarded, err := builtins.MCPClientFactoryWithCredentials(nil, nil)(map[string]any{
		serverURLKey:    fileTarget,
		toolKey:         echoTool,
		allowPrivateKey: true,
	})
	if err != nil {
		t.Fatalf("build mcp client: %v", err)
	}

	_, err = guarded.Execute(t.Context(), mcpTask(map[string]any{textKey: echoInput}))

	classified, isClassified := errors.AsType[*runner.Error](err)
	if !isClassified {
		t.Fatalf("file scheme error = %v, want a classified *runner.Error", err)
	}

	if classified.Class != runner.ClassPermanent || classified.Code != "mcp_client.blocked_target" {
		t.Fatalf("class/code = %v/%q, want permanent mcp_client.blocked_target", classified.Class, classified.Code)
	}
}

// TestGuardedHTTPClientRefusesLoopbackByDefault proves the exported credentials
// token client carries the same dial-time IP guard as the runner clients: a
// request to a loopback address is refused when allowPrivate is false.
func TestGuardedHTTPClientRefusesLoopbackByDefault(t *testing.T) {
	t.Parallel()

	server := loopbackServer(t)
	client := builtins.GuardedHTTPClient(guardTimeout, false)

	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, server.URL, http.NoBody)
	if err != nil {
		t.Fatalf("new request: %v", err)
	}

	resp, err := client.Do(req)
	if err == nil {
		_ = resp.Body.Close()

		t.Fatal("guarded client reached a loopback address; want it refused at dial")
	}
}

// TestGuardedHTTPClientAllowsLoopbackWhenOptedIn proves the allowPrivate opt-out:
// with the IP guard off, the same loopback request reaches the server, matching
// the runner semantics for internal endpoints.
func TestGuardedHTTPClientAllowsLoopbackWhenOptedIn(t *testing.T) {
	t.Parallel()

	server := loopbackServer(t)
	client := builtins.GuardedHTTPClient(guardTimeout, true)

	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, server.URL, http.NoBody)
	if err != nil {
		t.Fatalf("new request: %v", err)
	}

	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("opted-in guarded client should reach loopback: %v", err)
	}

	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want %d", resp.StatusCode, http.StatusOK)
	}
}

// malformedTarget is an address url.Parse refuses, through the %zz escape,
// with the secret markers in its path and query.
const malformedTarget = "https://hooks.example.test/services/" + secretPath + "%zz?" + secretQueryKey + "=" + secretQuery

// badAddress is one address the target guard refuses, with the pieces of
// itself an error could quote or that it carries as secrets.
type badAddress struct {
	name      string
	address   string
	fragments []string
}

// badAddresses lists the ways an address fails to parse: an unescaped slash
// makes url.Parse read user:password as host:port and quote the password, and a
// stray percent quotes the two characters after it.
func badAddresses() []badAddress {
	return []badAddress{
		{name: "escape in the path", address: malformedTarget, fragments: []string{"%zz"}},
		{
			name:      "password holding a slash",
			address:   "https://" + secretUser + ":" + secretPass + "/word@hooks.example.test/x",
			fragments: []string{secretUser, secretPass},
		},
		{
			name:      "percent inside a password",
			address:   "https://" + secretUser + ":" + secretPass + "%QZ@hooks.example.test/x",
			fragments: []string{secretUser, secretPass, "%QZ"},
		},
		{
			name:    "control character",
			address: "https://hooks.example.test/services/" + secretPath + "\x7f?" + secretQueryKey + "=" + secretQuery,
		},
		{
			name:      "bad port",
			address:   "https://hooks.example.test:" + secretHost + "/services/" + secretPath,
			fragments: []string{secretHost},
		},
		{
			name:      "missing scheme",
			address:   "://" + secretHost + "/" + secretPath + "?" + secretQueryKey + "=" + secretQuery,
			fragments: []string{secretHost},
		},
	}
}

// schemelessAddresses lists addresses with no scheme. url.Parse accepts each by
// reading its first word, the user name or the host, lowercased, as the
// scheme, so the scheme check refuses them rather than the parse.
func schemelessAddresses() []badAddress {
	return []badAddress{
		{
			name:      "user and password with no scheme",
			address:   secretUser + ":" + secretPass + "@hooks.example.test/" + secretPath,
			fragments: []string{secretUser, strings.ToLower(secretUser), secretPass},
		},
		{
			name:      "host and port with no scheme",
			address:   secretHost + ".example.test:443/" + secretPath,
			fragments: []string{secretHost, strings.ToLower(secretHost)},
		},
	}
}

// TestMalformedTargetKeepsTheAddressOutOfTheText covers a target that fails to
// parse or has no scheme, for each runner that guards its target before
// building a request. The failure is a permanent blocked_target whose text
// prints no piece of the address.
func TestMalformedTargetKeepsTheAddressOutOfTheText(t *testing.T) {
	t.Parallel()

	client := &http.Client{Timeout: guardTimeout}

	runners := []struct {
		run  func(t *testing.T, target string) error
		name string
	}{
		{name: builtins.HTTPName, run: func(t *testing.T, target string) error {
			t.Helper()

			fetch, err := builtins.NewHTTPWithCredentials(nil, client, nil)
			if err != nil {
				t.Fatalf("new http: %v", err)
			}

			_, err = fetch.Execute(t.Context(), httpTask(map[string]any{urlKey: target}))

			return err
		}},
		{name: builtins.WebhookName, run: func(t *testing.T, target string) error {
			t.Helper()

			hook, err := builtins.NewWebhook(nil, client)
			if err != nil {
				t.Fatalf("new webhook: %v", err)
			}

			_, err = hook.Execute(t.Context(), webhookTask(target, "ping"))

			return err
		}},
		{name: builtins.MCPClientName, run: func(t *testing.T, target string) error {
			t.Helper()

			mcpClient, err := builtins.NewMCPClient(map[string]any{serverURLKey: target, toolKey: echoTool}, nil, nil)
			if err != nil {
				t.Fatalf("new mcp client: %v", err)
			}

			_, err = mcpClient.Execute(t.Context(), mcpTask(map[string]any{textKey: echoInput}))

			return err
		}},
	}

	for _, bad := range slices.Concat(badAddresses(), schemelessAddresses()) {
		for _, tt := range runners {
			t.Run(bad.name+"/"+tt.name, func(t *testing.T) {
				t.Parallel()

				err := tt.run(t, bad.address)

				assertBlocked(t, err)
				requireOmitsAddressSecrets(t, err, bad.fragments...)
			})
		}
	}
}

// TestMalformedBaseURLKeepsTheAddressOutOfTheText covers a configured base_url
// that fails to parse, has no scheme, or names a scheme other than http or
// https. The failure is a permanent openai.bad_url whose text prints no piece
// of the address.
func TestMalformedBaseURLKeepsTheAddressOutOfTheText(t *testing.T) {
	t.Parallel()

	ftp := badAddress{
		name:      "ftp scheme",
		address:   "ftp://" + secretUser + ":" + secretPass + "@hooks.example.test/" + secretPath,
		fragments: []string{secretUser, secretPass},
	}

	for _, bad := range slices.Concat(badAddresses(), schemelessAddresses(), []badAddress{ftp}) {
		t.Run(bad.name, func(t *testing.T) {
			t.Parallel()

			llm, err := builtins.NewOpenAIFor(builtins.OpenAIName, map[string]any{modelKey: testModel, baseURLKey: bad.address},
				&http.Client{Timeout: guardTimeout}, keyEnv(builtins.OpenAIKeyEnv, testAPIKey))
			if err != nil {
				t.Fatalf("new openai: %v", err)
			}

			_, err = llm.Execute(t.Context(), llmTask(map[string]any{promptKey: testPrompt}))

			classified := classifiedError(t, err)
			if classified.Class != runner.ClassPermanent || classified.Code != builtins.OpenAIName+".bad_url" {
				t.Fatalf("class/code = %v/%q, want permanent %s.bad_url", classified.Class, classified.Code, builtins.OpenAIName)
			}

			requireOmitsAddressSecrets(t, err, bad.fragments...)
		})
	}
}

// TestBaseURLWithNoSchemeSendsNoRequest covers a base_url with no scheme on the
// Anthropic call, the OpenAI stream and the embeddings call. Each fails as its
// own permanent bad_url before any request reaches the server, and its text
// prints no piece of the address.
func TestBaseURLWithNoSchemeSendsNoRequest(t *testing.T) {
	t.Parallel()

	paths := []struct {
		call     func(t *testing.T, baseURL string, client *http.Client) error
		name     string
		wantCode string
	}{
		{name: builtins.AnthropicName, wantCode: builtins.AnthropicName + ".bad_url", call: func(t *testing.T, baseURL string, client *http.Client) error {
			t.Helper()

			llm, err := builtins.NewAnthropicFor(builtins.AnthropicName, map[string]any{modelKey: testModel, baseURLKey: baseURL},
				client, keyEnv(builtins.AnthropicKeyEnv, testAPIKey))
			if err != nil {
				t.Fatalf("new anthropic: %v", err)
			}

			_, err = llm.Execute(t.Context(), llmTask(map[string]any{promptKey: testPrompt}))

			return err
		}},
		{name: builtins.OpenAIName + " stream", wantCode: builtins.OpenAIName + ".bad_url", call: func(t *testing.T, baseURL string, client *http.Client) error {
			t.Helper()

			llm, err := builtins.NewOpenAIFor(builtins.OpenAIName, map[string]any{modelKey: testModel, baseURLKey: baseURL},
				client, keyEnv(builtins.OpenAIKeyEnv, testAPIKey))
			if err != nil {
				t.Fatalf("new openai: %v", err)
			}

			_, err = llm.ExecuteStream(t.Context(), llmTask(map[string]any{promptKey: testPrompt}), make(chan runner.Chunk, streamChunkBufferSize))

			return err
		}},
		{name: caseEmbeddings, wantCode: builtins.OpenAIName + ".embeddings.bad_url", call: func(t *testing.T, baseURL string, client *http.Client) error {
			t.Helper()

			_, err := builtins.NewOpenAIEmbedder("", baseURL, client, keyEnv(builtins.OpenAIKeyEnv, testAPIKey)).Embed(t.Context(), testPrompt)

			return err
		}},
	}

	for _, bad := range schemelessAddresses() {
		for _, path := range paths {
			t.Run(bad.name+"/"+path.name, func(t *testing.T) {
				t.Parallel()

				var arrivals atomic.Int32

				client := nettest.Client(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
					arrivals.Add(1)
				}))

				err := path.call(t, bad.address, client)

				if got := arrivals.Load(); got != 0 {
					t.Fatalf("%d requests reached the server, want none", got)
				}

				classified := classifiedError(t, err)
				if classified.Class != runner.ClassPermanent || classified.Code != path.wantCode {
					t.Fatalf("class/code = %v/%q, want permanent %s", classified.Class, classified.Code, path.wantCode)
				}

				requireOmitsAddressSecrets(t, err, bad.fragments...)
			})
		}
	}
}
