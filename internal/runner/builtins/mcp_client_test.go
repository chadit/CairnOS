package builtins_test

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"io/fs"
	"net/http"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"testing/synctest"

	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/chadit/CairnOS/internal/nettest"
	"github.com/chadit/CairnOS/internal/runner/builtins"
	"github.com/chadit/CairnOS/pkg/runner"
)

// Shared fixture names for the MCP client tests.
const (
	serverURLKey = "server_url"
	commandKey   = "command"
	toolKey      = "tool"
	echoTool     = "echo"
	echoDesc     = "echoes text back"
	textKey      = "text"
	actionMCP    = "mcp"
	echoInput    = "hi"
	echoPrefix   = "echo: "
	echoOutput   = echoPrefix + echoInput
	exampleMCP   = "http://mcp.test"
	stubCommand  = "mcp-server"

	// failTool answers every call with its text argument as a tool error.
	failTool = "fail"
)

// echoArgs is the echo tool's typed input; the SDK derives the input schema
// from it, which is what Describe must translate.
type echoArgs struct {
	Text string `json:"text" jsonschema:"the text to echo back"`
}

// newMCPHandler builds an in-process MCP server with an echo tool and a fail
// tool behind a streamable HTTP endpoint. egress_test.go puts it on a real loopback listener
// because the guard it exercises works at dial; everything else here serves it
// in memory.
func newMCPHandler() http.Handler {
	server := mcp.NewServer(&mcp.Implementation{Name: "cairnos-test", Version: "0.0.1"}, nil)

	mcp.AddTool(server, &mcp.Tool{Name: echoTool, Description: echoDesc},
		func(_ context.Context, _ *mcp.CallToolRequest, args echoArgs) (*mcp.CallToolResult, any, error) {
			return &mcp.CallToolResult{
				Content: []mcp.Content{&mcp.TextContent{Text: echoPrefix + args.Text}},
			}, nil, nil
		})

	mcp.AddTool(server, &mcp.Tool{Name: failTool, Description: "fails with the given text"},
		func(_ context.Context, _ *mcp.CallToolRequest, args echoArgs) (*mcp.CallToolResult, any, error) {
			return &mcp.CallToolResult{
				Content: []mcp.Content{&mcp.TextContent{Text: args.Text}},
				IsError: true,
			}, nil, nil
		})

	return mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return server }, nil)
}

// newMCPServer serves the echo tool over an in-memory listener. The streamable
// transport holds a response open while it writes, so this path needs a real
// server rather than a recorder.
func newMCPServer(t *testing.T) *nettest.Server {
	t.Helper()

	return nettest.NewServer(t, newMCPHandler())
}

// newMCPClient points the runner at server through the fixture transport, so
// the request never leaves the process. The guard the default transport
// carries has its own cases in egress_test.go.
func newMCPClient(t *testing.T, server *nettest.Server, tool string) *builtins.MCPClient {
	t.Helper()

	cfg := map[string]any{serverURLKey: server.URL, toolKey: tool}

	client, err := builtins.NewMCPClient(cfg, nil, server.Transport())
	if err != nil {
		t.Fatalf("new mcp client: %v", err)
	}

	return client
}

// errNoRoute is what the unreachable fixture transport fails with, standing in
// for a dial that never completed.
var errNoRoute = errors.New("fixture transport reached no host")

func mcpTask(params map[string]any) *runner.Task {
	return &runner.Task{RunID: testRunID, ActionName: actionMCP, Params: params, Resolved: true}
}

// TestMCPClientNameFollowsRegistration pins the Runner.Name contract: an
// instance answers with the name it was registered under, so an imported
// block like github_search must not answer mcp_client, while the built-in
// construction paths keep answering mcp_client.
func TestMCPClientNameFollowsRegistration(t *testing.T) {
	t.Parallel()

	cfg := map[string]any{serverURLKey: exampleMCP, toolKey: echoTool}

	cases := []struct {
		name     string
		build    func() (runner.Runner, error)
		wantName string
	}{
		{
			name: "per-name factory reports its block name",
			build: func() (runner.Runner, error) {
				return builtins.MCPClientFactoryForWithCredentials("github_search", nil, nil)(cfg)
			},
			wantName: "github_search",
		},
		{
			name:     "built-in factory reports mcp_client",
			build:    func() (runner.Runner, error) { return builtins.MCPClientFactoryWithCredentials(nil, nil)(cfg) },
			wantName: builtins.MCPClientName,
		},
		{
			name:     "direct constructor reports mcp_client",
			build:    func() (runner.Runner, error) { return builtins.NewMCPClient(cfg, nil, nil) },
			wantName: builtins.MCPClientName,
		},
	}

	for _, tt := range cases {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			instance, err := tt.build()
			if err != nil {
				t.Fatalf("build: %v", err)
			}

			if instance.Name() != tt.wantName {
				t.Fatalf("Name() = %q, want %q", instance.Name(), tt.wantName)
			}
		})
	}
}

