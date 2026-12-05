package builtins

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os/exec"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/chadit/CairnOS/internal/redact"
	"github.com/chadit/CairnOS/pkg/runner"
)

// MCPClientName is the registry name of the generic MCP tool runner.
const MCPClientName = "mcp_client"

// MCP client config keys: a remote endpoint or a local command, and the tool
// to call on it.
const (
	cfgKeyServerURL = "server_url"
	cfgKeyCommand   = "command"
	cfgKeyTool      = "tool"
)

// codeMCPNotConfigured reports a runner block missing its required keys.
const codeMCPNotConfigured = MCPClientName + ".not_configured"

// describeTimeout bounds the schema fetch behind Describe, which carries no
// context of its own in the Describer contract.
const describeTimeout = 30 * time.Second

// clientName is the identity CairnOS announces in a handshake, to MCP servers
// and to the codex app-server alike. Only MCP also takes mcpClientVersion.
const (
	clientName       = "cairnos"
	mcpClientVersion = "0.1.0"
)

// The JSON-RPC codes go-sdk's client produces itself for a failed connection,
// so they read as the connection failing rather than the server answering.
// Every other code, -32002 and -32004 included, is the server's answer.
const (
	mcpCodeRejected      = -32005 // the client transport refused or failed to send the request
	mcpCodeClientClosing = -32003 // the call started while the client connection was closing
	mcpCodeUnknown       = -32001 // the client connection shut down once it went idle
)

// MCPClient calls one tool on a remote MCP server. One runner type covers every
// remote MCP tool; instances are configured per server/tool.
//
// Config: server_url (streamable HTTP) or command (stdio argv array), plus the
// tool name. Params pass through verbatim as the tool's arguments. Connections
// open and close per Execute; pooling waits until handshakes show up in
// latency numbers.
type MCPClient struct {
	// httpClient carries the shared egress guard for the streamable HTTP
	// transport, so registry-supplied server_url values cannot reach
	// loopback, link-local, or private addresses without an explicit
	// opt-in. Nil on the stdio path: its boundary is the process, not HTTP.
	httpClient *http.Client

	spec *runner.ToolSpec

	// name is the registered identifier this instance answers to: the
	// built-in registers as MCPClientName, while imported blocks
	// (MCPClientFactoryForWithCredentials) register one instance per block
	// name.
	name string

	serverURL string
	tool      string
	command   []string

	// mu guards spec, the schema cached by Describe after its first
	// successful fetch.
	mu sync.Mutex
}

// NewMCPClient builds the runner from its config block. An empty block builds,
// since the registry builds every built-in at startup, and Validate reports what
// is missing. A credential key the lookup lacks fails construction. A nil
// transport keeps the guarded default under the bearer wrapper. Error codes and
// Meta keys keep the mcp_client prefix after an imported block renames it.
func NewMCPClient(cfg map[string]any, lookup TokenLookup, transport http.RoundTripper) (*MCPClient, error) {
	serverURL, err := configValue(cfg, cfgKeyServerURL, "")
	if err != nil {
		return nil, fmt.Errorf(configFailureFormat, MCPClientName, err)
	}

	command, err := configStrings(cfg, cfgKeyCommand)
	if err != nil {
		return nil, fmt.Errorf(configFailureFormat, MCPClientName, err)
	}

	tool, err := configValue(cfg, cfgKeyTool, "")
	if err != nil {
		return nil, fmt.Errorf(configFailureFormat, MCPClientName, err)
	}

	allowPrivate, err := configValue(cfg, cfgKeyAllowPrivateTargets, false)
	if err != nil {
		return nil, fmt.Errorf(configFailureFormat, MCPClientName, err)
	}

	if serverURL != "" && len(command) > 0 {
		return nil, fmt.Errorf("%w: set server_url or command, not both", ErrConfigValue)
	}

	credential, err := requireCredential(cfg, lookup)
	if err != nil {
		return nil, fmt.Errorf(configFailureFormat, MCPClientName, err)
	}

	// A credential targets a request Authorization header, which only the
	// streamable HTTP transport has. A stdio command child gets its environment
	// from the process, so pairing credential with command is a config error
	// rather than a silently ignored key.
	if credential != "" && len(command) > 0 {
		return nil, fmt.Errorf("%w: credential requires server_url; a stdio command has no request headers for a bearer token", ErrConfigValue)
	}

	client := &MCPClient{name: MCPClientName, serverURL: serverURL, command: command, tool: tool}

	if serverURL != "" {
		// Timeout 0 is deliberate: streamable HTTP holds a stream open for
		// the session, and a hard http.Client.Timeout would cut long tool
		// calls mid-stream. Every call is already ctx-bounded: Execute runs
		// under the engine's action timeout and Describe under
		// describeTimeout.
		client.httpClient = safeHTTPClient(MCPClientName, 0, allowPrivate)

		if transport != nil {
			client.httpClient.Transport = transport
		}

		if credential != "" {
			// The bearer round-tripper wraps the guarded transport, so every
			// request the session makes carries the token while the client's
			// dial and redirect guards stay in force.
			client.httpClient.Transport = &bearerRoundTripper{
				base:       client.httpClient.Transport,
				lookup:     lookup,
				credential: credential,
			}
		}
	}

	return client, nil
}

