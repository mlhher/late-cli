package main

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"late/internal/acp"
	"late/internal/client"
	"late/internal/common"
	appconfig "late/internal/config"
	"late/internal/executor"
	"late/internal/mcp"
	"late/internal/orchestrator"
	"late/internal/plugin"
	"late/internal/session"
	"late/internal/subagent"
	"late/internal/text"
	"late/internal/tool"
	"late/internal/trust"
	"mime"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

// acpProtocolVersion is the ACP major version this agent speaks.
const acpProtocolVersion = 1

// acpToolOutputLimit bounds tool output echoed to the client. The model still
// receives the full output.
const acpToolOutputLimit = 8000

// runACP serves the Agent Client Protocol over stdin/stdout so editors such as
// T3 Code can drive Late as a chat provider. It returns the exit code.
func runACP(args []string, stdin *os.File, stdout *os.File) int {
	fs := flag.NewFlagSet("acp", flag.ContinueOnError)
	fs.SetOutput(os.Stderr)
	enableImages := fs.Bool("enable-images", false, enableImagesUsage)
	fs.Usage = func() {
		fmt.Fprintln(os.Stderr, "Usage: late acp [flags]\n\nServes the Agent Client Protocol on stdin and stdout for editors such as T3 Code.\n\nFlags:")
		fs.PrintDefaults()
	}
	if err := fs.Parse(args); errors.Is(err, flag.ErrHelp) {
		return 0
	} else if err != nil {
		return 2
	}
	if fs.NArg() > 0 {
		fmt.Fprintf(os.Stderr, "late acp: unexpected argument %q\n", fs.Arg(0))
		return 2
	}

	// stdout carries only protocol messages. Stray prints from anywhere in
	// the process go to stderr instead.
	os.Stdout = os.Stderr

	// Same inert compaction hook the TUI installs (see main).
	executor.SetContextCompactor(func(ctx context.Context) (executor.CompactionReport, error) {
		return executor.CompactionReport{}, executor.ErrCompactionUnavailable
	})

	signals := make(chan os.Signal, 1)
	signal.Notify(signals, os.Interrupt, syscall.SIGHUP, syscall.SIGTERM, syscall.SIGPIPE)
	defer signal.Stop(signals)

	srv := newACPServer(stdout)
	srv.enableImages = *enableImages
	served := make(chan error, 1)
	go func() {
		err := srv.conn.Serve(stdin, srv.handleRequest, srv.handleNotification)
		srv.shutdown()
		served <- err
	}()
	var err error
	code := 0
	select {
	case sig := <-signals:
		srv.conn.Close()
		tool.CleanupCommands()
		// A blocked stdio peer must not keep the process alive.
		select {
		case err = <-served:
		case <-time.After(500 * time.Millisecond):
		}
		code = 128 + int(sig.(syscall.Signal))
	case err = <-served:
		tool.CleanupCommands()
	}
	if err != nil {
		fmt.Fprintf(os.Stderr, "late acp: %v\n", err)
		if code == 0 {
			return 1
		}
	}
	return code
}

type acpServer struct {
	conn         *acp.Conn
	enableImages bool

	mu       sync.Mutex
	plugins  *plugin.PluginManager // loaded with the first session
	cwd      string
	sessions map[string]*acpSession

	// subagentSessions is set when the client shows workers as child
	// sessions (see acpSubagentSupportKey).
	subagentSessions bool
}

func newACPServer(out io.Writer) *acpServer {
	return &acpServer{conn: acp.NewConn(out), sessions: make(map[string]*acpSession)}
}

func (s *acpServer) handleRequest(method string, params json.RawMessage) (any, error) {
	switch method {
	case "initialize":
		var p struct {
			ProtocolVersion    int `json:"protocolVersion"`
			ClientCapabilities struct {
				Meta map[string]any `json:"_meta"`
			} `json:"clientCapabilities"`
		}
		if json.Unmarshal(params, &p) != nil || p.ProtocolVersion < 1 {
			return nil, acp.Errorf(acp.CodeInvalidParams, "invalid initialize params")
		}
		s.mu.Lock()
		s.subagentSessions = p.ClientCapabilities.Meta[acpSubagentSupportKey] == true
		s.mu.Unlock()
		return map[string]any{
			"protocolVersion": acpProtocolVersion,
			"agentCapabilities": map[string]any{
				"loadSession": false,
				"promptCapabilities": map[string]any{
					"image":           true,
					"audio":           false,
					"embeddedContext": false,
				},
				"mcpCapabilities": map[string]any{"http": true, "sse": true},
			},
			"authMethods": []any{},
			"agentInfo":   map[string]any{"name": "late", "title": "Late", "version": common.Version},
		}, nil
	case "session/new":
		var p struct {
			Cwd        string            `json:"cwd"`
			McpServers []json.RawMessage `json:"mcpServers"`
		}
		if err := json.Unmarshal(params, &p); err != nil {
			return nil, acp.Errorf(acp.CodeInvalidParams, "invalid session/new params: %v", err)
		}
		return acp.Work(func() (any, error) {
			clientMCP := parseACPMCPServers(p.McpServers)
			sess, err := s.newSession(p.Cwd, clientMCP)
			if err != nil {
				return nil, err
			}
			return acp.Reply{
				Result: sess.setupResult(),
				Then:   sess.advertiseCommands,
			}, nil
		}), nil
	case "session/set_config_option":
		var p struct {
			SessionID string `json:"sessionId"`
			ConfigID  string `json:"configId"`
			Value     any    `json:"value"`
		}
		if err := json.Unmarshal(params, &p); err != nil {
			return nil, acp.Errorf(acp.CodeInvalidParams, "invalid session/set_config_option params: %v", err)
		}
		value, ok := p.Value.(string)
		if !ok {
			return nil, acp.Errorf(acp.CodeInvalidParams, "%s takes a string", p.ConfigID)
		}
		sess, err := s.session(p.SessionID)
		if err != nil {
			return nil, err
		}
		// Runs on the reader, so settings and prompts apply in wire order.
		return sess.setConfigOption(p.ConfigID, value)
	case "session/prompt":
		var p struct {
			SessionID string            `json:"sessionId"`
			Prompt    []acpContentBlock `json:"prompt"`
		}
		if err := json.Unmarshal(params, &p); err != nil {
			return nil, acp.Errorf(acp.CodeInvalidParams, "invalid session/prompt params: %v", err)
		}
		sess, err := s.session(p.SessionID)
		if err != nil {
			return nil, err
		}
		return sess.prompt(p.Prompt)
	default:
		return nil, acp.Errorf(acp.CodeMethodNotFound, "method not supported: %s", method)
	}
}

