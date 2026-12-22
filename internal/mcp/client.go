package mcp

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"late/internal/tool"
	"maps"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"late/internal/common"
)

// Client manages MCP connections and tools.
type Client struct {
	mu        sync.RWMutex
	sessions  map[string]session
	tools     map[string]*ToolAdapter
	sdkClient *mcp.Client // single SDK client instance managing all sessions

	// serverConfigs records the MCPServer config each active session was
	// last connected with (pre-env-expansion), keyed by server name. Used
	// by Reconcile to detect a same-named server whose command/args/env/
	// url/dir changed, so it gets closed and reconnected instead of being
	// silently left on its old config.
	serverConfigs map[string]MCPServer

	// OnToolsChanged, if set, is called (without c.mu held) after
	// handleToolListChanged updates c.tools in response to a server's own
	// tools/list_changed notification. Callers use this to re-pull
	// GetTools() and refresh any downstream tool registry — otherwise a
	// live server's dynamic tool changes are only picked up incidentally,
	// whenever something else happens to re-call GetTools().
	OnToolsChanged func()
}

// NewClient creates a new MCP client with a single underlying SDK client
// instance managing all sessions. The ToolListChangedHandler is wired to
// re-discover tools when a server's tool list changes dynamically.
func NewClient() *Client {
	c := &Client{
		sessions:      make(map[string]session),
		tools:         make(map[string]*ToolAdapter),
		serverConfigs: make(map[string]MCPServer),
	}
	c.sdkClient = mcp.NewClient(
		&mcp.Implementation{
			Name:    "late",
			Version: common.Version,
		},
		&mcp.ClientOptions{
			Capabilities: &mcp.ClientCapabilities{}, // suppress the SDK default "roots" capability
			ToolListChangedHandler: func(ctx context.Context, req *mcp.ToolListChangedRequest) {
				c.handleToolListChanged(ctx, req)
			},
		},
	)
	return c
}

// ToolAdapter adapts MCP tools to the Tool interface.
type ToolAdapter struct {
	mcpTool    *mcp.Tool
	session    *mcp.ClientSession
	serverName string // the MCP server name from mcp_config.json
	// name is the sanitized, length-limited, collision-free tool name
	// assigned at connect time; empty falls back to the computed form.
	name string
}

// Name returns the namespaced tool name in the form "{server}__{tool}",
// sanitized for OpenAI-compatible endpoints (only [A-Za-z0-9_-], capped
// at common.MaxToolNameLen). Namespacing prevents allowed_tools.json
// collisions when multiple MCP servers expose tools with the same bare
// name. When a sanitized name would still collide with another server's
// tool, Connect assigns a deterministic hash suffix before registering.
func (t *ToolAdapter) Name() string {
	if t.name != "" {
		return t.name
	}
	if t.serverName != "" {
		return common.NamespaceToolName(t.serverName, t.mcpTool.Name)
	}
	return common.SanitizeToolName(t.mcpTool.Name)
}

// BareName returns the bare (unnamespaced) tool name as reported by the MCP
// server. Used by the tool-enable config check for backwards compatibility
// with configs written before namespacing was introduced.
func (t *ToolAdapter) BareName() string {
	return t.mcpTool.Name
}

// ServerName returns the configured MCP server name that owns this tool.
func (t *ToolAdapter) ServerName() string {
	return t.serverName
}

// Description returns the tool description.
func (t *ToolAdapter) Description() string {
	return t.mcpTool.Description
}

// ToolSource identifies MCP-backed tools for subagent allowlist matching.
func (t *ToolAdapter) ToolSource() string {
	return "mcp"
}

// Parameters returns the tool parameters schema.
func (t *ToolAdapter) Parameters() json.RawMessage {
	paramsJSON, _ := json.Marshal(t.mcpTool.InputSchema)
	return json.RawMessage(paramsJSON)
}