// TestMCPClientFactoryForPropagatesConfigErrors keeps the per-name factory
// on the same construction contract as the built-in: a bad block fails the
// build instead of producing a half-configured runner.
func TestMCPClientFactoryForPropagatesConfigErrors(t *testing.T) {
	t.Parallel()

	_, err := builtins.MCPClientFactoryForWithCredentials("github_search", nil, nil)(map[string]any{
		serverURLKey: exampleMCP,
		commandKey:   []any{stubCommand},
		toolKey:      echoTool,
	})
	if err == nil {
		t.Fatal("config with both server_url and command built")
	}
}

func TestMCPClientCallsRemoteTool(t *testing.T) {
	t.Parallel()

	client := newMCPClient(t, newMCPServer(t), echoTool)

	result, err := client.Execute(t.Context(), mcpTask(map[string]any{textKey: echoInput}))
	if err != nil {
		t.Fatalf("execute: %v", err)
	}

	if result.Output != echoOutput {
		t.Fatalf("output = %#v", result.Output)
	}

	if result.Meta[toolKey] != echoTool {
		t.Fatalf("meta = %v", result.Meta)
	}
}

func TestMCPClientDescribeTranslatesSchema(t *testing.T) {
	t.Parallel()

	client := newMCPClient(t, newMCPServer(t), echoTool)

	spec := client.Describe()

	if spec.Name != echoTool || spec.Description != echoDesc {
		t.Fatalf("spec = %+v", spec)
	}

	properties, isMap := spec.InputSchema["properties"].(map[string]any)
	if !isMap {
		t.Fatalf("input schema = %#v", spec.InputSchema)
	}

	if _, hasText := properties[textKey]; !hasText {
		t.Fatalf("schema properties = %#v", properties)
	}

	// The second call must serve the cached spec; identical output is the
	// observable contract.
	if again := client.Describe(); again.Name != spec.Name {
		t.Fatalf("cached spec = %+v", again)
	}
}

func TestMCPClientUnknownToolIsInvalidParams(t *testing.T) {
	t.Parallel()

	client := newMCPClient(t, newMCPServer(t), "ghost")

	_, err := client.Execute(t.Context(), mcpTask(map[string]any{textKey: echoInput}))

	classified, isClassified := errors.AsType[*runner.Error](err)
	if !isClassified {
		t.Fatalf("error %v is not a runner.Error", err)
	}

	if classified.Class != runner.ClassPermanent || classified.Code != "mcp_client.invalid_params" {
		t.Fatalf("class/code = %v/%q, want permanent mcp_client.invalid_params", classified.Class, classified.Code)
	}
}

func TestMCPClientBadArgumentsIsPermanentToolError(t *testing.T) {
	t.Parallel()

	client := newMCPClient(t, newMCPServer(t), echoTool)

	// The schema wants a string; an integer fails the server-side argument
	// validation, which the SDK reports as a tool error result.
	_, err := client.Execute(t.Context(), mcpTask(map[string]any{textKey: int64(7)}))

	classified, isClassified := errors.AsType[*runner.Error](err)
	if !isClassified {
		t.Fatalf("error %v is not a runner.Error", err)
	}

	if classified.Class != runner.ClassPermanent || classified.Code != "mcp_client.tool_error" {
		t.Fatalf("class/code = %v/%q, want permanent mcp_client.tool_error", classified.Class, classified.Code)
	}
}

func TestMCPClientUnreachableServerIsTransient(t *testing.T) {
	t.Parallel()

	// A transport that never reaches the host is the transport-failure case,
	// and it needs no port that has to stay closed. The secret markers check
	// that the server address stays out of the text.
	cfg := map[string]any{
		serverURLKey: nettest.BaseURL + "/mcp/" + secretPath + "?" + secretQueryKey + "=" + secretQuery,
		toolKey:      echoTool,
	}

	client, err := builtins.NewMCPClient(cfg, nil, nettest.Unreachable(errNoRoute))
	if err != nil {
		t.Fatalf("new mcp client: %v", err)
	}

	_, err = client.Execute(t.Context(), mcpTask(map[string]any{textKey: echoInput}))

	classified, isClassified := errors.AsType[*runner.Error](err)
	if !isClassified {
		t.Fatalf("error %v is not a runner.Error", err)
	}

	if classified.Class != runner.ClassTransient {
		t.Fatalf("class = %v, want transient", classified.Class)
	}

	requireOmitsAddressSecrets(t, err)
}