func (s *acpServer) handleNotification(method string, params json.RawMessage) {
	if method != "session/cancel" {
		return
	}
	var p struct {
		SessionID string `json:"sessionId"`
	}
	if json.Unmarshal(params, &p) != nil {
		return
	}
	if sess, err := s.session(p.SessionID); err == nil {
		sess.cancel()
	}
}

func (s *acpServer) session(id string) (*acpSession, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	sess, ok := s.sessions[id]
	if !ok {
		return nil, acp.Errorf(acp.CodeInvalidParams, "unknown session: %s", id)
	}
	return sess, nil
}

// shutdown stops every running turn after the client disconnects.
func (s *acpServer) shutdown() {
	// Serve has stopped accepting work and joined all requests.
	var wg sync.WaitGroup
	for _, sess := range s.sessions {
		sess.cancel()
		sess.stopEvents()
		wg.Go(func() { _ = sess.mcp.Close() })
	}
	wg.Wait()
}

// parseACPMCPServers converts ACP session/new mcpServers entries into Late's
// MCPServer configs. Invalid entries are logged to stderr (without secrets) and
// skipped so one bad entry never breaks session creation.
func parseACPMCPServers(raw []json.RawMessage) map[string]mcp.MCPServer {
	if len(raw) == 0 {
		return nil
	}
	servers := make(map[string]mcp.MCPServer, len(raw))
	for i, item := range raw {
		var entry struct {
			Type    string          `json:"type"`
			Name    string          `json:"name"`
			Command string          `json:"command"`
			Args    []string        `json:"args"`
			Env     json.RawMessage `json:"env"`
			URL     string          `json:"url"`
			Headers json.RawMessage `json:"headers"`
		}
		if err := json.Unmarshal(item, &entry); err != nil {
			fmt.Fprintf(os.Stderr, "late acp: skipping invalid MCP server[%d]\n", i)
			continue
		}
		name := strings.TrimSpace(entry.Name)
		if name == "" {
			fmt.Fprintf(os.Stderr, "late acp: skipping MCP server[%d]: missing name\n", i)
			continue
		}
		var srv mcp.MCPServer
		srv.SkipEnvExpand = true
		transport := strings.ToLower(strings.TrimSpace(entry.Type))
		switch transport {
		case "", "stdio":
			if entry.Command == "" {
				fmt.Fprintf(os.Stderr, "late acp: skipping MCP server %q: missing command\n", name)
				continue
			}
			env, err := parseACPNameValues(entry.Env)
			if err != nil {
				fmt.Fprintf(os.Stderr, "late acp: skipping MCP server %q: invalid env\n", name)
				continue
			}
			srv.TransportType = "stdio"
			srv.Command = entry.Command
			srv.Args = entry.Args
			srv.Env = env
		case "http", "streamable-http", "sse":
			if entry.URL == "" {
				fmt.Fprintf(os.Stderr, "late acp: skipping MCP server %q: missing url\n", name)
				continue
			}
			headers, err := parseACPNameValues(entry.Headers)
			if err != nil {
				fmt.Fprintf(os.Stderr, "late acp: skipping MCP server %q: invalid headers\n", name)
				continue
			}
			if transport == "http" {
				transport = "streamable-http"
			}
			srv.TransportType = transport
			srv.URL = entry.URL
			srv.Headers = headers
		default:
			fmt.Fprintf(os.Stderr, "late acp: skipping MCP server %q: unsupported transport\n", name)
			continue
		}
		servers[name] = srv
	}
	return servers
}