// MCPClientFactoryWithCredentials returns a registry factory that wires lookup
// into the built-in mcp_client instance, so a block with a credential key sends
// Authorization: Bearer over the streamable HTTP transport. A nil transport
// keeps the guarded default; a test passes one that answers in the process.
func MCPClientFactoryWithCredentials(lookup TokenLookup, transport http.RoundTripper) runner.Factory {
	return asFactory(func(cfg map[string]any) (*MCPClient, error) {
		return NewMCPClient(cfg, lookup, transport)
	})
}

// MCPClientFactoryForWithCredentials builds MCP client instances registered
// under name, the path CLI wiring takes for [runner.<name>] blocks with type =
// "mcp_client" (the shape `cairnos mcp import` emits). Only the reported Name
// changes; error codes and Meta keep the mcp_client prefix, matching the other
// builtins' type-level codes. lookup and transport work as in
// MCPClientFactoryWithCredentials.
func MCPClientFactoryForWithCredentials(name string, lookup TokenLookup, transport http.RoundTripper) runner.Factory {
	return func(cfg map[string]any) (runner.Runner, error) {
		client, err := NewMCPClient(cfg, lookup, transport)
		if err != nil {
			return nil, err
		}

		client.name = name

		return client, nil
	}
}

// Name implements runner.Runner: the registered identifier workflow files
// reference, so an imported instance answers with its block name, not the
// shared built-in name.
func (m *MCPClient) Name() string {
	return m.name
}

// Validate implements runner.Runner. Params carry no fixed schema here: they
// pass through to the remote tool, which owns the contract, so only the
// runner's own config is checkable.
func (m *MCPClient) Validate(_ *runner.Task) error {
	return m.validateConfig()
}

// Execute implements runner.Runner: connect, call the configured tool with
// the task params as arguments, and surface the result content as Output.
func (m *MCPClient) Execute(ctx context.Context, task *runner.Task) (runner.Result, error) {
	if err := m.Validate(task); err != nil {
		return runner.Result{}, err
	}

	start := time.Now()

	session, err := m.connect(ctx)
	if err != nil {
		return runner.Result{}, err
	}

	defer func() { _ = session.Close() }()

	result, err := session.CallTool(ctx, &mcp.CallToolParams{Name: m.tool, Arguments: task.Params})
	if err != nil {
		return runner.Result{}, m.classifyMCPError(ctx, err)
	}

	// A tool's own text can quote the server address the way a wire error can,
	// so it is redacted before it is classified or shown.
	if result.IsError {
		return runner.Result{}, classifyMCPToolError(m.withoutServerURL(joinMCPText(result.Content)))
	}

	return runner.Result{
		Output: mcpOutput(result),
		Usage:  runner.Usage{Latency: time.Since(start)},
		Meta:   map[string]string{cfgKeyTool: m.tool},
	}, nil
}