// TestMCPClientDescribePastItsOwnLimitSaysTimedOut covers a server that never
// answers the schema fetch. That fetch runs under the runner's own limit, not a
// caller's, so the description says the call timed out and then gives the
// fetch's own error, with no piece of the address. The bubble's clock waits out
// the limit without real time.
func TestMCPClientDescribePastItsOwnLimitSaysTimedOut(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		cfg := map[string]any{
			serverURLKey: nettest.BaseURL + "/mcp/" + secretPath + "?" + secretQueryKey + "=" + secretQuery,
			toolKey:      echoTool,
		}

		client, err := builtins.NewMCPClient(cfg, nil, nettest.Transport(stallUntilStopped(nil)))
		if err != nil {
			t.Fatalf("new mcp client: %v", err)
		}

		want := "remote MCP tool (schema fetch failed: timed out: call mcp_client: context deadline exceeded)"
		if got := client.Describe().Description; got != want {
			t.Fatalf("description = %q, want %q", got, want)
		}
	})
}

// caseToolWithoutEndpoint names a block that sets a tool but neither server_url
// nor command, which both the Validate and the Describe tests cover.
const caseToolWithoutEndpoint = "tool without endpoint"

// TestMCPClientDescribeRefusesAConfigWithoutAnEndpoint covers Describe on a
// block Validate refuses: an empty one, and one naming a tool with neither
// server_url nor command, which once panicked in connect. The description has
// to carry Validate's own refusal. Describe returns no error, so its text is
// what the test reads.
func TestMCPClientDescribeRefusesAConfigWithoutAnEndpoint(t *testing.T) {
	t.Parallel()

	cases := []struct {
		cfg  map[string]any
		name string
	}{
		{name: "empty block", cfg: map[string]any{}},
		{name: caseToolWithoutEndpoint, cfg: map[string]any{toolKey: echoTool}},
	}

	for _, tt := range cases {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			client, err := builtins.NewMCPClient(tt.cfg, nil, nil)
			if err != nil {
				t.Fatalf("new mcp client: %v", err)
			}

			validateErr := client.Validate(mcpTask(nil))

			refusal, refused := errors.AsType[*runner.Error](validateErr)
			if !refused || refusal.Code != builtins.MCPClientName+".not_configured" {
				t.Fatalf("validate = %v, want an mcp_client.not_configured refusal", validateErr)
			}

			defer func() {
				if recovered := recover(); recovered != nil {
					t.Fatalf("describe panicked: %v", recovered)
				}
			}()

			want := "remote MCP tool (schema fetch failed: " + refusal.Message + ")"
			if got := client.Describe().Description; got != want {
				t.Fatalf("description = %q, want %q", got, want)
			}
		})
	}
}

// TestMCPClientDescribeKeepsTheAddressOutOfTheDescription covers a schema fetch
// that fails on a malformed server_url or an unreachable server. The agent loop
// and chat send the description to the model provider, so it must print no
// piece of the address. errors.Is cannot answer what a description prints.
func TestMCPClientDescribeKeepsTheAddressOutOfTheDescription(t *testing.T) {
	t.Parallel()

	cases := slices.Concat(badAddresses(), schemelessAddresses(), []badAddress{{
		name:      "unreachable server",
		address:   "https://" + secretUser + ":" + secretPass + "@hooks.example.test/mcp/" + secretPath + "?" + secretQueryKey + "=" + secretQuery,
		fragments: []string{secretUser, secretPass},
	}})

	for _, tt := range cases {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			client, err := builtins.NewMCPClient(map[string]any{serverURLKey: tt.address, toolKey: echoTool}, nil, nettest.Unreachable(errNoRoute))
			if err != nil {
				t.Fatalf("new mcp client: %v", err)
			}

			description := client.Describe().Description

			for _, marker := range append([]string{secretPath, secretQuery}, tt.fragments...) {
				if strings.Contains(description, marker) {
					t.Fatalf("description %q prints %s from the server address", description, marker)
				}
			}
		})
	}
}

// TestMCPClientLeavesACallItsCallerEndedUnclassified covers a tool call whose
// context the caller already ended. It shares the connect path the schema fetch
// uses, and comes back unclassified with the context's error kept.
func TestMCPClientLeavesACallItsCallerEndedUnclassified(t *testing.T) {
	t.Parallel()

	cfg := map[string]any{serverURLKey: nettest.BaseURL, toolKey: echoTool}

	client, err := builtins.NewMCPClient(cfg, nil, nettest.Unreachable(errNoRoute))
	if err != nil {
		t.Fatalf("new mcp client: %v", err)
	}

	ctx, cancel := context.WithCancel(t.Context())
	cancel()

	_, err = client.Execute(ctx, mcpTask(map[string]any{textKey: echoInput}))

	requireCallerStop(t, err, context.Canceled)
}