// parseACPNameValues decodes either the ACP v1 [{name, value}] array form or a
// plain JSON object map into map[string]string.
func parseACPNameValues(raw json.RawMessage) (map[string]string, error) {
	trimmed := strings.TrimSpace(string(raw))
	if trimmed == "" || trimmed == "null" {
		return nil, nil
	}
	var list []struct {
		Name  string `json:"name"`
		Value string `json:"value"`
	}
	if err := json.Unmarshal(raw, &list); err == nil {
		out := make(map[string]string, len(list))
		for _, item := range list {
			if item.Name != "" {
				out[item.Name] = item.Value
			}
		}
		return out, nil
	}
	var obj map[string]string
	if err := json.Unmarshal(raw, &obj); err == nil {
		return obj, nil
	}
	return nil, errors.New("expected [{name, value}] array or object map")
}

// connectACPMCP connects Late's global mcp_config.json servers, the servers of
// installed plugins and any client-supplied servers from session/new. A client
// server replaces one with the same name. Project configs stay off (see
// trust.SetProjectLocalDisabled).
func connectACPMCP(ctx context.Context, c *mcp.Client, plugins *plugin.PluginManager, clientServers map[string]mcp.MCPServer) {
	merged := &mcp.MCPConfig{McpServers: make(map[string]mcp.MCPServer)}
	config, err := mcp.LoadMCPConfig()
	if err != nil {
		fmt.Fprintln(os.Stderr, "late acp: could not load MCP config")
	} else if config != nil {
		for name, srv := range config.McpServers {
			merged.McpServers[name] = srv
		}
	}
	merged = withPluginMCP(merged, plugins)
	for name, srv := range clientServers {
		merged.McpServers[name] = srv
	}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	_ = c.ConnectFromConfigConcurrent(ctx, merged, func(r mcp.ServerConnectResult) {
		if r.Err != nil {
			// SDK errors may contain the endpoint URL or the server's stderr.
			fmt.Fprintf(os.Stderr, "late acp: MCP server %q failed to connect\n", r.Name)
		}
	})
}

// newSession creates a Late session. The working directory, project trust
// and tool sandbox are process-wide in Late, so one process serves one
// directory. The first session moves the process there before anything is
// loaded.
func (s *acpServer) newSession(cwd string, clientMCP map[string]mcp.MCPServer) (*acpSession, error) {
	if !filepath.IsAbs(cwd) {
		return nil, acp.Errorf(acp.CodeInvalidParams, "cwd must be an absolute path: %q", cwd)
	}
	dir, err := filepath.EvalSymlinks(cwd)
	if err != nil {
		return nil, acp.Errorf(acp.CodeInvalidParams, "cwd is not accessible: %v", err)
	}

	showChildren, err := s.enterDirectory(dir)
	if err != nil {
		return nil, err
	}
	sess, err := s.startSession(dir, showChildren, clientMCP)
	if err != nil {
		return nil, err
	}
	s.mu.Lock()
	s.sessions[sess.id] = sess
	s.mu.Unlock()
	return sess, nil
}

func (s *acpServer) enterDirectory(dir string) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	switch {
	case s.cwd == "":
		if err := os.Chdir(dir); err != nil {
			return false, acp.Errorf(acp.CodeInvalidParams, "cannot enter cwd: %v", err)
		}
		s.cwd = dir
		// Project plugins are executable content, so they stay off here like
		// all other project-local .late content (see startSession).
		s.plugins = loadPlugins("")
	case s.cwd != dir:
		return false, acp.Errorf(acp.CodeInvalidParams, "this Late process serves %s; start another process for %s", s.cwd, dir)
	}

	return s.subagentSessions, nil
}

// acpSession is one ACP session backed by one Late root orchestrator.
type acpSession struct {
	id           string
	conn         *acp.Conn
	root         *orchestrator.BaseOrchestrator
	mcp          *mcp.Client
	plugins      *plugin.PluginManager // nil when plugins could not be loaded
	workerClient *client.Client
	enableImages bool
	discovered   bool // set after a turn succeeds; until then each prompt probes the server again

	models    []acpModelChoice
	subagents *subagent.Registry

	// subagentSessions routes each worker's updates to its own child session.
	subagentSessions bool

	stopEvents func()

	// toolsMu guards the tools that MCP servers and plugins provide.
	toolsMu        sync.Mutex
	enabledTools   map[string]bool
	workerRegistry *common.ToolRegistry
	extensions     []string // MCP and inline plugin tools in both registries

	mu      sync.Mutex
	turn    *acpTurn
	toolSeq int

	// alwaysAllowed names the MCP tools the user allowed for the session.
	alwaysAllowed map[string]bool

	// plannerRef and workerRef are the selected model choices.
	// workerSetting overrides Late's worker routing when set.
	plannerRef    string
	workerRef     string
	workerSetting *appconfig.ModelSetting
	reasoning     map[string]appconfig.ACPReasoning
	plannerModel  string
	plannerEffort string
	workerEfforts map[string]string

	// msgSeq numbers assistant messages. Guarded by mu.
	msgSeq int
}

// acpTurn tracks one session/prompt request.
type acpTurn struct {
	done      chan error
	stop      context.CancelFunc
	submitted bool
	cancelled bool

	stream acpStream // used only by the event reader
}