// await returns when ctx ends, even if f does not. After a cancelled call the
// SDK first tells the server, so a server that hangs would otherwise block the
// caller until cleanupTransport gives up.
func await[T any](ctx context.Context, f func() (T, error)) (T, error) {
	type result struct {
		value T
		err   error
	}
	done := make(chan result, 1)
	go func() {
		value, err := f()
		done <- result{value, err}
	}()
	select {
	case r := <-done:
		return r.value, r.err
	case <-ctx.Done():
		var zero T
		return zero, ctx.Err()
	}
}

// remoteCloseTimeout limits how long a remote server may take to answer when its
// session closes or a call is cancelled.
var remoteCloseTimeout = 2 * time.Second

// session is a connected server. The SDK closes a remote one only after its
// running calls end, which a hung server never does. A stdio session has no
// limit here because the SDK already stops the subprocess in bounded steps.
type session struct {
	*mcp.ClientSession
	remote bool
}

func (s session) Close() error {
	if !s.remote {
		return s.ClientSession.Close()
	}
	ctx, cancel := context.WithTimeout(context.Background(), remoteCloseTimeout)
	defer cancel()
	_, err := await(ctx, func() (struct{}, error) { return struct{}{}, s.ClientSession.Close() })
	return err
}

// closeSessions closes all sessions at once, so a slow one does not delay the rest.
func closeSessions(sessions []session) {
	var wg sync.WaitGroup
	for _, s := range sessions {
		// TODO: log session close error when global logger exists
		wg.Go(func() { _ = s.Close() })
	}
	wg.Wait()
}

// Execute executes the MCP tool.
func (t *ToolAdapter) Execute(ctx context.Context, args json.RawMessage) (string, error) {
	var params map[string]any
	if err := json.Unmarshal(args, &params); err != nil {
		return "", err
	}

	result, err := await(ctx, func() (*mcp.CallToolResult, error) {
		return t.session.CallTool(withCaller(ctx), &mcp.CallToolParams{
			Name:      t.mcpTool.Name,
			Arguments: params,
		})
	})
	if err != nil {
		return "", err
	}

	// Convert result to string
	if result.IsError {
		tool.MarkFailed(ctx)
	}
	var sb strings.Builder
	for _, content := range result.Content {
		switch c := content.(type) {
		case *mcp.TextContent:
			sb.WriteString(c.Text)
		case *mcp.ImageContent:
			sb.WriteString(fmt.Sprintf("[Image: %s]", c.MIMEType))
		case *mcp.AudioContent:
			sb.WriteString(fmt.Sprintf("[Audio: %s]", c.MIMEType))
		case *mcp.ResourceLink:
			sb.WriteString(fmt.Sprintf("[Resource: %s]", c.URI))
		case *mcp.EmbeddedResource:
			sb.WriteString("[Embedded resource]")
		default:
			// fmt.Fprintf(os.Stderr, "MCP tool returned unhandled content type: %T\n", content)
		}
	}

	output := sb.String()

	// Truncate to 32,768 Unicode characters — matching the built-in tool limit
	// (maxReadFileChars / maxBashOutputChars in internal/tool/implementations.go).
	// Slicing by rune rather than byte prevents splitting multi-byte UTF-8 sequences.
	const maxChars = 32768
	runes := []rune(output)
	if len(runes) > maxChars {
		output = string(runes[:maxChars]) + "\n\n[... truncated, output exceeded limit ...]"
	}

	return output, nil
}

// RequiresConfirmation always returns true for MCP tools.
func (t *ToolAdapter) RequiresConfirmation(args json.RawMessage) bool {
	return true
}

// CallString returns a string representation for calling the tool.
func (t *ToolAdapter) CallString(args json.RawMessage) string {
	return fmt.Sprintf("Calling MCP tool '%s'...", t.Name())
}

// Connect establishes a connection to an MCP server using the shared SDK client.
// serverName is stored on each ToolAdapter so that tool names are namespaced
// as "{server}__{tool}" in allowed_tools.json, preventing collisions between
// servers that expose tools with the same bare name.
//
// Connecting to a server name that already has a session closes the old
// session first (reconnecting must not leak the previous subprocess).
// It is kept for external callers (e.g. cmd/mcp-run). The discovered tool adapters
// are returned by the internal connect helper.
func (c *Client) Connect(ctx context.Context, transport mcp.Transport, serverName string) error {
	_, err := c.connect(ctx, transport, serverName)
	return err
}