func TestMCPClientValidate(t *testing.T) {
	t.Parallel()

	cases := []struct {
		cfg     map[string]any
		name    string
		wantErr bool
	}{
		{name: "empty config", cfg: nil, wantErr: true},
		{name: caseToolWithoutEndpoint, cfg: map[string]any{toolKey: echoTool}, wantErr: true},
		{name: "endpoint without tool", cfg: map[string]any{serverURLKey: exampleMCP}, wantErr: true},
		{name: "server url and tool", cfg: map[string]any{serverURLKey: exampleMCP, toolKey: echoTool}, wantErr: false},
		{name: "command and tool", cfg: map[string]any{commandKey: []any{stubCommand}, toolKey: echoTool}, wantErr: false},
	}

	for _, tt := range cases {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			client, err := builtins.NewMCPClient(tt.cfg, nil, nil)
			if err != nil {
				t.Fatalf("new mcp client: %v", err)
			}

			err = client.Validate(mcpTask(map[string]any{textKey: echoInput}))

			if gotErr := err != nil; gotErr != tt.wantErr {
				t.Fatalf("validate error = %v, want error %v", err, tt.wantErr)
			}
		})
	}
}

func TestMCPClientRejectsConflictingEndpoints(t *testing.T) {
	t.Parallel()

	_, err := builtins.NewMCPClient(map[string]any{
		serverURLKey: exampleMCP,
		commandKey:   []any{stubCommand},
		toolKey:      echoTool,
	}, nil, nil)
	if err == nil {
		t.Fatal("config with both server_url and command built")
	}
}

// notABool is an allow_private_targets value of the wrong type, which the MCP
// client's config decoding rejects.
const notABool = "yes"

// TestMCPClientFactoryFailedBuildReturnsNilRunner covers a config the factory
// cannot build. The registry gets the config error and a runner.Runner that is
// nil, not a non-nil interface around a nil *MCPClient that would pass a nil
// check and panic on first use.
func TestMCPClientFactoryFailedBuildReturnsNilRunner(t *testing.T) {
	t.Parallel()

	built, err := builtins.MCPClientFactoryWithCredentials(nil, nil)(map[string]any{
		serverURLKey:    exampleMCP,
		toolKey:         echoTool,
		allowPrivateKey: notABool,
	})
	if !errors.Is(err, builtins.ErrConfigValue) {
		t.Fatalf("error = %v, want ErrConfigValue", err)
	}

	if built != nil {
		t.Fatalf("runner = %#v, want nil beside the build error", built)
	}
}

// TestMCPClientRejectsNonBoolAllowPrivateTargets pins the config contract: a
// mistyped opt-out fails the build instead of silently keeping the guard on,
// which would make the typo invisible until an internal call is refused.
func TestMCPClientRejectsNonBoolAllowPrivateTargets(t *testing.T) {
	t.Parallel()

	_, err := builtins.NewMCPClient(map[string]any{
		serverURLKey:    exampleMCP,
		toolKey:         echoTool,
		allowPrivateKey: notABool,
	}, nil, nil)
	if !errors.Is(err, builtins.ErrConfigValue) {
		t.Fatalf("error = %v, want ErrConfigValue", err)
	}
}

// newMCPServerCapturingAuth serves the same echo MCP server behind an outer
// handler that asserts every request carries the wanted Authorization header,
// so the bearer round-tripper is proven end to end.
func newMCPServerCapturingAuth(t *testing.T, want string) *nettest.Server {
	t.Helper()

	inner := newMCPHandler()

	guarded := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if got := r.Header.Get(authHeader); got != want {
			t.Errorf("Authorization = %q, want %q", got, want)
		}

		inner.ServeHTTP(w, r)
	})

	return nettest.NewServer(t, guarded)
}

// TestMCPClientCredentialSendsBearer proves the streamable HTTP transport
// carries Authorization: Bearer minted from the credential on its requests.
func TestMCPClientCredentialSendsBearer(t *testing.T) {
	t.Parallel()

	server := newMCPServerCapturingAuth(t, bearerPrefix+credToken)
	lookup := &fakeTokenLookup{tokens: map[string]string{credName: credToken}}

	client, err := builtins.NewMCPClient(map[string]any{
		serverURLKey:  server.URL,
		toolKey:       echoTool,
		credentialKey: credName,
	}, lookup, server.Transport())
	if err != nil {
		t.Fatalf("new mcp client: %v", err)
	}

	result, err := client.Execute(t.Context(), mcpTask(map[string]any{textKey: echoInput}))
	if err != nil {
		t.Fatalf("execute: %v", err)
	}

	if result.Output != echoOutput {
		t.Fatalf("output = %#v", result.Output)
	}

	if lookup.callCount() == 0 {
		t.Fatal("credential was never minted for the mcp request")
	}
}