// acpStream tracks the assistant message being streamed to the client: its
// text and reasoning sent so far, and the ID that groups its chunks.
type acpStream struct {
	sent      string
	thought   string
	messageID string
}

func (srv *acpServer) startSession(cwd string, subagentSessions bool, clientMCP map[string]mcp.MCPServer) (*acpSession, error) {
	conn := srv.conn
	appConfig, err := appconfig.LoadConfig()
	if err != nil {
		fmt.Fprintf(os.Stderr, "Warning: Failed to load app config: %v\n", err)
	}

	// Project-local .late content (skills, subagents, plugins, MCP servers,
	// allowlists) is executable or permission-granting. Without an interactive
	// trust prompt it stays off. Global configuration and plugins still apply.
	trust.SetProjectLocalDisabled(true)

	subagents, warnings := subagent.DiscoverDefault(cwd, knownModelRefs(appConfig), knownExternalToolNames(appConfig))
	for _, w := range warnings {
		fmt.Fprintf(os.Stderr, "Warning (%s): %s\n", w.Path, w.Message)
	}

	maxAsync := appconfig.ResolveMaxAsyncSubagents(appConfig, 0)
	batch := maxAsync > 1 && appConfig != nil && appConfig.BatchSubagentsEnabled()
	systemPrompt := os.Getenv("LATE_SYSTEM_PROMPT")
	if systemPrompt == "" {
		systemPrompt = defaultOrchestratorPrompt(batch, false) +
			"\n\nWhen the user references a skill as `$<name>`, activate it with `activate_skill`."
	}
	systemPrompt = injectSubagentsSection(systemPrompt, subagents.FormatOrchestratorSection(), true)
	systemPrompt = common.ReplacePlaceholders(systemPrompt, map[string]string{
		"${{MAX_ASYNC_SUBAGENTS}}": strconv.Itoa(maxAsync),
		"${{CWD}}":                 cwd,
	})

	def, planner, worker := modelSettings(appConfig)
	rootClient, subagentClient := modelClients(planner, worker, srv.enableImages, nil, nil)

	sessionsDir, err := session.SessionDir()
	if err != nil {
		return nil, fmt.Errorf("failed to get session directory: %w", err)
	}
	id := fmt.Sprintf("session-%s-%s", time.Now().Format("20060102-150405"), randomHex(4))
	historyPath := filepath.Join(sessionsDir, id+".json")

	enabledTools, enabledExternalTools := configuredTools(appConfig)
	// syncTools adds the MCP and plugin tools below.
	sess, subagentTools, _ := buildRegistries(rootClient, historyPath, nil, systemPrompt, true, enabledTools, enabledExternalTools, nil, nil, false)
	saveSubagentHistories := false
	sess.SetSubagentMetadata(0, &saveSubagentHistories)

	root := orchestrator.NewBaseOrchestrator(common.MainAgentID, sess, nil, 0)
	s := &acpSession{
		id:               id,
		conn:             conn,
		root:             root,
		mcp:              mcp.NewClient(),
		plugins:          srv.plugins,
		workerClient:     subagentClient,
		enableImages:     srv.enableImages,
		enabledTools:     enabledTools,
		workerRegistry:   subagentTools,
		subagents:        subagents,
		subagentSessions: subagentSessions,
		alwaysAllowed:    make(map[string]bool),
	}
	s.initOptions(appConfig, def, worker.Model)
	s.mcp.OnToolsChanged = s.syncTools
	connectACPMCP(conn.Context(), s.mcp, s.plugins, clientMCP)
	s.syncTools()

	ctx := context.WithValue(conn.Context(), common.InputProviderKey, acpInputProvider{})
	ctx = context.WithValue(ctx, common.MaxStreamRetriesKey, envInt("LATE_MAX_STREAM_RETRIES", executor.DefaultMaxStreamRetries))
	ctx = context.WithValue(ctx, common.LoopThresholdKey, envInt("LATE_LOOP_THRESHOLD", executor.DefaultLoopThreshold))
	root.SetContext(ctx)
	s.stopEvents = s.forwardEvents(root, s.handleRootEvent)

	runner := s.workerRunner(appConfig, worker.Model, enabledTools, subagentTools)
	registerSpawnTool(sess, true, false, batch,
		tool.SpawnSubagentTool{Runner: runner, Subagents: subagents.All},
		tool.SpawnSubagentsTool{Runner: runner, MaxConcurrent: maxAsync, Subagents: subagents.All})

	if s.plugins != nil {
		s.plugins.CallOnSessionStartHooks(conn.Context())
	}
	return s, nil
}

// syncTools offers the planner and new workers the tools that MCP servers and
// plugins provide now. It runs again when a server changes its tool list.
func (s *acpSession) syncTools() {
	s.toolsMu.Lock()
	defer s.toolsMu.Unlock()
	mcpTools, inlineTools := extensionTools(s.mcp, s.plugins, s.enabledTools)
	tools := mcpTools
	for _, t := range inlineTools {
		tools = append(tools, t)
	}
	replaceTools(s.workerRegistry, s.extensions, tools)
	s.extensions = replaceTools(s.root.Registry(), s.extensions, tools)
}