// connect establishes a connection to an MCP server and returns the tool adapters
// it discovered. The session and adapters are stored on the Client under c.mu.
func (c *Client) connect(ctx context.Context, transport mcp.Transport, serverName string) ([]*ToolAdapter, error) {
	// Close any previous session for the same server name before opening a
	// new one so reconnects never leak the old subprocess.
	c.mu.Lock()
	old, reconnect := c.sessions[serverName]
	if reconnect {
		delete(c.sessions, serverName)
		for n, t := range c.tools {
			if t.serverName == serverName {
				delete(c.tools, n)
			}
		}
	}
	c.mu.Unlock()
	if reconnect {
		_ = old.Close()
	}

	// The SDK ties an SSE stream to the context it connects with. ctx may
	// interrupt the connect, but it must not end the session afterwards.
	connCtx, cancel := context.WithCancel(context.WithoutCancel(ctx))
	connCtx = withCaller(connCtx)
	disarm := context.AfterFunc(ctx, cancel)

	clientSession, err := c.sdkClient.Connect(connCtx, transport, nil)
	if err != nil {
		cancel()
		return nil, fmt.Errorf("failed to connect to MCP server: %w", err)
	}
	_, stdio := transport.(*mcp.CommandTransport)
	sess := session{ClientSession: clientSession, remote: !stdio}

	var adapters []*ToolAdapter
	for tool, err := range sess.Tools(withCaller(ctx), &mcp.ListToolsParams{}) {
		if err != nil {
			_ = sess.Close()
			return nil, fmt.Errorf("failed to list MCP tools: %w", err)
		}
		if tool != nil {
			adapters = append(adapters, &ToolAdapter{
				mcpTool:    tool,
				session:    clientSession,
				serverName: serverName,
			})
		}
	}
	if !disarm() {
		_ = sess.Close()
		return nil, fmt.Errorf("failed to connect to MCP server: %w", ctx.Err())
	}

	// Assign collision-free names (avoiding names taken by other servers)
	// and store the session keyed by server name so Close() shuts down
	// every subprocess, not just the last one connected.
	c.assignToolNames(serverName, adapters)
	c.mu.Lock()
	c.sessions[serverName] = sess
	for _, adapter := range adapters {
		c.tools[adapter.Name()] = adapter
	}
	c.mu.Unlock()

	return adapters, nil
}

// assignToolNames assigns each adapter a name that is unique across all
// currently registered tools (excluding this server's own, which are
// about to be replaced). Adapters are sorted by raw tool name before
// deduplication, and rare sanitization collisions get a deterministic
// hash suffix derived from the unsanitized "server:tool" identity.
func (c *Client) assignToolNames(serverName string, adapters []*ToolAdapter) {
	c.mu.RLock()
	used := make(map[string]bool, len(c.tools))
	for n, t := range c.tools {
		if t.serverName != serverName {
			used[n] = true
		}
	}
	c.mu.RUnlock()

	// Sort adapters by raw tool name for deterministic naming order
	sort.Slice(adapters, func(i, j int) bool {
		return adapters[i].mcpTool.Name < adapters[j].mcpTool.Name
	})

	bases := make([]string, len(adapters))
	identities := make([]string, len(adapters))
	for i, a := range adapters {
		bases[i] = a.Name()
		identities[i] = a.serverName + ":" + a.mcpTool.Name
	}
	uniq := common.DeduplicateToolNamesWithIdentities(bases, identities, used)
	for i, a := range adapters {
		a.name = uniq[i]
	}
}