// TestMCPClientStdioWithCredentialRejected pins the config rule: a stdio command
// child gets its environment from the process, not request headers, so pairing
// it with a credential is a config error rather than a silently ignored key.
func TestMCPClientStdioWithCredentialRejected(t *testing.T) {
	t.Parallel()

	lookup := &fakeTokenLookup{tokens: map[string]string{credName: credToken}}

	_, err := builtins.NewMCPClient(map[string]any{
		commandKey:    []any{stubCommand},
		toolKey:       echoTool,
		credentialKey: credName,
	}, lookup, nil)
	if !errors.Is(err, builtins.ErrConfigValue) {
		t.Fatalf("error = %v, want ErrConfigValue", err)
	}
}

// sessionMarker stands in for the session ID a server hands out, which the
// SDK's flattened failure text quotes. methodInitialize is the MCP handshake
// request the fixture server always answers.
const (
	sessionMarker    = "SECRETSESSIONMARKER"
	methodInitialize = "initialize"
)

// olderProtocolServer answers MCP requests at protocol 2025-06-18, older than
// the SDK's latest, which keeps the SDK's standalone GET stream on, and hands
// out sessionMarker as the session ID. A non-nil failWith answers tools/list
// and tools/call with that JSON-RPC error. A GET gets 405, the answer of a
// server that offers no standalone stream; other non-POST requests get 200.
func olderProtocolServer(t *testing.T, failWith *jsonrpc.Error) http.Handler {
	t.Helper()

	return http.HandlerFunc(func(w http.ResponseWriter, request *http.Request) {
		var message struct {
			Method string          `json:"method"`
			ID     json.RawMessage `json:"id"`
		}

		if request.Method == http.MethodGet {
			w.WriteHeader(http.StatusMethodNotAllowed)

			return
		}

		if request.Method != http.MethodPost {
			return
		}

		if err := json.NewDecoder(request.Body).Decode(&message); err != nil {
			t.Errorf("decode mcp request: %v", err)
		}

		if message.ID == nil {
			w.WriteHeader(http.StatusAccepted)

			return
		}

		result := `{"content":[{"type":"text","text":"` + echoInput + `"}]}`

		switch message.Method {
		case methodInitialize:
			w.Header().Set("Mcp-Session-Id", sessionMarker)

			result = `{"protocolVersion":"2025-06-18","capabilities":{"tools":{}},"serverInfo":{"name":"older","version":"1"}}`
		case "tools/list":
			result = `{"tools":[{"name":"` + echoTool + `","inputSchema":{"type":"object"}}]}`
		}

		outcome := `"result":` + result
		if failWith != nil && message.Method != methodInitialize {
			outcome = `"error":{"code":` + strconv.FormatInt(failWith.Code, 10) + `,"message":` + strconv.Quote(failWith.Message) + `}`
		}

		w.Header().Set("Content-Type", "application/json")
		writeBody(t, w, `{"jsonrpc":"2.0","id":`+string(message.ID)+`,`+outcome+`}`)
	})
}

// failedStream fails every GET, which is the SDK's standalone stream request,
// at the transport level, and hands every other request to inner.
type failedStream struct {
	inner http.RoundTripper
}

func (f failedStream) RoundTrip(request *http.Request) (*http.Response, error) {
	if request.Method == http.MethodGet {
		return nil, errNoRoute
	}

	return f.inner.RoundTrip(request)
}