// Reserve the turn on the reader before a following cancel can arrive.
func (s *acpSession) prompt(blocks []acpContentBlock) (any, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.turn != nil {
		return nil, acp.Errorf(acp.CodeInvalidRequest, "a prompt is already running in this session")
	}
	ctx, stop := context.WithCancel(s.conn.Context())
	turn := &acpTurn{done: make(chan error, 1), stop: stop}
	s.turn = turn
	return acp.Work(func() (any, error) {
		defer stop()
		err := s.runPrompt(ctx, turn, blocks)
		s.mu.Lock()
		s.turn = nil
		cancelled := turn.cancelled
		if turn.submitted && !cancelled && err == nil {
			s.discovered = true
		}
		s.mu.Unlock()
		if cancelled {
			return map[string]any{"stopReason": "cancelled"}, nil
		}
		if err != nil {
			return nil, err
		}
		return map[string]any{"stopReason": "end_turn"}, nil
	}), nil
}

func (s *acpSession) runPrompt(ctx context.Context, turn *acpTurn, blocks []acpContentBlock) error {
	if ctx.Err() != nil {
		return ctx.Err()
	}
	text, images, err := acpPromptText(blocks)
	if err != nil {
		return err
	}
	// Late reads attachments into the message during Submit.
	defer func() {
		for _, path := range images {
			_ = os.Remove(path)
		}
	}()
	if len(images) == 0 {
		reply, ok := s.runCommand(text)
		if !ok {
			reply, ok = s.runPluginCommand(ctx, text)
		}
		if ok {
			s.sendChunk(s.id, "agent_message_chunk", s.nextMessageID(s.id, "c"), reply)
			return nil
		}
	}
	if s.plugins != nil {
		text = s.plugins.HookedMessage(ctx, text)
	}

	if !s.discovered {
		probe, cancel := context.WithTimeout(ctx, 10*time.Second)
		planner := s.root.Session().Client()
		planner.DiscoverBackend(probe)
		if s.workerClient != planner {
			s.workerClient.DiscoverBackend(probe)
		}
		cancel()
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if err := s.root.Submit(text, images); err != nil {
		return err
	}
	s.mu.Lock()
	turn.submitted = true
	if turn.cancelled {
		s.root.Cancel()
	}
	s.mu.Unlock()
	select {
	case err := <-turn.done:
		return err
	case <-s.conn.Done():
		s.cancel()
		return <-turn.done
	}
}

// cancel stops the running turn, its workers, pending approvals and commands.
func (s *acpSession) cancel() {
	s.mu.Lock()
	defer s.mu.Unlock()
	turn := s.turn
	if turn == nil || turn.cancelled {
		return
	}
	turn.cancelled = true
	if turn.stop != nil {
		turn.stop()
	}
	if turn.submitted {
		s.root.Cancel()
	}
}

// forwardEvents binds approvals to this agent's registry. The agent pauses
// at each tool call, so the reader can drain all preceding text before the
// tool is announced. Stop only after the last producer has returned.
func (s *acpSession) forwardEvents(o common.Orchestrator, handle func(common.Event)) func() {
	events := o.Events()
	flush := make(chan chan struct{})
	done := make(chan struct{})
	o.SetMiddlewares(s.middlewares(o.Registry(), func() {
		ack := make(chan struct{})
		flush <- ack
		<-ack
	}))
	go func() {
		defer close(done)
		for {
			select {
			case ev := <-events:
				handle(ev)
			case ack, ok := <-flush:
				for len(events) > 0 {
					handle(<-events)
				}
				if !ok {
					return
				}
				close(ack)
			}
		}
	}()
	return func() { close(flush); <-done }
}

func (s *acpSession) handleRootEvent(ev common.Event) {
	s.mu.Lock()
	turn := s.turn
	s.mu.Unlock()
	if turn == nil {
		return
	}

	switch e := ev.(type) {
	case common.ContentEvent:
		s.streamContent(s.id, &turn.stream, e)
	case common.StatusEvent:
		switch e.Status {
		case "idle":
			turn.done <- nil
		case "error":
			err := e.Error
			if err == nil {
				err = errors.New("Late stopped with an unknown error")
			}
			turn.done <- err
		}
	}
}

// streamContent sends the part of a message that the client has not seen yet.
// Events carry the message so far, not the new part.
func (s *acpSession) streamContent(target string, st *acpStream, e common.ContentEvent) {
	if e.Completed {
		*st = acpStream{}
		return
	}
	if st.messageID == "" && (e.Content != "" || e.ReasoningContent != "") {
		st.messageID = s.nextMessageID(target, "m")
	}
	if delta := streamDelta(&st.thought, e.ReasoningContent); delta != "" {
		s.sendChunk(target, "agent_thought_chunk", st.messageID+"-thought", delta)
	}
	if delta := streamDelta(&st.sent, e.Content); delta != "" {
		s.sendChunk(target, "agent_message_chunk", st.messageID, delta)
	}
}

func (s *acpSession) nextMessageID(target, kind string) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.msgSeq++
	return fmt.Sprintf("%s-%s%d", target, kind, s.msgSeq)
}

func (s *acpSession) sendChunk(target, kind, messageID, text string) {
	s.updateFor(target, map[string]any{
		"sessionUpdate": kind,
		"messageId":     messageID,
		"content":       map[string]any{"type": "text", "text": text},
	})
}