// handleToolListChanged re-discovers tools for a server when the SDK notifies
// us of a tools/list change. It removes stale tool adapters for that server
// and re-enumerates via the session's paginating Tools iterator.
func (c *Client) handleToolListChanged(ctx context.Context, req *mcp.ToolListChangedRequest) {
	sess := req.Session

	// Map the SDK session back to the server name we assigned in Connect.
	c.mu.RLock()
	var serverName string
	for name, s := range c.sessions {
		if s.ClientSession == sess {
			serverName = name
			break
		}
	}
	c.mu.RUnlock()
	if serverName == "" {
		// fmt.Fprintf(os.Stderr, "MCP tool list changed notification for unknown session\n")
		return
	}

	// fmt.Printf("MCP server '%s' tools changed, re-discovering...\n", serverName)

	// Collect the new tool set without holding the lock; the SDK's Tools
	// iterator may perform RPCs.
	var adapters []*ToolAdapter
	for tool, err := range sess.Tools(ctx, &mcp.ListToolsParams{}) {
		if err != nil {
			// Keep the tools we already have rather than replacing them with a
			// partial list.
			return
		}
		if tool != nil {
			adapters = append(adapters, &ToolAdapter{
				mcpTool:    tool,
				session:    sess,
				serverName: serverName,
			})
		}
	}

	// Assign collision-free names, then remove stale tool adapters for this
	// server and register the new set.
	c.assignToolNames(serverName, adapters)
	c.mu.Lock()
	for name, t := range c.tools {
		if t.serverName == serverName {
			delete(c.tools, name)
		}
	}
	for _, adapter := range adapters {
		c.tools[adapter.Name()] = adapter
	}
	c.mu.Unlock()

	if c.OnToolsChanged != nil {
		c.OnToolsChanged()
	}
}

// GetTools returns all MCP tools as Tool interface instances, sorted
// deterministically by tool name.
func (c *Client) GetTools() []tool.Tool {
	c.mu.RLock()
	defer c.mu.RUnlock()
	tools := make([]tool.Tool, 0, len(c.tools))
	for _, t := range c.tools {
		tools = append(tools, t)
	}
	sort.Slice(tools, func(i, j int) bool {
		return tools[i].Name() < tools[j].Name()
	})
	return tools
}

// GetTool returns a specific MCP tool by name.
func (c *Client) GetTool(name string) tool.Tool {
	c.mu.RLock()
	defer c.mu.RUnlock()
	t, ok := c.tools[name]
	if !ok {
		return nil
	}
	return t
}

// Close closes all MCP connections.
func (c *Client) Close() error {
	c.mu.RLock()
	sessions := slices.Collect(maps.Values(c.sessions))
	c.mu.RUnlock()

	closeSessions(sessions)
	return nil
}

// lockedBuffer wraps a bytes.Buffer with a mutex so it can be safely written
// by a background goroutine and read by another goroutine on connection failure.
type lockedBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	const maxSize = 8192
	if b.buf.Len() < maxSize {
		writeLen := len(p)
		if b.buf.Len()+writeLen > maxSize {
			writeLen = maxSize - b.buf.Len()
		}
		b.buf.Write(p[:writeLen])
	}
	// returning len(p) so the pipe keeps draining
	return len(p), nil
}

func (b *lockedBuffer) Len() int {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Len()
}