// Describe implements runner.Describer: the named tool's schema, fetched
// from the server's tool list and cached after the first success so agent
// loops do not re-handshake per planning step. Fetch failures return a
// minimal uncached spec, so the next call retries.
func (m *MCPClient) Describe() runner.ToolSpec {
	m.mu.Lock()
	defer m.mu.Unlock()

	if m.spec != nil {
		return *m.spec
	}

	spec, err := m.fetchSpec()
	if err != nil {
		return runner.ToolSpec{
			Name:        m.tool,
			Description: "remote MCP tool (schema fetch failed: " + err.Error() + ")",
		}
	}

	m.spec = &spec

	return spec
}

// validateConfig checks the runner's own config and needs no task, so the
// schema fetch, which has none, runs the same checks Validate does.
func (m *MCPClient) validateConfig() error {
	if m.tool == "" {
		return &runner.Error{
			Class: runner.ClassPermanent, Code: codeMCPNotConfigured,
			Message: "runner config must set tool",
		}
	}

	if m.serverURL == "" && len(m.command) == 0 {
		return &runner.Error{
			Class: runner.ClassPermanent, Code: codeMCPNotConfigured,
			Message: "runner config must set server_url or command",
		}
	}

	// The scheme allowlist runs here so a file:// or gopher:// endpoint
	// fails as a permanent blocked_target before any dial happens.
	if m.serverURL != "" {
		if err := guardTarget(MCPClientName, m.serverURL); err != nil {
			return err
		}
	}

	return nil
}

// connect opens one session over streamable HTTP for server_url or stdio for
// command. The HTTP path rides the guarded client so every dial, including
// redirect hops, passes the egress checks. Connection failures classify as
// transport errors, since an unreachable server is the retryable case.
func (m *MCPClient) connect(ctx context.Context) (*mcp.ClientSession, error) {
	if m.serverURL != "" {
		return m.openSession(ctx, &mcp.StreamableClientTransport{Endpoint: m.serverURL, HTTPClient: m.httpClient})
	}

	// #nosec G204 -- starting the MCP server the operator's runner block names in command is this runner's job
	return m.openSession(ctx, &mcp.CommandTransport{Command: exec.CommandContext(ctx, m.command[0], m.command[1:]...)})
}

// openSession runs the MCP handshake over transport, whichever kind connect
// picked, so both paths classify a failed connect the same way.
func (m *MCPClient) openSession(ctx context.Context, transport mcp.Transport) (*mcp.ClientSession, error) {
	client := mcp.NewClient(&mcp.Implementation{Name: clientName, Version: mcpClientVersion}, nil)

	session, err := client.Connect(ctx, transport, nil)
	if err != nil {
		return nil, m.classifyMCPError(ctx, err)
	}

	return session, nil
}

// fetchSpec fetches the configured tool's spec. The Describer contract carries
// no context, so the fetch runs under its own bounded one.
func (m *MCPClient) fetchSpec() (runner.ToolSpec, error) {
	// Describe has no Validate of its own. The config checks refuse a
	// server_url the SDK would print whole, and a block with neither server_url
	// nor command, which connect would slice past.
	if err := m.validateConfig(); err != nil {
		return runner.ToolSpec{}, err
	}

	ctx, cancel := context.WithTimeout(context.Background(), describeTimeout)
	defer cancel()

	spec, err := m.listSpec(ctx)
	if err != nil && errors.Is(ctx.Err(), context.DeadlineExceeded) {
		// The limit is this runner's own, so only it can name the ending.
		return runner.ToolSpec{}, fmt.Errorf("%w: %w", errDescribeTimeout, err)
	}

	return spec, err
}