// turnCancelled reports whether no turn is running or it was cancelled.
func (s *acpSession) turnCancelled() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.turn == nil || s.turn.cancelled || s.conn.Context().Err() != nil
}

// streamDelta returns only the new suffix of cumulative content.
func streamDelta(sent *string, content string) string {
	switch {
	case strings.HasPrefix(content, *sent):
		d := content[len(*sent):]
		*sent = content
		return d
	case strings.HasPrefix(*sent, content):
		return ""
	default:
		*sent = content
		return "\n\n" + content
	}
}

func (s *acpSession) update(update map[string]any) { s.updateFor(s.id, update) }

func (s *acpSession) updateFor(sessionID string, update map[string]any) {
	_ = s.conn.Notify("session/update", map[string]any{"sessionId": sessionID, "update": update})
}

const acpDeniedOutput = "Tool execution cancelled by user"

// errACPDenied means that the client did not allow a call.
var errACPDenied = errors.New("denied")

// acpToolCall is one tool call as the client sees it.
type acpToolCall struct {
	session  *acpSession
	tool     common.Tool
	name     string
	args     json.RawMessage
	id       string
	agentID  string
	isWorker bool
	target   string // the session that shows the call
	title    string // without the worker's name
}

func (s *acpSession) newToolCall(ctx context.Context, t common.Tool, tc client.ToolCall) *acpToolCall {
	c := &acpToolCall{session: s, tool: t, name: tc.Function.Name, args: json.RawMessage(tc.Function.Arguments), target: s.id}
	c.agentID = common.GetOrchestratorID(ctx)
	c.isWorker = c.agentID != "" && c.agentID != common.MainAgentID
	if c.isWorker && s.subagentSessions {
		c.target = s.childSessionID(c.agentID)
	}
	if c.title = t.CallString(c.args); strings.TrimSpace(c.title) == "" {
		c.title = c.name
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.toolSeq++
	c.id = fmt.Sprintf("%s/%s/%d", c.agentID, tc.ID, s.toolSeq)
	return c
}

// fields describes the call to the client. Worker calls name the worker when
// they appear on the main session.
func (c *acpToolCall) fields(target string) map[string]any {
	title := c.title
	if c.isWorker && target == c.session.id {
		title = c.agentID + ": " + title
	}
	fields := map[string]any{
		"toolCallId": c.id,
		"title":      title,
		"kind":       acpToolKind(c.name),
		"status":     "pending",
	}
	if json.Valid(c.args) {
		fields["rawInput"] = c.args
	}
	if path := acpToolPath(c.name, c.args); path != "" {
		fields["locations"] = []map[string]any{{"path": path}}
	}
	return fields
}

func (c *acpToolCall) announce() {
	update := c.fields(c.target)
	update["sessionUpdate"] = "tool_call"
	c.session.updateFor(c.target, update)
}

func (c *acpToolCall) finish(status, output string) {
	c.session.toolResult(c.target, c.id, status, output)
}

// approve asks the client when the call needs it and returns the context to run
// the call with. It has already reported the call as failed when it returns an
// error.
func (c *acpToolCall) approve(ctx context.Context) (context.Context, error) {
	s := c.session
	ask, allowKey := acpApproval(c.tool, c.name, c.args)
	if !ask || s.isAlwaysAllowed(allowKey) {
		return ctx, nil
	}
	if err := acpBlockedCommand(ctx, c.tool, c.args); err != nil {
		c.finish("failed", err.Error())
		return ctx, err
	}
	// The client shows approvals on the main session.
	allowed, always := s.requestPermission(ctx, c.fields(s.id), allowKey != "")
	if !allowed || ctx.Err() != nil || s.turnCancelled() {
		c.finish("failed", "Denied")
		return ctx, errACPDenied
	}
	if always {
		s.mu.Lock()
		if s.turn != nil && !s.turn.cancelled && s.conn.Context().Err() == nil {
			s.alwaysAllowed[allowKey] = true
		}
		s.mu.Unlock()
	}
	return context.WithValue(ctx, common.ToolApprovalKey, true), nil
}

// run executes an approved call and reports its result.
func (c *acpToolCall) run(ctx context.Context, next common.ToolRunner, tc client.ToolCall) (string, error) {
	s := c.session
	s.updateFor(c.target, map[string]any{"sessionUpdate": "tool_call_update", "toolCallId": c.id, "status": "in_progress"})
	if ctx.Err() != nil || s.turnCancelled() {
		c.finish("failed", "Cancelled")
		return acpDeniedOutput, nil
	}
	var failed bool
	out, err := next(tool.WithFailureFlag(ctx, &failed), tc)
	switch {
	case err != nil:
		c.finish("failed", err.Error())
	case failed:
		c.finish("failed", out)
	default:
		c.finish("completed", out)
		if c.agentID == common.MainAgentID && (c.name == "create_todos" || c.name == "finish_todo") {
			s.publishPlan()
		}
	}
	return out, err
}

// middlewares runs plugin hooks around the approval. A hook may change the
// arguments of a call, so it runs first and the client approves the final ones.
func (s *acpSession) middlewares(reg *common.ToolRegistry, flush func()) []common.ToolMiddleware {
	approval := s.toolMiddleware(reg, flush)
	if s.plugins == nil {
		return []common.ToolMiddleware{approval}
	}
	mws := []common.ToolMiddleware{s.reportBlockedCalls(reg, flush)}
	mws = append(mws, s.plugins.BuildHookMiddlewares(func(_ context.Context, tc client.ToolCall) bool {
		t := reg.Get(tc.Function.Name)
		if t == nil {
			return true
		}
		ask, allowKey := acpApproval(t, tc.Function.Name, json.RawMessage(tc.Function.Arguments))
		return ask && !s.isAlwaysAllowed(allowKey)
	})...)
	mws = append(mws, approval)
	return append(mws, s.plugins.BuildToolResultMiddlewares()...)
}

// reportBlockedCalls shows the client a call that a plugin stopped before
// toolMiddleware could report it.
func (s *acpSession) reportBlockedCalls(reg *common.ToolRegistry, flush func()) common.ToolMiddleware {
	return func(next common.ToolRunner) common.ToolRunner {
		return func(ctx context.Context, tc client.ToolCall) (string, error) {
			out, err := next(ctx, tc)
			var blocked *plugin.CallBlockedError
			if t := reg.Get(tc.Function.Name); t != nil && errors.As(err, &blocked) {
				flush()
				call := s.newToolCall(ctx, t, tc)
				call.announce()
				call.finish("failed", err.Error())
			}
			return out, err
		}
	}
}

// toolMiddleware reports every tool call to the client and asks the client
// to approve calls that the tool itself marks as needing confirmation.
// Late's saved allowlists and unsupervised mode are deliberately ignored:
// the client's permission mode decides.
func (s *acpSession) toolMiddleware(reg *common.ToolRegistry, flush func()) common.ToolMiddleware {
	return func(next common.ToolRunner) common.ToolRunner {
		return func(ctx context.Context, tc client.ToolCall) (string, error) {
			flush()
			if s.turnCancelled() {
				return acpDeniedOutput, nil
			}
			t := reg.Get(tc.Function.Name)
			if t == nil {
				// Unknown tools fail in the executor without running anything.
				return next(ctx, tc)
			}
			call := s.newToolCall(ctx, t, tc)
			// The client shows each worker itself, so the spawn call is not
			// reported separately.
			if s.subagentSessions && !call.isWorker && acpIsSpawnTool(call.name) && !t.RequiresConfirmation(call.args) {
				return next(ctx, tc)
			}
			call.announce()
			ctx, err := call.approve(ctx)
			if errors.Is(err, errACPDenied) {
				return acpDeniedOutput, nil
			}
			if err != nil {
				return "", err
			}
			return call.run(ctx, next, tc)
		}
	}
}

// acpApproval reports whether the client must approve a call. A non-empty
// allowKey names what the user can allow for the rest of the session; only MCP
// tools have one, because Late asks for every MCP call.
func acpApproval(t common.Tool, name string, args json.RawMessage) (ask bool, allowKey string) {
	switch t := t.(type) {
	case *tool.ShellTool:
		return t.RequiresConfirmationIgnoringAllowList(args), ""
	case *mcp.ToolAdapter:
		return t.RequiresConfirmation(args), name
	}
	// Late lets edits inside the project run unasked. Ask anyway so the
	// client's permission mode decides; it can auto-accept them.
	return t.RequiresConfirmation(args) || acpToolKind(name) == "edit", ""
}

// acpBlockedCommand returns an error for a shell command that Late never runs,
// so the user is not asked about it.
func acpBlockedCommand(ctx context.Context, t common.Tool, args json.RawMessage) error {
	sh, ok := t.(*tool.ShellTool)
	if !ok {
		return nil
	}
	var p struct {
		Command string `json:"command"`
		Cwd     string `json:"cwd"`
	}
	if json.Unmarshal(args, &p) != nil {
		return nil
	}
	if blocked, err := sh.IsCommandBlocked(p.Command, p.Cwd); blocked {
		return sh.WrapError(ctx, err)
	}
	return nil
}

// requestPermission asks the client to allow one tool call. Anything other
// than an explicit allow, including cancellation and disconnects, denies.
// With offerAlways the user can also allow the tool for the rest of the
// session; always reports that choice.
func (s *acpSession) requestPermission(ctx context.Context, call map[string]any, offerAlways bool) (allowed, always bool) {
	var resp struct {
		Outcome struct {
			Outcome  string `json:"outcome"`
			OptionID string `json:"optionId"`
		} `json:"outcome"`
	}
	options := []map[string]any{{"optionId": "allow", "name": "Allow", "kind": "allow_once"}}
	if offerAlways {
		options = append(options, map[string]any{"optionId": "always", "name": "Always allow in this thread", "kind": "allow_always"})
	}
	options = append(options, map[string]any{"optionId": "reject", "name": "Deny", "kind": "reject_once"})
	err := s.conn.Call(ctx, "session/request_permission", map[string]any{
		"sessionId": s.id,
		"toolCall":  call,
		"options":   options,
	}, &resp)
	if err != nil || resp.Outcome.Outcome != "selected" {
		return false, false
	}
	switch resp.Outcome.OptionID {
	case "allow":
		return true, false
	case "always":
		return offerAlways, offerAlways
	}
	return false, false
}

func (s *acpSession) isAlwaysAllowed(name string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.alwaysAllowed[name]
}

func (s *acpSession) toolResult(target, callID, status, output string) {
	if len(output) > acpToolOutputLimit {
		output = text.Cut(output, acpToolOutputLimit) + "\n… (truncated)"
	}
	update := map[string]any{"sessionUpdate": "tool_call_update", "toolCallId": callID, "status": status}
	if output != "" {
		update["content"] = []map[string]any{{"type": "content", "content": map[string]any{"type": "text", "text": output}}}
	}
	s.updateFor(target, update)
}

func acpToolKind(name string) string {
	switch name {
	case "read_file":
		return "read"
	case "search_content", "find_files":
		return "search"
	case "bash":
		return "execute"
	case "write_file", "target_edit", "write_implementation_plan":
		return "edit"
	case "create_todos", "list_todos", "finish_todo":
		return "think"
	default:
		return "other"
	}
}

// acpToolPath returns the absolute file path a tool call names, if any.
func acpToolPath(name string, args json.RawMessage) string {
	var p struct {
		Path string `json:"path"`
		File string `json:"file"`
	}
	if name == "write_implementation_plan" {
		p.Path = "implementation_plan.md"
	} else if json.Unmarshal(args, &p) != nil {
		return ""
	}
	path := p.Path
	if path == "" {
		path = p.File
	}
	if path == "" || filepath.IsAbs(path) {
		return path
	}
	cwd, err := os.Getwd()
	if err != nil {
		return ""
	}
	return filepath.Join(cwd, path)
}

// acpContentBlock is the subset of ACP content blocks Late reads.
type acpContentBlock struct {
	Type     string `json:"type"`
	Text     string `json:"text"`
	Data     string `json:"data"`
	MimeType string `json:"mimeType"`
	URI      string `json:"uri"`
	Name     string `json:"name"`
	Resource *struct {
		URI  string  `json:"uri"`
		Text *string `json:"text"`
	} `json:"resource"`
}

// acpPromptText flattens a prompt into Late's text input and image files,
// which the caller removes after submitting. Content Late cannot use is
// rejected instead of silently dropped.
func acpPromptText(blocks []acpContentBlock) (text string, images []string, err error) {
	defer func() {
		if err != nil {
			for _, path := range images {
				_ = os.Remove(path)
			}
			images = nil
		}
	}()
	var b strings.Builder
	for _, block := range blocks {
		switch block.Type {
		case "text":
			b.WriteString(block.Text)
		case "resource_link":
			fmt.Fprintf(&b, "\nReferenced file: %s\n", acpURIPath(block.URI))
		case "resource":
			if block.Resource == nil || block.Resource.Text == nil {
				return "", images, acp.Errorf(acp.CodeInvalidParams, "Late accepts only text resources")
			}
			fmt.Fprintf(&b, "\nFilename: %s\nContent: ```\n%s\n```\n", acpURIPath(block.Resource.URI), *block.Resource.Text)
		case "image":
			path, err := acpImageFile(block)
			if err != nil {
				return "", images, err
			}
			images = append(images, path)
		default:
			return "", images, acp.Errorf(acp.CodeInvalidParams, "Late does not accept %s content yet", block.Type)
		}
	}
	if strings.TrimSpace(b.String()) == "" && len(images) == 0 {
		return "", nil, acp.Errorf(acp.CodeInvalidParams, "prompt is empty")
	}
	return b.String(), images, nil
}

// acpImageFile writes an image block to a private temporary file.
func acpImageFile(block acpContentBlock) (string, error) {
	data, err := base64.StdEncoding.DecodeString(block.Data)
	if err != nil || len(data) == 0 {
		return "", acp.Errorf(acp.CodeInvalidParams, "image is not valid base64 data")
	}
	if !strings.HasPrefix(http.DetectContentType(data), "image/") {
		return "", acp.Errorf(acp.CodeInvalidParams, "attachment is not an image")
	}
	ext := ".img"
	if exts, _ := mime.ExtensionsByType(block.MimeType); len(exts) > 0 {
		ext = exts[0]
	}
	f, err := os.CreateTemp("", "late-acp-*"+ext)
	if err != nil {
		return "", err
	}
	_, werr := f.Write(data)
	cerr := f.Close()
	if werr != nil || cerr != nil {
		_ = os.Remove(f.Name())
		return "", errors.Join(werr, cerr)
	}
	return f.Name(), nil
}

func acpURIPath(uri string) string {
	if u, err := url.Parse(uri); err == nil && u.Scheme == "file" {
		return u.Path
	}
	return uri
}

// acpInputProvider refuses interactive questions: ACP has no stdin, and the
// agent can ask in its reply instead.
type acpInputProvider struct{}

func (acpInputProvider) Prompt(context.Context, common.PromptRequest) (json.RawMessage, error) {
	return nil, errors.New("interactive input is not available in this client; ask the user in your reply instead")
}

func randomHex(n int) string {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}