func (b *lockedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// NewStdioTransport creates a new transport that communicates with a subprocess
// using the SDK's CommandTransport for proper process lifecycle (SIGTERM → wait → SIGKILL).
// Stderr is discarded to prevent MCP server output from bleeding into the TUI.
func NewStdioTransport(ctx context.Context, command string, args []string, env []string) (mcp.Transport, error) {
	return NewStdioTransportWithStderr(ctx, command, args, env, io.Discard, "")
}

// NewStdioTransportWithStderr is like NewStdioTransport but writes the subprocess's
// stderr to the provided writer instead of discarding it. This is used by
// ConnectFromConfig to buffer stderr for diagnostics on connection failure.
//
// When `workDir` is non-empty, the subprocess launches with `cmd.Dir = workDir`,
// so any relative paths in `args` (and any CWD-relative behavior the user
// scripts rely on) resolve against that directory. This matters for plugin
// servers shipped via npm-scoped guests whose script paths are plugin-relative.
func NewStdioTransportWithStderr(ctx context.Context, command string, args []string, env []string, stderr io.Writer, workDir string) (mcp.Transport, error) {
	cmd := exec.Command(command, args...)
	cmd.Env = append(os.Environ(), env...)
	if workDir != "" {
		cmd.Dir = workDir
	}

	serr, err := cmd.StderrPipe()
	if err != nil {
		return nil, fmt.Errorf("failed to create stderr pipe: %w", err)
	}
	go func() {
		_, _ = io.Copy(stderr, serr)
	}()

	return &mcp.CommandTransport{
		Command: cmd,
	}, nil
}

type headerRoundTripper struct {
	base    http.RoundTripper
	scheme  string
	host    string
	headers map[string]string
}

func (rt *headerRoundTripper) RoundTrip(req *http.Request) (*http.Response, error) {
	base := rt.base
	if base == nil {
		base = http.DefaultTransport
	}
	if req.URL == nil || !strings.EqualFold(req.URL.Scheme, rt.scheme) || !strings.EqualFold(req.URL.Host, rt.host) {
		return base.RoundTrip(req)
	}
	cloned := req.Clone(req.Context())
	for k, v := range rt.headers {
		cloned.Header.Set(k, v)
	}
	return base.RoundTrip(cloned)
}

// callerKey holds the context of the caller that a request belongs to.
type callerKey struct{}

func withCaller(ctx context.Context) context.Context {
	return context.WithValue(ctx, callerKey{}, ctx)
}

// cleanupTransport ends requests that nobody waits for. The SDK sends two kinds
// without a deadline: the notice that a call was cancelled, which keeps only the
// values of the caller's context, and the DELETE that closes a session.
type cleanupTransport struct{ base http.RoundTripper }

func (t cleanupTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	caller, _ := req.Context().Value(callerKey{}).(context.Context)
	if req.Method != http.MethodDelete && (caller == nil || caller.Err() == nil) {
		return t.base.RoundTrip(req)
	}
	ctx, cancel := context.WithTimeout(req.Context(), remoteCloseTimeout)
	resp, err := t.base.RoundTrip(req.WithContext(ctx))
	if err != nil {
		cancel()
		return nil, err
	}
	resp.Body = cancelOnClose{resp.Body, cancel}
	return resp, nil
}

type cancelOnClose struct {
	io.ReadCloser
	cancel context.CancelFunc
}

func (b cancelOnClose) Close() error {
	defer b.cancel()
	return b.ReadCloser.Close()
}

func remoteHTTPClient(endpoint string, headers map[string]string) (*http.Client, error) {
	base := http.DefaultTransport
	if len(headers) > 0 {
		parsed, err := url.Parse(endpoint)
		if err != nil {
			return nil, fmt.Errorf("invalid endpoint URL %q: %w", endpoint, err)
		}
		base = &headerRoundTripper{
			base:    http.DefaultTransport,
			scheme:  parsed.Scheme,
			host:    parsed.Host,
			headers: maps.Clone(headers),
		}
	}
	return &http.Client{Transport: cleanupTransport{base}}, nil
}

// TransportForServer creates the appropriate mcp.Transport for a server config.
// Supported transport types:
//   - "stdio" (default when command is set) — local subprocess via CommandTransport
//   - "sse"   (default when url is set)   — remote SSE endpoint via SSEClientTransport
//   - "streamable-http"                   — remote streamable HTTP endpoint
//
// The server config should have already had environment variables expanded.
func TransportForServer(ctx context.Context, server *MCPServer) (mcp.Transport, error) {
	kind := server.TransportType
	if kind == "" && server.URL != "" {
		kind = "sse"
	}
	switch kind {
	case "sse", "streamable-http":
		if server.URL == "" {
			return nil, fmt.Errorf("%s transport requires 'url'", kind)
		}
		httpClient, err := remoteHTTPClient(server.URL, server.Headers)
		if err != nil {
			return nil, err
		}
		if kind == "sse" {
			return &mcp.SSEClientTransport{Endpoint: server.URL, HTTPClient: httpClient}, nil
		}
		return &mcp.StreamableClientTransport{Endpoint: server.URL, HTTPClient: httpClient}, nil
	case "", "stdio":
		// handled below
	default:
		return nil, fmt.Errorf("unknown transport type: %q", kind)
	}

	// Stdio subprocess transport (explicit or default)
	if server.Command == "" {
		return nil, fmt.Errorf("server config must specify 'command' for stdio transport or 'url' for remote transport")
	}

	envSlice := make([]string, 0, len(server.Env))
	for k, v := range server.Env {
		envSlice = append(envSlice, k+"="+v)
	}

	t, err := NewStdioTransportWithStderr(ctx, server.Command, server.Args, envSlice, io.Discard, server.Dir)
	if err != nil {
		return nil, err
	}
	return t, nil
}

// ServerConnectResult reports the outcome of connecting a single MCP server.
// Adapters is non-nil on success; Err is non-nil on failure.
type ServerConnectResult struct {
	Name     string
	Adapters []*ToolAdapter
	Err      error
}

// connectServer builds a transport for one configured MCP server and connects it,
// returning the discovered tool adapters and any error. Stdio servers buffer their
// subprocess stderr so diagnostics can be included in the failure message.
func (c *Client) connectServer(ctx context.Context, name string, server MCPServer) ([]*ToolAdapter, error) {
	// Snapshot the desired config before env-var expansion so change
	// detection (here and in Reconcile) isn't sensitive to expansion
	// producing a different string each reload for the same inputs.
	desiredConfig := server
	desiredConfig.Args = slices.Clone(server.Args)
	desiredConfig.Env = maps.Clone(server.Env)
	desiredConfig.Headers = maps.Clone(server.Headers)

	c.mu.RLock()
	_, already := c.sessions[name]
	unchanged := already && mcpServerEqual(c.serverConfigs[name], desiredConfig)
	c.mu.RUnlock()
	if unchanged {
		c.mu.RLock()
		var existing []*ToolAdapter
		for _, t := range c.tools {
			if t.serverName == name {
				existing = append(existing, t)
			}
		}
		c.mu.RUnlock()
		return existing, nil
	}

	// Expand server variables in server configuration unless caller supplied
	// already-resolved literal values (e.g. ACP session/new).
	if !server.SkipEnvExpand {
		server.Args = slices.Clone(server.Args)
		server.Env = maps.Clone(server.Env)
		server.Headers = maps.Clone(server.Headers)
		ExpandServerEnvVars(&server)
	}

	var (
		adapters []*ToolAdapter
		err      error
	)

	isStdio := server.TransportType == "stdio" ||
		(server.TransportType == "" && server.Command != "" && server.URL == "")

	if isStdio {
		envSlice := make([]string, 0, len(server.Env))
		for k, v := range server.Env {
			envSlice = append(envSlice, k+"="+v)
		}
		var stderrBuf lockedBuffer
		var transport mcp.Transport
		transport, err = NewStdioTransportWithStderr(ctx, server.Command, server.Args, envSlice, &stderrBuf, server.Dir)
		if err == nil {
			adapters, err = c.connect(ctx, transport, name)
		}
		if err != nil {
			// Give the stderr goroutine a moment to capture the error.
			time.Sleep(50 * time.Millisecond)
			if stderrBuf.Len() > 0 {
				err = fmt.Errorf("failed to connect to server %s: %w\nstderr:\n%s", name, err, stderrBuf.String())
			} else {
				err = fmt.Errorf("failed to connect to server %s: %w", name, err)
			}
		}
	} else {
		var transport mcp.Transport
		transport, err = TransportForServer(ctx, &server)
		if err == nil {
			adapters, err = await(ctx, func() ([]*ToolAdapter, error) {
				return c.connect(ctx, transport, name)
			})
		}
		if err != nil {
			err = fmt.Errorf("failed to connect to server %s: %w", name, err)
		}
	}

	if err != nil {
		return nil, err
	}

	c.mu.Lock()
	c.serverConfigs[name] = desiredConfig
	c.mu.Unlock()

	return adapters, nil
}

// ConnectFromConfig connects to every enabled server in config in stable
// alphabetical order. Servers that are already connected (same name) are
// skipped, so calling this with a config that includes previously-connected
// servers does not reconnect them — this is what lets main merge plugin
// servers into an already-connected user config without restarting every
// user server.
func (c *Client) ConnectFromConfig(ctx context.Context, config *MCPConfig) error {
	serverNames := make([]string, 0, len(config.McpServers))
	for name := range config.McpServers {
		serverNames = append(serverNames, name)
	}
	sort.Strings(serverNames)

	for _, name := range serverNames {
		server := config.McpServers[name]
		if server.Disabled {
			// fmt.Printf("Skipping disabled MCP server: %s\n", name)
			continue
		}
		if _, err := c.connectServer(ctx, name, server); err != nil {
			return err
		}
	}

	return nil
}

func (c *Client) ConnectFromConfigConcurrent(ctx context.Context, config *MCPConfig, onResult func(ServerConnectResult)) error {
	names := make([]string, 0, len(config.McpServers))
	for name := range config.McpServers {
		names = append(names, name)
	}
	sort.Strings(names)

	var (
		wg       sync.WaitGroup
		errMu    sync.Mutex
		firstErr error
	)

	for _, name := range names {
		server := config.McpServers[name]
		if server.Disabled {
			continue
		}
		wg.Add(1)
		go func(name string, server MCPServer) {
			defer wg.Done()
			adapters, err := c.connectServer(ctx, name, server)
			if onResult != nil {
				onResult(ServerConnectResult{Name: name, Adapters: adapters, Err: err})
			}
			if err != nil {
				errMu.Lock()
				if firstErr == nil {
					firstErr = err
				}
				errMu.Unlock()
			}
		}(name, server)
	}

	wg.Wait()
	return firstErr
}

// mcpServerEqual reports whether two MCPServer configs are equivalent for
// reconnect-detection purposes: same command/args/env/url/transport/dir.
// Disabled is deliberately excluded — callers handle enable/disable via
// the desired-set membership check, not this comparison.
func mcpServerEqual(a, b MCPServer) bool {
	if a.Command != b.Command || a.URL != b.URL || a.TransportType != b.TransportType || a.Dir != b.Dir || a.SkipEnvExpand != b.SkipEnvExpand {
		return false
	}
	if len(a.Args) != len(b.Args) {
		return false
	}
	for i := range a.Args {
		if a.Args[i] != b.Args[i] {
			return false
		}
	}
	if !maps.Equal(a.Env, b.Env) || !maps.Equal(a.Headers, b.Headers) {
		return false
	}
	return true
}

// Reconcile brings the connected server set in line with config: sessions
// for servers that are no longer present (or disabled) are closed, and
// new servers are connected. A server whose name is still present and
// enabled but whose command/args/env/url/dir changed is also closed so
// ConnectFromConfig reconnects it with the new config instead of leaving
// it running on the old one.
func (c *Client) Reconcile(ctx context.Context, config *MCPConfig) error {
	desired := make(map[string]bool)
	for name, server := range config.McpServers {
		if !server.Disabled {
			desired[name] = true
		}
	}

	c.mu.Lock()
	var toClose []session
	for name, s := range c.sessions {
		server, stillDesired := config.McpServers[name]
		changed := stillDesired && !server.Disabled && !mcpServerEqual(c.serverConfigs[name], server)
		if !desired[name] || changed {
			delete(c.sessions, name)
			delete(c.serverConfigs, name)
			toClose = append(toClose, s)
			for n, t := range c.tools {
				if t.serverName == name {
					delete(c.tools, n)
				}
			}
		}
	}
	c.mu.Unlock()

	closeSessions(toClose)

	return c.ConnectFromConfig(ctx, config)
}