// listSpec lists the server's tools and translates the configured one.
func (m *MCPClient) listSpec(ctx context.Context) (runner.ToolSpec, error) {
	session, err := m.connect(ctx)
	if err != nil {
		return runner.ToolSpec{}, err
	}

	defer func() { _ = session.Close() }()

	for tool, err := range session.Tools(ctx, nil) {
		if err != nil {
			return runner.ToolSpec{}, m.classifyMCPError(ctx, err)
		}

		if tool.Name == m.tool {
			return runner.ToolSpec{
				Name:        tool.Name,
				Description: tool.Description,
				InputSchema: schemaMap(tool.InputSchema),
			}, nil
		}
	}

	return runner.ToolSpec{}, &runner.Error{
		Class: runner.ClassPermanent, Code: MCPClientName + ".unknown_tool",
		Message: fmt.Sprintf("server does not list tool %q", m.tool),
	}
}

// schemaMap normalizes a tool's input schema. The SDK documents the
// client-side value as map[string]any already; the marshal round trip covers
// any other JSON-marshalable shape a server might hand back.
func schemaMap(schema any) map[string]any {
	if mapped, isMap := schema.(map[string]any); isMap {
		return mapped
	}

	encoded, err := json.Marshal(schema)
	if err != nil {
		return nil
	}

	var decoded map[string]any
	if err := json.Unmarshal(encoded, &decoded); err != nil {
		return nil
	}

	return decoded
}

// mcpOutput picks the result shape: structured content passes through
// untouched, otherwise the text blocks join into one string.
func mcpOutput(result *mcp.CallToolResult) any {
	if result.StructuredContent != nil {
		return result.StructuredContent
	}

	return joinMCPText(result.Content)
}

// joinMCPText collects the text blocks of a tool result, newline-joined.
// Non-text content (images, audio) has no string form and is skipped.
func joinMCPText(blocks []mcp.Content) string {
	texts := make([]string, 0, len(blocks))

	for _, block := range blocks {
		if text, isText := block.(*mcp.TextContent); isText {
			texts = append(texts, text.Text)
		}
	}

	return strings.Join(texts, "\n")
}

// classifyMCPError maps a protocol-level failure. A call its caller ended comes
// back unclassified with the context's error. A dial the egress guard refused
// is permanent. Wire errors came from the server, so retrying only helps when
// the server's own message signals throttling; -32602 is the spec's
// invalid-params code. Everything else is transport.
func (m *MCPClient) classifyMCPError(ctx context.Context, err error) error {
	if ctx.Err() != nil {
		return fmt.Errorf("call %s: %w", MCPClientName, ctx.Err())
	}

	// The guard's refused dial rides under the SDK's "rejected by
	// transport" wire error (-32005), so the blocked-dial check has to run
	// before the wire split or it would classify as a retryable transport
	// failure that never succeeds.
	if blocked := classifyBlockedDial(MCPClientName, err); blocked != nil {
		return blocked
	}

	wireErr, isWire := errors.AsType[*jsonrpc.Error](err)
	clientSide := isWire && (wireErr.Code == mcpCodeRejected || wireErr.Code == mcpCodeClientClosing || wireErr.Code == mcpCodeUnknown)

	if !isWire || clientSide {
		// Only the HTTP transport can flatten the server address or a session
		// ID into SDK text, such as a failed standalone stream, so a stdio
		// client keeps its own text, such as why its command did not start.
		if _, hasURL := errors.AsType[*url.Error](err); hasURL || m.serverURL == "" {
			return classifyAPITransport(ctx, MCPClientName, err)
		}

		return &runner.Error{
			Class: runner.ClassTransient, Code: MCPClientName + ".network",
			Message: "call " + MCPClientName + ": the connection to the server failed", Cause: err,
		}
	}

	message := m.withoutServerURL(wireErr.Message)

	switch {
	case wireErr.Code == jsonrpc.CodeInvalidParams:
		return &runner.Error{
			Class: runner.ClassPermanent, Code: MCPClientName + ".invalid_params",
			Message: message, Cause: err,
		}
	// The heuristic reads the server's own words, and an echoed address is not
	// one of them, so a 429 inside the address does not count.
	case looksRateLimited(message):
		return &runner.Error{
			Class: runner.ClassRateLimited, Code: MCPClientName + codeSuffixRateLimited,
			Message: message, Cause: err,
		}
	default:
		return &runner.Error{
			Class: runner.ClassPermanent, Code: MCPClientName + ".remote",
			Message: message, Cause: err,
		}
	}
}