// TestMCPClientFailedStreamKeepsTheAddressOut covers a server on an older
// protocol whose standalone GET stream fails at the transport level. The SDK
// flattens that failure into text holding the whole address and the session
// ID. Execute reports a transient mcp_client.network, not rate limited when the
// address holds 429, and neither its error nor the description prints the
// address or the session.
func TestMCPClientFailedStreamKeepsTheAddressOut(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name  string
		query string
	}{
		{name: "address markers", query: secretQuery},
		{name: "429 in the query", query: secretQuery + "429"},
	}

	for _, tt := range cases {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			synctest.Test(t, func(t *testing.T) {
				cfg := map[string]any{
					serverURLKey: nettest.BaseURL + "/mcp/" + secretPath + "?" + secretQueryKey + "=" + tt.query,
					toolKey:      echoTool,
				}

				client, err := builtins.NewMCPClient(cfg, nil, failedStream{inner: nettest.Transport(olderProtocolServer(t, nil))})
				if err != nil {
					t.Fatalf("new mcp client: %v", err)
				}

				_, err = client.Execute(t.Context(), mcpTask(map[string]any{textKey: echoInput}))

				classified := classifiedError(t, err)
				if classified.Class != runner.ClassTransient || classified.Code != builtins.MCPClientName+".network" {
					t.Fatalf("class/code = %v/%q, want transient mcp_client.network (%v)", classified.Class, classified.Code, err)
				}

				requireOmitsAddressSecrets(t, err, sessionMarker)

				// Describe returns no error, so its text shows whether the schema
				// fetch took the same failure.
				description := client.Describe().Description
				if want := "remote MCP tool (schema fetch failed: " + classified.Message + ")"; description != want {
					t.Fatalf("description = %q, want %q", description, want)
				}

				for _, marker := range []string{secretPath, secretQuery, sessionMarker} {
					if strings.Contains(description, marker) {
						t.Fatalf("description %q prints %s", description, marker)
					}
				}
			})
		})
	}
}

// TestMCPClientStdioLaunchFailureKeepsItsText covers a stdio client whose
// command does not exist. Only the HTTP transport can put the server address
// into SDK text, so the stdio failure keeps the launch error an operator needs,
// as a transient mcp_client.network with the cause in its chain. The text is
// read because it is what the operator sees.
func TestMCPClientStdioLaunchFailureKeepsItsText(t *testing.T) {
	t.Parallel()

	missing := filepath.Join(t.TempDir(), "missing-mcp-server")

	client, err := builtins.NewMCPClient(map[string]any{commandKey: []any{missing}, toolKey: echoTool}, nil, nil)
	if err != nil {
		t.Fatalf("new mcp client: %v", err)
	}

	_, err = client.Execute(t.Context(), mcpTask(map[string]any{textKey: echoInput}))

	classified := classifiedError(t, err)
	if classified.Class != runner.ClassTransient || classified.Code != builtins.MCPClientName+".network" {
		t.Fatalf("class/code = %v/%q, want transient mcp_client.network (%v)", classified.Class, classified.Code, err)
	}

	if !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("errors.Is(%v, fs.ErrNotExist) = false, want the launch failure kept", err)
	}

	launch, isPath := errors.AsType[*fs.PathError](err)
	if !isPath {
		t.Fatalf("error %v carries no *fs.PathError from the launch", err)
	}

	want := "call " + builtins.MCPClientName + ": " + launch.Error()
	if message := err.Error(); message != want {
		t.Fatalf("error = %q, want %q", message, want)
	}

	if description := client.Describe().Description; description != "remote MCP tool (schema fetch failed: "+want+")" {
		t.Fatalf("description = %q, want the launch failure %q in it", description, want)
	}
}