// withoutServerURL replaces the configured server_url and its pieces with
// redact.Placeholder in a server's own message. A server can quote the address it
// was asked at, and that text reaches the run record, chat and the tool
// description, where a credential in the address must not appear.
func (m *MCPClient) withoutServerURL(message string) string {
	// validateConfig parsed this address before any request went out.
	parsed, err := url.Parse(m.serverURL)
	if m.serverURL == "" || err != nil {
		return message
	}

	// The whole address and each key=value pair name the address at any
	// length. The request URI is only the path when there is no query, so it
	// then follows the path's rule instead.
	secrets := []string{m.serverURL}
	if parsed.RawQuery != "" {
		secrets = append(secrets, parsed.RequestURI())
	}

	// A server can print the host in lowercase and a value in its + form, so
	// those spellings count as pieces too.
	pieces := []string{
		parsed.Host, parsed.Hostname(), strings.ToLower(parsed.Host), strings.ToLower(parsed.Hostname()),
		parsed.Path, parsed.EscapedPath(), parsed.User.Username(),
	}
	if password, set := parsed.User.Password(); set {
		pieces = append(pieces, password)
	}

	for pair := range strings.SplitSeq(parsed.RawQuery, "&") {
		key, value, isPair := strings.Cut(pair, "=")
		if !isPair || value == "" {
			continue
		}

		decodedKey, keyErr := url.QueryUnescape(key)
		decodedValue, valueErr := url.QueryUnescape(value)

		if keyErr != nil || valueErr != nil {
			decodedKey, decodedValue = key, value
		}

		plusValue := url.QueryEscape(decodedValue)

		secrets = append(secrets, pair, decodedKey+"="+decodedValue, url.QueryEscape(decodedKey)+"="+plusValue)
		pieces = append(pieces, value, decodedValue, plusValue)
	}

	for _, piece := range pieces {
		if len(piece) >= redact.MinLen {
			secrets = append(secrets, piece)
		}
	}

	// Longer strings go first, so a shorter piece cannot break one up.
	slices.SortFunc(secrets, func(left, right string) int { return cmp.Compare(len(right), len(left)) })

	for _, secret := range secrets {
		message = strings.ReplaceAll(message, secret, redact.Placeholder)
	}

	return message
}

// classifyMCPToolError maps a tool-level failure (IsError results). The
// remote tool ran and rejected the call, which is permanent unless its
// message signals throttling.
func classifyMCPToolError(message string) error {
	if looksRateLimited(message) {
		return &runner.Error{Class: runner.ClassRateLimited, Code: MCPClientName + codeSuffixRateLimited, Message: message}
	}

	return &runner.Error{
		Class: runner.ClassPermanent, Code: MCPClientName + ".tool_error",
		Message: message,
	}
}

// looksRateLimited spots throttling language in a remote error message. MCP
// carries no structured rate-limit signal, so a text heuristic is the best
// available mapping to the RateLimited class.
func looksRateLimited(message string) bool {
	lowered := strings.ToLower(message)

	return strings.Contains(lowered, "rate limit") ||
		strings.Contains(lowered, "too many requests") ||
		strings.Contains(lowered, "429")
}