// TestMCPClientWireErrorKeepsTheServersAnswerApart covers a server answering
// tools/list and tools/call with a JSON-RPC error. A code servers send, such
// as MCP's resource-not-found -32002, keeps the server's own message, with any
// quoted address or query value replaced by a placeholder. A code only go-sdk's
// client produces, -32005 or -32001, reads as the fixed transport text.
func TestMCPClientWireErrorKeepsTheServersAnswerApart(t *testing.T) {
	t.Parallel()

	address := nettest.BaseURL + "/mcp/" + secretPath + "?" + secretQueryKey + "=" + secretQuery
	quotesAddress := `upstream: Get "` + address + `": refused`
	connectionFailed := "call " + builtins.MCPClientName + ": the connection to the server failed"

	// encodedToken is a query value of realistic length that needs percent
	// encoding, and shortValue one too short to be a secret on its own.
	const (
		resourceNotFound = "resource not found: memo://notes"
		encodedToken     = "ab%2Bcd%2Fef%3D%3D"
		decodedToken     = "ab+cd/ef=="
		withEncodedToken = "/mcp/" + secretPath + "?" + secretQueryKey + "=" + encodedToken
		withShortValue   = "/mcp?v=2"
		answered429      = "upstream answered HTTP 429"
		with429Token     = "/mcp?token=ab429cdef"
		remoteCode       = builtins.MCPClientName + ".remote"
		rateLimitedCode  = builtins.MCPClientName + ".rate_limited"
	)

	// A row with no serverURL runs against address.
	cases := []struct {
		name        string
		serverURL   string
		message     string
		wantCode    string
		wantMessage string
		code        int64
		wantClass   runner.ErrorClass
	}{
		{
			name: "server code -32002", code: -32002, message: resourceNotFound,
			wantClass: runner.ClassPermanent, wantCode: builtins.MCPClientName + ".remote", wantMessage: resourceNotFound,
		},
		{
			name: "server code -32002 quoting the address", code: -32002, message: quotesAddress,
			wantClass: runner.ClassPermanent, wantCode: builtins.MCPClientName + ".remote", wantMessage: `upstream: Get "[redacted]": refused`,
		},
		{
			name: "invalid params quoting a query value", code: jsonrpc.CodeInvalidParams, message: "token " + secretQuery + " is not allowed",
			wantClass: runner.ClassPermanent, wantCode: builtins.MCPClientName + ".invalid_params", wantMessage: "token [redacted] is not allowed",
		},
		{
			name: "rate limit quoting the address", code: -32000, message: "rate limit reached for " + address,
			wantClass: runner.ClassRateLimited, wantCode: builtins.MCPClientName + ".rate_limited", wantMessage: "rate limit reached for [redacted]",
		},
		{
			name: "echoed request URI with a percent-encoded token", serverURL: nettest.BaseURL + withEncodedToken,
			code: -32002, message: "unauthorized request " + withEncodedToken,
			wantClass: runner.ClassPermanent, wantCode: remoteCode, wantMessage: "unauthorized request [redacted]",
		},
		{
			name: "encoded token on its own", serverURL: nettest.BaseURL + withEncodedToken,
			code: -32002, message: "token " + encodedToken + " rejected",
			wantClass: runner.ClassPermanent, wantCode: remoteCode, wantMessage: "token [redacted] rejected",
		},
		{
			name: "decoded token on its own", serverURL: nettest.BaseURL + withEncodedToken,
			code: -32002, message: "token " + decodedToken + " expired",
			wantClass: runner.ClassPermanent, wantCode: remoteCode, wantMessage: "token [redacted] expired",
		},
		{
			name: "key=value pair with a short value", serverURL: nettest.BaseURL + withShortValue,
			code: -32002, message: "unsupported version v=2",
			wantClass: runner.ClassPermanent, wantCode: remoteCode, wantMessage: "unsupported version [redacted]",
		},
		{
			name: "short value on its own left alone", serverURL: nettest.BaseURL + withShortValue,
			code: -32000, message: answered429,
			wantClass: runner.ClassRateLimited, wantCode: rateLimitedCode, wantMessage: answered429,
		},
		{
			name: "host on its own", code: -32002, message: "cannot reach " + strings.TrimPrefix(nettest.BaseURL, "http://") + " right now",
			wantClass: runner.ClassPermanent, wantCode: remoteCode, wantMessage: "cannot reach [redacted] right now",
		},
		{
			name: "path on its own", code: -32002, message: "no route for /mcp/" + secretPath,
			wantClass: runner.ClassPermanent, wantCode: remoteCode, wantMessage: "no route for [redacted]",
		},
		{
			name: "user name on its own", serverURL: strings.Replace(nettest.BaseURL, "://", "://operatorname@", 1) + "/mcp",
			code: -32002, message: "user operatorname has no access",
			wantClass: runner.ClassPermanent, wantCode: remoteCode, wantMessage: "user [redacted] has no access",
		},
		{
			name: "host printed in lowercase", serverURL: strings.ToUpper(nettest.BaseURL) + "/mcp",
			code: -32002, message: "cannot connect to " + strings.TrimPrefix(nettest.BaseURL, "http://"),
			wantClass: runner.ClassPermanent, wantCode: remoteCode, wantMessage: "cannot connect to [redacted]",
		},
		{
			name: "value in its + form", serverURL: nettest.BaseURL + "/mcp?q=two%20words%20here",
			code: -32002, message: "no results for two+words+here",
			wantClass: runner.ClassPermanent, wantCode: remoteCode, wantMessage: "no results for [redacted]",
		},
		{
			name: "pair in its + form", serverURL: nettest.BaseURL + "/mcp?q=a%20b",
			code: -32002, message: "bad query q=a+b",
			wantClass: runner.ClassPermanent, wantCode: remoteCode, wantMessage: "bad query [redacted]",
		},
		{
			name: "query value holding the path", serverURL: nettest.BaseURL + "/redirect?next=/redirect/target",
			code: -32002, message: "cannot follow /redirect/target",
			wantClass: runner.ClassPermanent, wantCode: remoteCode, wantMessage: "cannot follow [redacted]",
		},
		{
			name: "429 only inside the quoted address", serverURL: nettest.BaseURL + with429Token,
			code: -32000, message: "request to " + nettest.BaseURL + with429Token + " failed",
			wantClass: runner.ClassPermanent, wantCode: remoteCode, wantMessage: "request to [redacted] failed",
		},
		{
			name: "client code -32005", code: -32005, message: quotesAddress,
			wantClass: runner.ClassTransient, wantCode: builtins.MCPClientName + ".network", wantMessage: connectionFailed,
		},
		{
			name: "client code -32001", code: -32001, message: quotesAddress,
			wantClass: runner.ClassTransient, wantCode: builtins.MCPClientName + ".network", wantMessage: connectionFailed,
		},
	}

	for _, tt := range cases {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			server := olderProtocolServer(t, &jsonrpc.Error{Code: tt.code, Message: tt.message})

			client, err := builtins.NewMCPClient(map[string]any{serverURLKey: cmp.Or(tt.serverURL, address), toolKey: echoTool}, nil, nettest.Transport(server))
			if err != nil {
				t.Fatalf("new mcp client: %v", err)
			}

			_, err = client.Execute(t.Context(), mcpTask(map[string]any{textKey: echoInput}))

			classified := classifiedError(t, err)
			if classified.Class != tt.wantClass || classified.Code != tt.wantCode {
				t.Fatalf("class/code = %v/%q, want %v/%q (%v)", classified.Class, classified.Code, tt.wantClass, tt.wantCode, err)
			}

			if wire, isWire := errors.AsType[*jsonrpc.Error](err); !isWire || wire.Code != tt.code {
				t.Fatalf("error %v does not keep the wire code %d in its chain", err, tt.code)
			}

			requireOmitsAddressSecrets(t, err)

			// The message and the description are what an operator and the model
			// provider read, so their text is the behavior under test.
			if classified.Message != tt.wantMessage {
				t.Fatalf("message = %q, want %q", classified.Message, tt.wantMessage)
			}

			if description := client.Describe().Description; description != "remote MCP tool (schema fetch failed: "+tt.wantMessage+")" {
				t.Fatalf("description = %q, want it to carry %q", description, tt.wantMessage)
			}
		})
	}
}

// TestMCPClientToolErrorKeepsTheAddressOut covers a tool that fails with its own
// text, which can quote the server address the way a wire error can. The text
// comes back redacted, and the rate limit is read from the redacted text, so a
// 429 the tool says counts and a 429 inside the quoted address does not.
func TestMCPClientToolErrorKeepsTheAddressOut(t *testing.T) {
	t.Parallel()

	const (
		toolErrorCode = builtins.MCPClientName + ".tool_error"
		with429Value  = secretQueryKey + "=ab429cdef"
		toolSays429   = "HTTP 429 from the tool backend"
	)

	cases := []struct {
		name        string
		query       string
		message     string
		wantCode    string
		wantMessage string
		wantClass   runner.ErrorClass
	}{
		{
			name: "tool error quoting the address", query: secretQueryKey + "=" + secretQuery, message: "upstream refused {address}",
			wantClass: runner.ClassPermanent, wantCode: toolErrorCode, wantMessage: "upstream refused [redacted]",
		},
		{
			name: "tool error saying HTTP 429", query: secretQueryKey + "=" + secretQuery, message: toolSays429,
			wantClass: runner.ClassRateLimited, wantCode: builtins.MCPClientName + "." + classRateLimited, wantMessage: toolSays429,
		},
		{
			name: "tool error with 429 only inside the address", query: with429Value, message: "call to {address} refused",
			wantClass: runner.ClassPermanent, wantCode: toolErrorCode, wantMessage: "call to [redacted] refused",
		},
	}

	for _, tt := range cases {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			server := newMCPServer(t)
			address := server.URL + "/mcp/" + secretPath + "?" + tt.query

			client, err := builtins.NewMCPClient(map[string]any{serverURLKey: address, toolKey: failTool}, nil, server.Transport())
			if err != nil {
				t.Fatalf("new mcp client: %v", err)
			}

			text := strings.ReplaceAll(tt.message, "{address}", address)

			_, err = client.Execute(t.Context(), mcpTask(map[string]any{textKey: text}))

			classified := classifiedError(t, err)
			if classified.Class != tt.wantClass || classified.Code != tt.wantCode {
				t.Fatalf("class/code = %v/%q, want %v/%q (%v)", classified.Class, classified.Code, tt.wantClass, tt.wantCode, err)
			}

			requireOmitsAddressSecrets(t, err)

			// The message is what an operator and the model provider read, so
			// its text is the behavior under test.
			if classified.Message != tt.wantMessage {
				t.Fatalf("message = %q, want %q", classified.Message, tt.wantMessage)
			}
		})
	}
}
