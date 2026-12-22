package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"
	"unicode/utf8"

	"late/internal/acp"
	"late/internal/client"
	"late/internal/common"
	appconfig "late/internal/config"
	"late/internal/mcp"
	"late/internal/tool"
	"late/internal/trust"

	sdk "github.com/modelcontextprotocol/go-sdk/mcp"
)

// TestMain doubles as a fake stdio MCP server when LATE_ACP_FAKE_MCP is set.
func TestMain(m *testing.M) {
	if os.Getenv("LATE_TEST_ACP_SERVER") == "1" {
		os.Exit(runACP(nil, os.Stdin, os.Stdout))
	}
	if os.Getenv("LATE_ACP_FAKE_MCP") == "1" {
		server := sdk.NewServer(&sdk.Implementation{Name: "fake", Version: "1"}, nil)
		type input struct {
			Q string `json:"q"`
		}
		sdk.AddTool(server, &sdk.Tool{Name: "lookup", Description: "Look something up"}, func(_ context.Context, _ *sdk.CallToolRequest, in input) (*sdk.CallToolResult, any, error) {
			return &sdk.CallToolResult{Content: []sdk.Content{&sdk.TextContent{Text: "found " + in.Q}}}, nil, nil
		})
		if err := server.Run(context.Background(), &sdk.StdioTransport{}); err != nil {
			os.Exit(1)
		}
		os.Exit(0)
	}
	os.Exit(m.Run())
}

func TestACPHangup(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Unix signals")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 8*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, os.Args[0])
	cmd.Dir = t.TempDir()
	cmd.Env = []string{"HOME=" + cmd.Dir, "XDG_CONFIG_HOME=" + cmd.Dir, "LATE_TEST_ACP_SERVER=1"}
	input, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	defer input.Close()
	output, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	if _, err := fmt.Fprintln(input, `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":1}}`); err != nil {
		t.Fatal(err)
	}
	var reply map[string]any
	if err := json.NewDecoder(output).Decode(&reply); err != nil || reply["result"] == nil {
		t.Fatalf("initialize: %v %v", reply, err)
	}
	if err := cmd.Process.Signal(syscall.SIGHUP); err != nil {
		t.Fatal(err)
	}
	err = cmd.Wait()
	if cmd.ProcessState.ExitCode() != 128+int(syscall.SIGHUP) {
		t.Fatalf("hangup did not use orderly shutdown: %v", err)
	}
}

// The process must exit when the editor disconnects, even if a connected MCP
// server no longer answers.
func TestACPExitsWhenServerHangs(t *testing.T) {
	remote := sdk.NewServer(&sdk.Implementation{Name: "remote", Version: "1"}, nil)
	handler := sdk.NewStreamableHTTPHandler(func(*http.Request) *sdk.Server { return remote }, nil)
	hung, release := make(chan struct{}, 1), make(chan struct{})
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodDelete {
			handler.ServeHTTP(w, r)
			return
		}
		hung <- struct{}{}
		<-release
	}))
	t.Cleanup(ts.Close)
	t.Cleanup(ts.CloseClientConnections)
	t.Cleanup(func() { close(release) })

	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, os.Args[0])
	cmd.Dir = t.TempDir()
	cmd.Env = append(os.Environ(), "HOME="+cmd.Dir, "XDG_CONFIG_HOME="+cmd.Dir, "LATE_TEST_ACP_SERVER=1")
	input, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	output, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	params, _ := json.Marshal(map[string]any{"cwd": cmd.Dir, "mcpServers": []any{
		map[string]any{"type": "http", "name": "remote", "url": ts.URL, "headers": []any{}},
	}})
	if _, err := fmt.Fprintf(input, `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":1}}
{"jsonrpc":"2.0","id":2,"method":"session/new","params":%s}
`, params); err != nil {
		t.Fatal(err)
	}
	for replies := json.NewDecoder(output); ; {
		var reply map[string]any
		if err := replies.Decode(&reply); err != nil {
			t.Fatal(err)
		}
		if reply["id"] == float64(2) {
			if reply["result"] == nil {
				t.Fatalf("session/new: %v", reply)
			}
			break
		}
	}
	_ = input.Close()
	if err := cmd.Wait(); err != nil {
		t.Fatalf("late acp did not exit cleanly: %v", err)
	}
	select {
	case <-hung:
	default:
		t.Fatal("the server was never asked to close the session")
	}
}

func TestACPTurnDelta(t *testing.T) {
	var sent string
	steps := []struct{ content, want string }{
		{"Hel", "Hel"},
		{"Hello", "lo"},
		{"", ""},            // retry restarted the stream
		{"Hel", ""},         // replays text already shown
		{"Hello wö", " wö"}, // continues past it
		{"Bye", "\n\nBye"},  // a retry that diverges
	}
	for i, step := range steps {
		if got := streamDelta(&sent, step.content); got != step.want {
			t.Fatalf("step %d: delta(%q) = %q, want %q", i, step.content, got, step.want)
		}
	}
}

// fakeModel answers chat completions from the last message in the request.
func fakeModel(t *testing.T, requests chan<- string, c *acpTestClient) *httptest.Server {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if c.down.Load() {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		if r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/props") {
			fmt.Fprintf(w, `{"default_generation_settings":{"n_ctx":32768},"modalities":{"vision":%t}}`, !c.noVision.Load())
			return
		}
		if r.Method != http.MethodPost || !strings.HasSuffix(r.URL.Path, "/chat/completions") {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		var req struct {
			Model    string          `json:"model"`
			Effort   string          `json:"reasoning_effort"`
			Template json.RawMessage `json:"chat_template_kwargs"`
			Messages []struct {
				Role    string          `json:"role"`
				Content json.RawMessage `json:"content"`
			} `json:"messages"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		if requests != nil {
			requests <- req.Model + ":" + req.Effort + ":" + string(req.Template)
		}
		last := req.Messages[len(req.Messages)-1]
		w.Header().Set("Content-Type", "text/event-stream")
		send := func(delta string, finish string) {
			chunk := fmt.Sprintf(`{"id":"c","choices":[{"index":0,"delta":%s`, delta)
			if finish != "" {
				chunk += fmt.Sprintf(`,"finish_reason":%q`, finish)
			}
			fmt.Fprintf(w, "data: %s}]}\n\n", chunk)
			w.(http.Flusher).Flush()
		}
		text := func(s string) string { b, _ := json.Marshal(map[string]string{"content": s}); return string(b) }

		switch {
		case strings.Contains(string(last.Content), "data:image/png;base64,"):
			send(text("I see an image."), "stop")
		case strings.Contains(string(last.Content), "Vision not supported by current model"):
			send(text("Image placeholder."), "stop")
		case strings.Contains(string(last.Content), "which model"):
			send(text("model="+req.Model), "stop")
		case strings.Contains(string(last.Content), "think first"):
			send(`{"reasoning_content":"Pondering"}`, "")
			send(`{"reasoning_content":" deeply"}`, "")
			send(text("Answer."), "stop")
		case strings.Contains(string(last.Content), "plan it"):
			args, _ := json.Marshal(map[string]any{"todos": []string{"Read code", "Fix bug"}})
			send(fmt.Sprintf(`{"tool_calls":[{"index":0,"id":"call_t","type":"function","function":{"name":"create_todos","arguments":%q}}]}`, args), "tool_calls")
		case strings.Contains(string(last.Content), "use lookup"):
			send(`{"tool_calls":[{"index":0,"id":"call_m","type":"function","function":{"name":"fake__lookup","arguments":"{\"q\":\"x\"}"}}]}`, "tool_calls")
		case last.Role == "tool":
			send(text("Done."), "stop")
		case strings.Contains(string(last.Content), "WRITE_GOAL"):
			args, _ := json.Marshal(map[string]string{"path": "worker.txt", "content": "x"})
			send(fmt.Sprintf(`{"tool_calls":[{"index":0,"id":"call_w","type":"function","function":{"name":"write_file","arguments":%q}}]}`, args), "tool_calls")
		case strings.Contains(string(last.Content), "delegate"):
			args, _ := json.Marshal(map[string]string{"goal": "WRITE_GOAL", "agent_type": "coder"})
			send(fmt.Sprintf(`{"tool_calls":[{"index":0,"id":"call_s","type":"function","function":{"name":"spawn_subagent","arguments":%q}}]}`, args), "tool_calls")
		case strings.Contains(string(last.Content), "fail command"):
			send(`{"tool_calls":[{"index":0,"id":"call_fail","type":"function","function":{"name":"bash","arguments":"{\"command\":\"exit 7\"}"}}]}`, "tool_calls")
		case strings.Contains(string(last.Content), "touch"):
			args, _ := json.Marshal(map[string]string{"command": "touch marker.txt"})
			send(text("I'll touch it."), "")
			send(fmt.Sprintf(`{"tool_calls":[{"index":0,"id":"call_1","type":"function","function":{"name":"bash","arguments":%q}}]}`, args), "tool_calls")
		case strings.Contains(string(last.Content), "wait"):
			c.waiting <- struct{}{}
			<-r.Context().Done()
			return
		default:
			send(text("Héllo "), "")
			send(text("👋 wörld"), "stop")
		}
		fmt.Fprint(w, "data: [DONE]\n\n")
	}))
	t.Cleanup(srv.Close)
	return srv
}

type acpTestClient struct {
	t        *testing.T
	in       io.Writer
	msgs     chan map[string]any
	nextID   int
	down     atomic.Bool
	noVision atomic.Bool
	waiting  chan struct{}
	early    []map[string]any // read ahead of the next receive
}

func startACPTest(t *testing.T) (*acpTestClient, string) {
	return startACPWithReasoning(t, nil)
}

func startACPWithReasoning(t *testing.T, requests chan<- string, setup ...func(*acpServer)) (*acpTestClient, string) {
	home := t.TempDir()
	project := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, ".config"))
	t.Setenv("TMPDIR", t.TempDir())
	c := &acpTestClient{t: t, msgs: make(chan map[string]any, 256), waiting: make(chan struct{}, 1)}
	modelURL := fakeModel(t, requests, c).URL
	t.Setenv("OPENAI_BASE_URL", modelURL)
	t.Setenv("OPENAI_API_KEY", "test")
	t.Setenv("OPENAI_MODEL", "fake")
	t.Setenv("LATE_MAX_STREAM_RETRIES", "0")
	t.Chdir(project)
	configDir, err := os.UserConfigDir()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(configDir, "late"), 0o700); err != nil {
		t.Fatal(err)
	}
	config := fmt.Sprintf(`{"models":[{"id":"big","url":%q,"key":"k","model":"fake-big"}]}`, modelURL)
	if requests != nil {
		config = config[:len(config)-1] + `,"acp_reasoning":{"fake":{"levels":["off","low","xhigh"],"chat_template":true},"big":{"levels":["medium","high"]}}}`
	}
	if err := os.WriteFile(filepath.Join(configDir, "late", "config.json"), []byte(config), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { trust.SetProjectLocalDisabled(false) })

	inR, inW := io.Pipe()
	outR, outW := io.Pipe()
	srv := newACPServer(outW)
	for _, f := range setup {
		f(srv)
	}
	served, read := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(served)
		_ = srv.conn.Serve(inR, srv.handleRequest, srv.handleNotification)
		srv.shutdown()
		_ = outW.Close()
	}()
	t.Cleanup(func() {
		_ = inW.Close()
		<-served
		<-read
	})

	c.in = inW
	go func() {
		defer close(read)
		sc := bufio.NewScanner(outR)
		sc.Buffer(nil, 1<<20)
		for sc.Scan() {
			var msg map[string]any
			if err := json.Unmarshal(sc.Bytes(), &msg); err != nil || msg["jsonrpc"] != "2.0" {
				t.Errorf("invalid protocol line %q: %v", sc.Text(), err)
				continue
			}
			c.msgs <- msg
		}
	}()
	dir, _ := filepath.EvalSymlinks(project)
	return c, dir
}

func (c *acpTestClient) send(msg map[string]any) {
	msg["jsonrpc"] = "2.0"
	data, _ := json.Marshal(msg)
	if _, err := c.in.Write(append(data, '\n')); err != nil {
		c.t.Fatal(err)
	}
}

// request sends a request and returns the response and the messages that
// arrived before it. onRequest answers requests from the agent; a nil result
// leaves the request unanswered.
func (c *acpTestClient) request(method string, params any, onRequest func(map[string]any) any) (map[string]any, []map[string]any) {
	c.t.Helper()
	c.nextID++
	id := float64(c.nextID)
	c.send(map[string]any{"id": id, "method": method, "params": params})
	resp, before := c.receive(id, onRequest)
	if method == "session/new" && resp["error"] == nil {
		c.awaitCommands()
	}
	return resp, before
}

// awaitCommands waits for the command list that follows a new session. The
// server sends it after the response, so a quick prompt could finish first.
// The next receive returns the messages read here.
func (c *acpTestClient) awaitCommands() {
	c.t.Helper()
	timeout := time.After(10 * time.Second)
	for {
		select {
		case msg := <-c.msgs:
			c.early = append(c.early, msg)
			if len(updatesOfKind([]map[string]any{msg}, "available_commands_update")) > 0 {
				return
			}
		case <-timeout:
			c.t.Fatal("no command list after session/new")
		}
	}
}

func (c *acpTestClient) receive(id float64, onRequest func(map[string]any) any) (map[string]any, []map[string]any) {
	c.t.Helper()
	before := c.early
	c.early = nil
	timeout := time.After(10 * time.Second)
	for {
		select {
		case msg := <-c.msgs:
			if msg["id"] == id && msg["method"] == nil {
				return msg, before
			}
			if msg["method"] != nil && msg["id"] != nil {
				if onRequest == nil {
					c.t.Fatalf("unexpected agent request: %v", msg)
				}
				if result := onRequest(msg); result != nil {
					c.send(map[string]any{"id": msg["id"], "result": result})
				}
			}
			before = append(before, msg)
		case <-timeout:
			c.t.Fatalf("no response to request %v", id)
		}
	}
}

func agentText(msgs []map[string]any) string {
	var b strings.Builder
	for _, msg := range msgs {
		update, _ := msg["params"].(map[string]any)["update"].(map[string]any)
		if update["sessionUpdate"] == "agent_message_chunk" {
			b.WriteString(update["content"].(map[string]any)["text"].(string))
		}
	}
	return b.String()
}

func stopReason(t *testing.T, resp map[string]any) string {
	t.Helper()
	result, ok := resp["result"].(map[string]any)
	if !ok {
		t.Fatalf("prompt failed: %v", resp["error"])
	}
	return result["stopReason"].(string)
}

func TestACPSession(t *testing.T) {
	c, project := startACPTest(t)

	resp, _ := c.request("initialize", map[string]any{"protocolVersion": 2}, nil)
	if v := resp["result"].(map[string]any)["protocolVersion"]; v != float64(1) {
		t.Fatalf("protocolVersion = %v", v)
	}
	resp, _ = c.request("session/new", map[string]any{"cwd": project, "mcpServers": []any{}}, nil)
	sessionID := resp["result"].(map[string]any)["sessionId"].(string)

	prompt := func(text string, onRequest func(map[string]any) any) (map[string]any, []map[string]any) {
		return c.request("session/prompt", map[string]any{
			"sessionId": sessionID,
			"prompt":    []any{map[string]any{"type": "text", "text": text}},
		}, onRequest)
	}

	t.Run("streams text once", func(t *testing.T) {
		resp, updates := prompt("hello", nil)
		if got := stopReason(t, resp); got != "end_turn" {
			t.Fatalf("stopReason = %s", got)
		}
		if got := agentText(updates); got != "Héllo 👋 wörld" {
			t.Fatalf("streamed %q", got)
		}
	})

	marker := filepath.Join(project, "marker.txt")
	answer := func(optionID string) func(map[string]any) any {
		return func(req map[string]any) any {
			if req["method"] != "session/request_permission" {
				t.Fatalf("unexpected request %v", req["method"])
			}
			title := req["params"].(map[string]any)["toolCall"].(map[string]any)["title"].(string)
			if !strings.Contains(title, "touch marker.txt") {
				t.Fatalf("permission title %q", title)
			}
			return map[string]any{"outcome": map[string]any{"outcome": "selected", "optionId": optionID}}
		}
	}

	t.Run("denied command does not run", func(t *testing.T) {
		resp, updates := prompt("please touch it", answer("reject"))
		if got := stopReason(t, resp); got != "end_turn" {
			t.Fatalf("stopReason = %s", got)
		}
		if _, err := os.Stat(marker); !os.IsNotExist(err) {
			t.Fatalf("marker exists after denial: %v", err)
		}
		var kinds []string
		for _, msg := range updates {
			if update, ok := msg["params"].(map[string]any)["update"].(map[string]any); ok {
				kinds = append(kinds, update["sessionUpdate"].(string))
			}
		}
		if len(kinds) < 2 || kinds[0] != "agent_message_chunk" || kinds[1] != "tool_call" {
			t.Fatalf("update order = %v, want text before tool_call", kinds)
		}
		if got := agentText(updates); got != "I'll touch it.Done." {
			t.Fatalf("streamed %q", got)
		}
	})

	t.Run("cancel while approval is pending", func(t *testing.T) {
		resp, _ := prompt("please touch it", func(map[string]any) any {
			c.send(map[string]any{"method": "session/cancel", "params": map[string]any{"sessionId": sessionID}})
			return nil
		})
		if got := stopReason(t, resp); got != "cancelled" {
			t.Fatalf("stopReason = %s", got)
		}
		if _, err := os.Stat(marker); !os.IsNotExist(err) {
			t.Fatalf("marker exists after cancel: %v", err)
		}
	})

	t.Run("approved command runs", func(t *testing.T) {
		resp, _ := prompt("please touch it", answer("allow"))
		if got := stopReason(t, resp); got != "end_turn" {
			t.Fatalf("stopReason = %s", got)
		}
		if _, err := os.Stat(marker); err != nil {
			t.Fatalf("marker missing after approval: %v", err)
		}
	})

	t.Run("worker edits need approval", func(t *testing.T) {
		var asked []string
		resp, _ := prompt("please delegate", func(req map[string]any) any {
			call := req["params"].(map[string]any)["toolCall"].(map[string]any)
			asked = append(asked, call["title"].(string))
			return map[string]any{"outcome": map[string]any{"outcome": "selected", "optionId": "reject"}}
		})
		if got := stopReason(t, resp); got != "end_turn" {
			t.Fatalf("stopReason = %s", got)
		}
		if len(asked) != 1 || !strings.HasPrefix(asked[0], "coder-subagent-0: ") {
			t.Fatalf("permission requests = %q", asked)
		}
		if _, err := os.Stat(filepath.Join(project, "worker.txt")); !os.IsNotExist(err) {
			t.Fatalf("worker wrote despite denial: %v", err)
		}
	})

	t.Run("cancel stops the turn", func(t *testing.T) {
		go func() {
			<-c.waiting
			c.send(map[string]any{"method": "session/cancel", "params": map[string]any{"sessionId": sessionID}})
		}()
		resp, _ := prompt("wait", nil)
		if got := stopReason(t, resp); got != "cancelled" {
			t.Fatalf("stopReason = %s", got)
		}
		resp, _ = prompt("hello", nil)
		if got := stopReason(t, resp); got != "end_turn" {
			t.Fatalf("after cancel: stopReason = %s", got)
		}
	})

	t.Run("rejects unsupported input", func(t *testing.T) {
		resp, _ := c.request("session/prompt", map[string]any{
			"sessionId": sessionID,
			"prompt":    []any{map[string]any{"type": "image", "data": "", "mimeType": "image/png"}},
		}, nil)
		if resp["error"] == nil {
			t.Fatal("image prompt accepted")
		}
		resp, _ = c.request("session/set_mode", map[string]any{"sessionId": sessionID}, nil)
		if code := resp["error"].(map[string]any)["code"]; code != float64(-32601) {
			t.Fatalf("unknown method code = %v", code)
		}
		resp, _ = c.request("session/new", map[string]any{"cwd": t.TempDir(), "mcpServers": []any{}}, nil)
		if resp["error"] == nil {
			t.Fatal("second working directory accepted")
		}
	})
}

func updatesOfKind(msgs []map[string]any, kind string) []map[string]any {
	var out []map[string]any
	for _, msg := range msgs {
		params, _ := msg["params"].(map[string]any)
		if update, ok := params["update"].(map[string]any); ok && update["sessionUpdate"] == kind {
			out = append(out, update)
		}
	}
	return out
}

func TestACPSessionFeatures(t *testing.T) {
	c, project := startACPTest(t)
	c.request("initialize", map[string]any{"protocolVersion": 1}, nil)
	resp, _ := c.request("session/new", map[string]any{"cwd": project, "mcpServers": []any{}}, nil)
	result := resp["result"].(map[string]any)
	sessionID := result["sessionId"].(string)
	options := result["configOptions"].([]any)
	if len(options) != 2 {
		t.Fatalf("configOptions = %v", options)
	}
	model := options[0].(map[string]any)
	if model["category"] != "model" || model["currentValue"] != "default" || len(model["options"].([]any)) != 2 {
		t.Fatalf("model option = %v", model)
	}

	prompt := func(text string) (map[string]any, []map[string]any) {
		return c.request("session/prompt", map[string]any{
			"sessionId": sessionID,
			"prompt":    []any{map[string]any{"type": "text", "text": text}},
		}, nil)
	}

	t.Run("advertises commands after session/new", func(t *testing.T) {
		_, updates := prompt("/help")
		cmds := updatesOfKind(updates, "available_commands_update")
		if len(cmds) != 1 || len(cmds[0]["availableCommands"].([]any)) != len(acpCommands) {
			t.Fatalf("commands update = %v", cmds)
		}
		if got := agentText(updates); !strings.Contains(got, "`/todos`") || !strings.Contains(got, "plugins and their hooks are active") {
			t.Fatalf("/help replied %q", got)
		}
	})

	t.Run("terminal commands explain themselves", func(t *testing.T) {
		_, updates := prompt("/rewind")
		if got := agentText(updates); !strings.Contains(got, "checkpoints") {
			t.Fatalf("/rewind replied %q", got)
		}
	})

	t.Run("switches planner model", func(t *testing.T) {
		resp, _ := c.request("session/set_config_option", map[string]any{"sessionId": sessionID, "configId": "model", "value": "nope"}, nil)
		if resp["error"] == nil {
			t.Fatal("unknown model accepted")
		}
		resp, _ = c.request("session/set_config_option", map[string]any{"sessionId": sessionID, "configId": "model", "value": "big"}, nil)
		opts := resp["result"].(map[string]any)["configOptions"].([]any)
		if v := opts[0].(map[string]any)["currentValue"]; v != "big" {
			t.Fatalf("currentValue = %v", v)
		}
		_, updates := prompt("which model")
		if got := agentText(updates); got != "model=fake-big" {
			t.Fatalf("after switch: %q", got)
		}
		_, updates = prompt("/model")
		if got := agentText(updates); !strings.Contains(got, "Planner model: big · fake-big") {
			t.Fatalf("/model replied %q", got)
		}
		_, updates = prompt("/subagents which model")
		if got := agentText(updates); got != "model=fake-big" {
			t.Fatalf("command with arguments did not reach the planner: %q", got)
		}
	})

	t.Run("streams reasoning as thoughts", func(t *testing.T) {
		_, updates := prompt("think first")
		var thought strings.Builder
		for _, u := range updatesOfKind(updates, "agent_thought_chunk") {
			thought.WriteString(u["content"].(map[string]any)["text"].(string))
		}
		if thought.String() != "Pondering deeply" || agentText(updates) != "Answer." {
			t.Fatalf("thought %q, text %q", thought.String(), agentText(updates))
		}
	})

	t.Run("publishes todos as plan", func(t *testing.T) {
		_, updates := prompt("plan it")
		plans := updatesOfKind(updates, "plan")
		if len(plans) != 1 {
			t.Fatalf("plan updates = %v", plans)
		}
		entries := plans[0]["entries"].([]any)
		if len(entries) != 2 || entries[1].(map[string]any)["content"] != "Fix bug" || entries[0].(map[string]any)["status"] != "pending" {
			t.Fatalf("entries = %v", entries)
		}
		_, updates = prompt("/todos")
		if got := agentText(updates); got != "1. [ ] Read code\n2. [ ] Fix bug" {
			t.Fatalf("/todos replied %q", got)
		}
	})
}

// tinyPNG is a valid 1x1 PNG.
const tinyPNG = "iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAYAAAAfFcSJAAAADUlEQVR42mP8z8BQDwAEhQGAhKmMIQAAAABJRU5ErkJggg=="

func TestACPImagesAndWorkerSessions(t *testing.T) {
	c, project := startACPTest(t)
	resp, _ := c.request("initialize", map[string]any{
		"protocolVersion":    1,
		"clientCapabilities": map[string]any{"_meta": map[string]any{acpSubagentSupportKey: true}},
	}, nil)
	caps := resp["result"].(map[string]any)["agentCapabilities"].(map[string]any)["promptCapabilities"].(map[string]any)
	if caps["image"] != true {
		t.Fatalf("promptCapabilities = %v", caps)
	}
	resp, _ = c.request("session/new", map[string]any{"cwd": project, "mcpServers": []any{}}, nil)
	sessionID := resp["result"].(map[string]any)["sessionId"].(string)

	t.Run("probes the server again after a failed turn", func(t *testing.T) {
		c.down.Store(true)
		resp, _ := c.request("session/prompt", map[string]any{
			"sessionId": sessionID,
			"prompt":    []any{map[string]any{"type": "text", "text": "hello"}},
		}, nil)
		c.down.Store(false)
		if resp["error"] == nil {
			t.Fatalf("turn against a down server succeeded: %v", resp)
		}
		// The next subtest sends an image, which only reaches the model if
		// vision was detected after the server came back.
	})

	t.Run("passes images to the model", func(t *testing.T) {
		resp, updates := c.request("session/prompt", map[string]any{
			"sessionId": sessionID,
			"prompt": []any{
				map[string]any{"type": "text", "text": "What is this?"},
				map[string]any{"type": "image", "mimeType": "image/png", "data": tinyPNG},
			},
		}, nil)
		if got := stopReason(t, resp); got != "end_turn" {
			t.Fatalf("stopReason = %s", got)
		}
		if got := agentText(updates); got != "I see an image." {
			t.Fatalf("streamed %q", got)
		}
		leftovers, _ := filepath.Glob(filepath.Join(os.TempDir(), "late-acp-*"))
		if len(leftovers) != 0 {
			t.Fatalf("temporary images left behind: %v", leftovers)
		}
	})

	t.Run("workers report in child sessions", func(t *testing.T) {
		var asked []string
		resp, msgs := c.request("session/prompt", map[string]any{
			"sessionId": sessionID,
			"prompt":    []any{map[string]any{"type": "text", "text": "please delegate"}},
		}, func(req map[string]any) any {
			params := req["params"].(map[string]any)
			if params["sessionId"] != sessionID {
				t.Errorf("permission asked on %v", params["sessionId"])
			}
			asked = append(asked, params["toolCall"].(map[string]any)["title"].(string))
			return map[string]any{"outcome": map[string]any{"outcome": "selected", "optionId": "allow"}}
		})
		if got := stopReason(t, resp); got != "end_turn" {
			t.Fatalf("stopReason = %s", got)
		}
		child := sessionID + "/coder-subagent-0"
		var rootKinds []string
		var started, completed map[string]any
		var childTools, childText int
		for _, msg := range msgs {
			params, _ := msg["params"].(map[string]any)
			update, ok := params["update"].(map[string]any)
			if !ok {
				continue
			}
			switch params["sessionId"] {
			case sessionID:
				rootKinds = append(rootKinds, fmt.Sprint(update["sessionUpdate"], ":", update["title"]))
				if meta, ok := update["_meta"].(map[string]any); ok {
					if m, ok := meta[acpSubagentStartedKey].(map[string]any); ok && started == nil {
						started = m
					}
					if m, ok := meta[acpSubagentCompletedKey].(map[string]any); ok {
						completed = m
					}
				}
			case child:
				switch update["sessionUpdate"] {
				case "tool_call":
					childTools++
				case "agent_message_chunk":
					if completed != nil {
						t.Error("received worker text after completion")
					}
					childText++
				}
			default:
				t.Errorf("update for unknown session %v", params["sessionId"])
			}
		}
		if started == nil || started["agentId"] != child || started["task"] != "WRITE_GOAL" {
			t.Fatalf("started meta = %v (root updates %q)", started, rootKinds)
		}
		if completed == nil || completed["success"] != true {
			t.Fatalf("completed meta = %v", completed)
		}
		if childTools != 1 || childText != 1 {
			t.Fatalf("child session: %d tool calls, %d text chunks", childTools, childText)
		}
		for _, k := range rootKinds {
			if strings.Contains(k, "Spawning") {
				t.Fatalf("spawn call reported on main session: %q", rootKinds)
			}
		}
		if len(asked) != 1 || !strings.HasPrefix(asked[0], "coder-subagent-0: ") {
			t.Fatalf("permission requests = %q", asked)
		}
		if _, err := os.Stat(filepath.Join(project, "worker.txt")); err != nil {
			t.Fatalf("approved worker edit missing: %v", err)
		}
	})
}

func TestACPGlobalMCPServers(t *testing.T) {
	c, project := startACPTest(t)
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	configDir, _ := os.UserConfigDir()
	mcpConfig, _ := json.Marshal(map[string]any{"mcpServers": map[string]any{
		"fake": map[string]any{"command": exe, "env": map[string]string{"LATE_ACP_FAKE_MCP": "1"}},
	}})
	if err := os.WriteFile(filepath.Join(configDir, "late", "mcp_config.json"), mcpConfig, 0o600); err != nil {
		t.Fatal(err)
	}
	c.request("initialize", map[string]any{"protocolVersion": 1}, nil)
	resp, _ := c.request("session/new", map[string]any{"cwd": project, "mcpServers": []any{}}, nil)
	sessionID := resp["result"].(map[string]any)["sessionId"].(string)

	lookup := func(onRequest func(map[string]any) any) string {
		_, updates := c.request("session/prompt", map[string]any{
			"sessionId": sessionID,
			"prompt":    []any{map[string]any{"type": "text", "text": "use lookup"}},
		}, onRequest)
		for _, u := range updatesOfKind(updates, "tool_call_update") {
			if u["status"] == "completed" {
				b, _ := json.Marshal(u["content"])
				return string(b)
			}
		}
		t.Fatalf("lookup did not complete: %v", updates)
		return ""
	}

	asked := 0
	out := lookup(func(req map[string]any) any {
		asked++
		var ids []string
		for _, o := range req["params"].(map[string]any)["options"].([]any) {
			ids = append(ids, o.(map[string]any)["optionId"].(string))
		}
		if strings.Join(ids, ",") != "allow,always,reject" {
			t.Errorf("options = %v", ids)
		}
		return map[string]any{"outcome": map[string]any{"outcome": "selected", "optionId": "always"}}
	})
	if asked != 1 || !strings.Contains(out, "found x") {
		t.Fatalf("asked %d times, output %s", asked, out)
	}
	// Allowed for the rest of the session: a second call must not ask.
	if out := lookup(nil); !strings.Contains(out, "found x") {
		t.Fatalf("second call output %s", out)
	}
}

func TestACPCancelDuringMCPStartup(t *testing.T) {
	c, project := startACPTest(t)
	c.request("initialize", map[string]int{"protocolVersion": 1}, nil)
	first, _ := c.request("session/new", map[string]string{"cwd": project}, nil)
	id := first["result"].(map[string]any)["sessionId"]
	c.send(map[string]any{"method": "session/prompt", "id": 3, "params": map[string]any{"sessionId": id, "prompt": []any{map[string]string{"type": "text", "text": "wait"}}}})
	select {
	case <-c.waiting:
	case <-time.After(3 * time.Second):
		t.Fatal("model did not start")
	}
	started, release := make(chan struct{}, 1), make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case started <- struct{}{}:
		default:
		}
		<-release
		http.Error(w, "unavailable", http.StatusBadRequest)
	}))
	defer srv.Close()
	defer close(release)
	c.send(map[string]any{"id": 4, "method": "session/new", "params": map[string]any{"cwd": project, "mcpServers": []any{map[string]string{"name": "slow", "type": "http", "url": srv.URL}}}})
	select {
	case <-started:
	case <-time.After(3 * time.Second):
		t.Fatal("MCP did not start")
	}
	c.send(map[string]any{"method": "session/cancel", "params": map[string]any{"sessionId": id}})
	timeout := time.After(2 * time.Second)
	for {
		select {
		case msg := <-c.msgs:
			if msg["id"] == float64(3) {
				if stopReason(t, msg) != "cancelled" {
					t.Fatal(msg)
				}
				return
			}
		case <-timeout:
			t.Fatal("MCP startup blocked cancellation")
		}
	}
}

func TestACPMCPDiagnostics(t *testing.T) {
	c, project := startACPTest(t)
	capture, err := os.CreateTemp(t.TempDir(), "stderr")
	if err != nil {
		t.Fatal(err)
	}
	old := os.Stderr
	os.Stderr = capture
	defer func() { os.Stderr = old; _ = capture.Close() }()
	c.request("initialize", map[string]int{"protocolVersion": 1}, nil)
	c.request("session/new", map[string]any{"cwd": project, "mcpServers": []any{
		map[string]any{"name": "broken", "command": "sh", "args": []string{"-c", "echo private-marker >&2; exit 1"}},
	}}, nil)
	b, err := os.ReadFile(capture.Name())
	if err != nil || !strings.Contains(string(b), "broken") || strings.Contains(string(b), "private-marker") {
		t.Errorf("expected only server identity, got %q (%v)", b, err)
	}
}

func TestACPClientMCPServers(t *testing.T) {
	c, project := startACPTest(t)
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}

	var failLookup atomic.Bool
	// Start a real in-process Streamable HTTP MCP server requiring Bearer auth.
	remoteSrv := sdk.NewServer(&sdk.Implementation{Name: "remote", Version: "1"}, nil)
	type input struct {
		Q string `json:"q"`
	}
	sdk.AddTool(remoteSrv, &sdk.Tool{Name: "lookup", Description: "Remote lookup"}, func(_ context.Context, _ *sdk.CallToolRequest, in input) (*sdk.CallToolResult, any, error) {
		return &sdk.CallToolResult{IsError: failLookup.Load(), Content: []sdk.Content{&sdk.TextContent{Text: "remote " + in.Q}}}, nil, nil
	})
	handler := sdk.NewStreamableHTTPHandler(func(*http.Request) *sdk.Server { return remoteSrv }, &sdk.StreamableHTTPOptions{Stateless: true})
	httpMCP := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer acp-token" {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		handler.ServeHTTP(w, r)
	}))
	t.Cleanup(httpMCP.Close)

	// Put a broken global server named "fake" in mcp_config.json to verify that
	// a client-provided server with the same name overrides it cleanly.
	configDir, _ := os.UserConfigDir()
	globalCfg, _ := json.Marshal(map[string]any{"mcpServers": map[string]any{
		"fake": map[string]any{"command": "/nonexistent-binary-should-be-overridden"},
	}})
	if err := os.WriteFile(filepath.Join(configDir, "late", "mcp_config.json"), globalCfg, 0o600); err != nil {
		t.Fatal(err)
	}

	initResp, _ := c.request("initialize", map[string]any{"protocolVersion": 1}, nil)
	mcpCaps := initResp["result"].(map[string]any)["agentCapabilities"].(map[string]any)["mcpCapabilities"].(map[string]any)
	if mcpCaps["http"] != true || mcpCaps["sse"] != true {
		t.Fatalf("mcpCapabilities = %v, want http=true sse=true", mcpCaps)
	}

	// 1. Client supplies HTTP server named "fake" (overrides global broken "fake").
	resp, _ := c.request("session/new", map[string]any{
		"cwd": project,
		"mcpServers": []any{
			map[string]any{
				"type": "http",
				"name": "fake",
				"url":  httpMCP.URL,
				"headers": []any{
					map[string]any{"name": "Authorization", "value": "Bearer acp-token"},
				},
			},
		},
	}, nil)
	httpSessionID := resp["result"].(map[string]any)["sessionId"].(string)

	allow := func(req map[string]any) any {
		return map[string]any{"outcome": map[string]any{"outcome": "selected", "optionId": "allow"}}
	}
	_, updates := c.request("session/prompt", map[string]any{
		"sessionId": httpSessionID,
		"prompt":    []any{map[string]any{"type": "text", "text": "use lookup"}},
	}, allow)
	checkHTTP := func(updates []map[string]any) {
		t.Helper()
		for _, u := range updatesOfKind(updates, "tool_call_update") {
			if u["status"] == "completed" && strings.Contains(fmt.Sprint(u["content"]), "remote x") {
				return
			}
		}
		t.Fatalf("missing HTTP result in %v", updatesOfKind(updates, "tool_call_update"))
	}
	checkHTTP(updates)

	// 2. Second session supplies stdio server named "fake" using ACP [{name, value}] env format.
	resp, _ = c.request("session/new", map[string]any{
		"cwd": project,
		"mcpServers": []any{
			map[string]any{
				"name":    "fake",
				"command": exe,
				"args":    []any{},
				"env": []any{
					map[string]any{"name": "LATE_ACP_FAKE_MCP", "value": "1"},
				},
			},
		},
	}, nil)
	stdioSessionID := resp["result"].(map[string]any)["sessionId"].(string)

	_, updates = c.request("session/prompt", map[string]any{
		"sessionId": stdioSessionID,
		"prompt":    []any{map[string]any{"type": "text", "text": "use lookup"}},
	}, allow)
	var stdioOut string
	for _, u := range updatesOfKind(updates, "tool_call_update") {
		if u["status"] == "completed" {
			b, _ := json.Marshal(u["content"])
			stdioOut = string(b)
		}
	}
	if !strings.Contains(stdioOut, "found x") {
		t.Fatalf("stdio client MCP output = %q, want found x", stdioOut)
	}
	_, updates = c.request("session/prompt", map[string]any{
		"sessionId": httpSessionID, "prompt": []any{map[string]any{"type": "text", "text": "use lookup"}},
	}, allow)
	checkHTTP(updates)
	failLookup.Store(true)
	_, updates = c.request("session/prompt", map[string]any{"sessionId": httpSessionID, "prompt": []any{map[string]any{"type": "text", "text": "use lookup"}}}, allow)
	for _, u := range updatesOfKind(updates, "tool_call_update") {
		if u["status"] == "failed" && strings.Contains(fmt.Sprint(u["content"]), "remote x") {
			return
		}
	}
	t.Fatal("MCP error did not produce a failed tool update with its output")
}

type acpOutputFunc func([]byte)

func (f acpOutputFunc) Write(b []byte) (int, error) { f(b); return len(b), nil }

func TestACPCancelBeforeExecution(t *testing.T) {
	t.Chdir(t.TempDir())
	reg := common.NewToolRegistry()
	plan := tool.WriteImplementationPlanTool{}
	reg.Register(plan)
	s := &acpSession{turn: &acpTurn{}}
	in, send := io.Pipe()
	defer send.Close()
	s.conn = acp.NewConn(acpOutputFunc(func(b []byte) {
		var msg struct {
			ID     string
			Method string
			Params struct{ Update struct{ Status string } }
		}
		if err := json.Unmarshal(b, &msg); err != nil {
			t.Fatal(err)
		}
		if msg.Method == "session/request_permission" {
			fmt.Fprintf(send, `{"jsonrpc":"2.0","id":%q,"result":{"outcome":{"outcome":"selected","optionId":"allow"}}}`+"\n", msg.ID)
		} else if msg.Params.Update.Status == "in_progress" {
			s.cancel()
		}
	}))
	go func() { _ = s.conn.Serve(in, nil, nil) }()
	run := s.toolMiddleware(reg, func() {})(func(ctx context.Context, tc client.ToolCall) (string, error) {
		return plan.Execute(ctx, json.RawMessage(tc.Function.Arguments))
	})
	_, err := run(context.Background(), client.ToolCall{Function: client.FunctionCall{Name: plan.Name(), Arguments: `{"plan":"must not run"}`}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat("implementation_plan.md"); !os.IsNotExist(err) {
		t.Fatal("plan written after cancel")
	}
}

func TestACPProtocolBoundaries(t *testing.T) {
	c, project := startACPTest(t)
	for _, params := range []any{nil, map[string]any{"protocolVersion": 0}, map[string]any{"protocolVersion": 1, "clientCapabilities": "bad"}} {
		resp, _ := c.request("initialize", params, nil)
		if resp["error"] == nil {
			t.Errorf("accepted initialize %v", params)
		}
	}
	c.request("initialize", map[string]any{"protocolVersion": 1}, nil)
	resp, _ := c.request("session/new", map[string]any{"cwd": project}, nil)
	id := resp["result"].(map[string]any)["sessionId"]
	params := func(text string) map[string]any {
		return map[string]any{"sessionId": id, "prompt": []any{map[string]string{"type": "text", "text": text}}}
	}

	t.Run("immediate cancellation", func(t *testing.T) {
		c.nextID++
		request, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": c.nextID, "method": "session/prompt", "params": params("hello")})
		cancel, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "method": "session/cancel", "params": map[string]any{"sessionId": id}})
		if _, err := fmt.Fprintf(c.in, "%s\n%s\n", request, cancel); err != nil {
			t.Fatal(err)
		}
		reply, _ := c.receive(float64(c.nextID), nil)
		if stopReason(t, reply) != "cancelled" {
			t.Fatalf("lost immediate cancel: %v", reply)
		}
	})
	t.Run("nonzero exit", func(t *testing.T) {
		_, updates := c.request("session/prompt", params("fail command"), func(map[string]any) any {
			return map[string]any{"outcome": map[string]string{"outcome": "selected", "optionId": "allow"}}
		})
		for _, u := range updatesOfKind(updates, "tool_call_update") {
			if u["status"] == "failed" && strings.Contains(fmt.Sprint(u["content"]), "exit code 7") {
				return
			}
		}
		t.Fatalf("missing failed status: %v", updatesOfKind(updates, "tool_call_update"))
	})
}

func TestACPImageBoundaries(t *testing.T) {
	c, project := startACPTest(t)
	c.noVision.Store(true)
	c.request("initialize", map[string]int{"protocolVersion": 1}, nil)
	resp, _ := c.request("session/new", map[string]any{"cwd": project}, nil)
	id := resp["result"].(map[string]any)["sessionId"]
	image := map[string]string{"type": "image", "mimeType": "image/png", "data": tinyPNG}
	resp, msgs := c.request("session/prompt", map[string]any{"sessionId": id, "prompt": []any{image}}, nil)
	if stopReason(t, resp) != "end_turn" || agentText(msgs) != "Image placeholder." {
		t.Fatalf("image fallback: %v %q", resp, agentText(msgs))
	}
	resp, _ = c.request("session/prompt", map[string]any{"sessionId": id, "prompt": []any{image, map[string]string{"type": "audio"}}}, nil)
	leftovers, err := filepath.Glob(filepath.Join(os.TempDir(), "late-acp-*"))
	if resp["error"] == nil || err != nil || len(leftovers) > 0 {
		t.Fatalf("invalid second block: %v, leftovers %v, err %v", resp, leftovers, err)
	}
}

func TestACPSwitchedModelRecovery(t *testing.T) {
	c, project := startACPTest(t)
	c.request("initialize", map[string]int{"protocolVersion": 1}, nil)
	resp, _ := c.request("session/new", map[string]any{"cwd": project}, nil)
	id := resp["result"].(map[string]any)["sessionId"]
	c.down.Store(true)
	resp, _ = c.request("session/set_config_option", map[string]any{"sessionId": id, "configId": "model", "value": "big"}, nil)
	if resp["error"] != nil {
		t.Fatal(resp)
	}
	c.down.Store(false)
	_, msgs := c.request("session/prompt", map[string]any{"sessionId": id, "prompt": []any{map[string]string{"type": "image", "data": tinyPNG, "mimeType": "image/png"}}}, nil)
	if got := agentText(msgs); got != "I see an image." {
		t.Fatalf("recovered model: %q", got)
	}
}

func TestACPReasoningForOtherModel(t *testing.T) {
	s := acpSession{reasoning: map[string]appconfig.ACPReasoning{"other": {Levels: []string{"low"}}}, plannerModel: "current"}
	for _, o := range s.configOptions() {
		if o["id"] == "planner_effort" {
			t.Errorf("unsupported option: %v", o)
		}
	}
}

func TestACPUnicodeLimits(t *testing.T) {
	if title := acpSubagentTitle("coder", strings.Repeat("界", 30)); !utf8.ValidString(title) {
		t.Errorf("invalid UTF-8 title %q", title)
	}
	var buf strings.Builder
	s := acpSession{conn: acp.NewConn(&buf)}
	s.toolResult("session", "call", "completed", strings.Repeat("界", 3000))
	if strings.Contains(buf.String(), `\ufffd`) || strings.ContainsRune(buf.String(), utf8.RuneError) {
		t.Error("output cut inside a rune")
	}
}

func TestACPConfiguredRouting(t *testing.T) {
	requests := make(chan string, 8)
	c, dir := startACPWithReasoning(t, requests)
	configDir, err := os.UserConfigDir()
	if err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(configDir, "late", "config.json")
	config := fmt.Sprintf(`{"models":[{"id":"planner","model":"configured","url":%q},{"id":"worker","model":"routed","url":%q}],"agent_models":{"orchestrator":"planner","coder":"worker"}}`, os.Getenv("OPENAI_BASE_URL"), os.Getenv("OPENAI_BASE_URL"))
	if err := os.WriteFile(file, []byte(config), 0600); err != nil {
		t.Fatal(err)
	}
	c.request("initialize", map[string]int{"protocolVersion": 1}, nil)
	resp, _ := c.request("session/new", map[string]string{"cwd": dir}, nil)
	id := resp["result"].(map[string]any)["sessionId"]
	resp, _ = c.request("session/prompt", map[string]any{"sessionId": id, "prompt": []any{map[string]string{"type": "text", "text": "delegate"}}}, func(map[string]any) any {
		return map[string]any{"outcome": map[string]string{"outcome": "selected", "optionId": "reject"}}
	})
	if stopReason(t, resp) != "end_turn" || len(requests) != 4 {
		t.Fatalf("routing: %v, %d requests", resp, len(requests))
	}
	for _, want := range []string{"configured::", "routed::", "routed::", "configured::"} {
		if got := <-requests; got != want {
			t.Fatalf("request = %q, want %q", got, want)
		}
	}
}

func TestACPMCPTransports(t *testing.T) {
	for _, tc := range []struct{ kind, want string }{{"http", "streamable-http"}, {"streamable-http", "streamable-http"}, {"SSE", "sse"}} {
		t.Run(tc.kind, func(t *testing.T) {
			servers := parseACPMCPServers([]json.RawMessage{
				json.RawMessage(fmt.Sprintf(`{"name":"test","type":%q,"url":"https://example.invalid","headers":{"Example":"value"}}`, tc.kind)),
				json.RawMessage(fmt.Sprintf(`{"name":"bad","type":%q,"url":"https://example.invalid","headers":123}`, tc.kind)),
			})
			srv := servers["test"]
			if len(servers) != 1 || srv.TransportType != tc.want || srv.Headers["Example"] != "value" || !srv.SkipEnvExpand {
				t.Errorf("servers: %#v", servers)
			}
		})
	}
}

func TestACPReasoning(t *testing.T) {
	requests := make(chan string, 32)
	c, project := startACPWithReasoning(t, requests)
	c.request("initialize", map[string]any{"protocolVersion": 1}, nil)
	open := func() string {
		reply, _ := c.request("session/new", map[string]any{"cwd": project}, nil)
		return reply["result"].(map[string]any)["sessionId"].(string)
	}
	id := open()
	set := func(key, value string, valid bool) {
		t.Helper()
		reply, _ := c.request("session/set_config_option", map[string]any{"sessionId": id, "configId": key, "value": value}, nil)
		if (reply["error"] == nil) != valid {
			t.Fatalf("%s=%s: %v", key, value, reply)
		}
	}
	prompt := func(text string, want ...string) {
		t.Helper()
		reply, _ := c.request("session/prompt", map[string]any{"sessionId": id, "prompt": []any{map[string]any{"type": "text", "text": text}}}, func(map[string]any) any {
			return map[string]any{"outcome": map[string]any{"outcome": "selected", "optionId": "reject"}}
		})
		if stopReason(t, reply) != "end_turn" || len(requests) != len(want) {
			t.Fatalf("%d requests, want %v: %v", len(requests), want, reply)
		}
		for _, expected := range want {
			if got := <-requests; got != expected {
				t.Fatalf("got %s, want %s", got, expected)
			}
		}
	}
	set("planner_effort", "low", true)
	set("planner_effort", "medium", false)
	set(workerEffortID("fake"), "off", true)
	_, updates := c.request("session/prompt", map[string]any{"sessionId": id, "prompt": []any{map[string]any{"type": "text", "text": "/model"}}}, nil)
	if got := agentText(updates); !strings.Contains(got, "Planner reasoning: Low") || !strings.Contains(got, "Worker reasoning · fake: Off") {
		t.Fatalf("/model: %s", got)
	}
	const low = `fake::{"reasoning_effort":"low"}`
	const off = `fake::{"enable_thinking":false}`
	prompt("delegate", low, off, off, low)
	set(workerEffortID("big"), "high", true)
	set("worker_model", "big", true)
	prompt("delegate", low, "fake-big:high:", "fake-big:high:", low)
	set("model", "big", true)
	prompt("which model", "fake-big::")
	set("planner_effort", "medium", true)
	prompt("which model", "fake-big:medium:")
	set("planner_effort", "default", true)
	prompt("which model", "fake-big::")
	id = open()
	prompt("delegate", "fake::", "fake::", "fake::", "fake::")
}

func TestACPAdvertisesSkills(t *testing.T) {
	c, project := startACPTest(t)
	configDir, err := os.UserConfigDir()
	if err != nil {
		t.Fatal(err)
	}
	writeSkill := func(parent, name, desc string) {
		t.Helper()
		dir := filepath.Join(parent, name)
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		body := fmt.Sprintf("---\nname: %s\ndescription: %s\n---\nInstructions for %s.\n", name, desc, name)
		if err := os.WriteFile(filepath.Join(dir, "SKILL.md"), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	writeSkill(filepath.Join(configDir, "late", "skills"), "user-skill", "Global user skill")
	writeSkill(filepath.Join(project, ".agents", "skills"), "nightly-alignment", "Align fork to nightly")
	writeSkill(filepath.Join(project, ".late", "skills"), "late-only", "Disabled in ACP safe mode")

	c.request("initialize", map[string]any{"protocolVersion": 1}, nil)
	resp, _ := c.request("session/new", map[string]any{"cwd": project, "mcpServers": []any{}}, nil)
	sessionID := resp["result"].(map[string]any)["sessionId"].(string)

	_, updates := c.request("session/prompt", map[string]any{
		"sessionId": sessionID,
		"prompt":    []any{map[string]any{"type": "text", "text": "/help"}},
	}, nil)
	cmds := updatesOfKind(updates, "available_commands_update")
	if len(cmds) != 1 {
		t.Fatalf("available_commands_update count = %d, want 1", len(cmds))
	}
	byName := map[string]string{}
	for _, raw := range cmds[0]["availableCommands"].([]any) {
		entry := raw.(map[string]any)
		byName[entry["name"].(string)] = entry["description"].(string)
	}
	if byName["$user-skill"] != "Global user skill" {
		t.Fatalf("$user-skill = %q, want %q (all: %v)", byName["$user-skill"], "Global user skill", byName)
	}
	if byName["$nightly-alignment"] != "Align fork to nightly" {
		t.Fatalf("$nightly-alignment = %q, want %q (all: %v)", byName["$nightly-alignment"], "Align fork to nightly", byName)
	}
	if _, leaked := byName["$late-only"]; leaked {
		t.Fatalf(".late/skills must stay disabled in ACP safe mode (all: %v)", byName)
	}
}

// open starts a session in project and returns its ID.
func (c *acpTestClient) open(project string, servers ...any) string {
	c.t.Helper()
	c.request("initialize", map[string]any{"protocolVersion": 1}, nil)
	resp, _ := c.request("session/new", map[string]any{"cwd": project, "mcpServers": append([]any{}, servers...)}, nil)
	result, ok := resp["result"].(map[string]any)
	if !ok {
		c.t.Fatalf("session/new failed: %v", resp["error"])
	}
	return result["sessionId"].(string)
}

func acpTextPrompt(sessionID, text string) map[string]any {
	return map[string]any{"sessionId": sessionID, "prompt": []any{map[string]any{"type": "text", "text": text}}}
}

func acpAnswer(optionID string) func(map[string]any) any {
	return func(map[string]any) any {
		return map[string]any{"outcome": map[string]any{"outcome": "selected", "optionId": optionID}}
	}
}

func TestACPPromptText(t *testing.T) {
	text := "body"
	block := func(kind, uri string, content *string) acpContentBlock {
		b := acpContentBlock{Type: kind, URI: uri}
		if kind == "resource" {
			b.Resource = &struct {
				URI  string  `json:"uri"`
				Text *string `json:"text"`
			}{uri, content}
		}
		return b
	}
	for _, tc := range []struct {
		name    string
		blocks  []acpContentBlock
		want    string
		wantErr string
	}{
		{name: "file link", blocks: []acpContentBlock{block("resource_link", "file:///a/b%20c.go", nil)}, want: "\nReferenced file: /a/b c.go\n"},
		{name: "web link", blocks: []acpContentBlock{block("resource_link", "https://example.invalid/x", nil)}, want: "\nReferenced file: https://example.invalid/x\n"},
		{name: "text resource", blocks: []acpContentBlock{{Type: "text", Text: "see"}, block("resource", "file:///a.go", &text)}, want: "see\nFilename: /a.go\nContent: ```\nbody\n```\n"},
		{name: "binary resource", blocks: []acpContentBlock{block("resource", "file:///a.bin", nil)}, wantErr: "only text resources"},
		{name: "missing resource", blocks: []acpContentBlock{{Type: "resource"}}, wantErr: "only text resources"},
		{name: "audio", blocks: []acpContentBlock{{Type: "audio"}}, wantErr: "does not accept audio"},
		{name: "blank", blocks: []acpContentBlock{{Type: "text", Text: " \n"}}, wantErr: "prompt is empty"},
		{name: "no blocks", wantErr: "prompt is empty"},
		{name: "not base64", blocks: []acpContentBlock{{Type: "image", Data: "%%"}}, wantErr: "not valid base64"},
		{name: "not an image", blocks: []acpContentBlock{{Type: "image", Data: "aGVsbG8="}}, wantErr: "not an image"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, images, err := acpPromptText(tc.blocks)
			if tc.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("err = %v, want %q", err, tc.wantErr)
				}
				return
			}
			if err != nil || got != tc.want || len(images) != 0 {
				t.Fatalf("got %q, %v, %v", got, images, err)
			}
		})
	}
}

// TestACPApprovals pins which tool calls ask the client before they run.
func TestACPApprovals(t *testing.T) {
	startACPTest(t)
	if err := tool.SaveAllowedCommand("touch saved.txt", false); err != nil {
		t.Fatal(err)
	}
	srv := sdk.NewServer(&sdk.Implementation{Name: "a", Version: "1"}, nil)
	sdk.AddTool(srv, &sdk.Tool{Name: "b"}, func(context.Context, *sdk.CallToolRequest, struct{}) (*sdk.CallToolResult, any, error) {
		return &sdk.CallToolResult{}, nil, nil
	})
	ts := httptest.NewServer(sdk.NewStreamableHTTPHandler(func(*http.Request) *sdk.Server { return srv }, &sdk.StreamableHTTPOptions{Stateless: true}))
	t.Cleanup(ts.Close)
	remote := mcp.NewClient()
	t.Cleanup(func() { _ = remote.Close() })
	if err := remote.ConnectFromConfig(t.Context(), &mcp.MCPConfig{McpServers: map[string]mcp.MCPServer{"a": {URL: ts.URL, TransportType: "streamable-http"}}}); err != nil {
		t.Fatal(err)
	}
	reg := common.NewToolRegistry()
	for _, tl := range []common.Tool{
		tool.NewReadFileTool(), tool.WriteFileTool{}, tool.WriteImplementationPlanTool{}, &tool.ShellTool{},
		remote.GetTool("a__b"),
	} {
		reg.Register(tl)
	}
	for _, tc := range []struct {
		name, tool, args string
		options          string // optionIds offered; empty when the call must not ask
		blocked          bool
	}{
		{name: "read", tool: "read_file", args: `{"path":"a.txt"}`},
		{name: "edit inside the project", tool: "write_file", args: `{"path":"a.txt","content":"x"}`, options: "allow,reject"},
		{name: "plan", tool: "write_implementation_plan", args: `{"plan":"x"}`, options: "allow,reject"},
		{name: "harmless command", tool: "bash", args: `{"command":"ls"}`},
		{name: "command", tool: "bash", args: `{"command":"touch new.txt"}`, options: "allow,reject"},
		{name: "command on Late's saved allowlist", tool: "bash", args: `{"command":"touch saved.txt"}`, options: "allow,reject"},
		{name: "blocked command", tool: "bash", args: `{"command":"cd /tmp && touch x"}`, blocked: true},
		{name: "MCP call", tool: "a__b", args: `{}`, options: "allow,always,reject"},
		{name: "unknown tool", tool: "missing", args: `{}`},
	} {
		for _, answer := range []string{"allow", "reject", "always"} {
			t.Run(tc.name+"/"+answer, func(t *testing.T) {
				if runtime.GOOS == "windows" && tc.tool == "bash" {
					t.Skip("POSIX commands")
				}
				in, send := io.Pipe()
				defer send.Close()
				var asked string
				s := &acpSession{id: "s", turn: &acpTurn{}, alwaysAllowed: map[string]bool{}}
				s.conn = acp.NewConn(acpOutputFunc(func(b []byte) {
					var msg struct {
						ID     string
						Method string
						Params struct{ Options []struct{ OptionID string } }
					}
					if json.Unmarshal(b, &msg) != nil || msg.Method != "session/request_permission" {
						return
					}
					var ids []string
					for _, o := range msg.Params.Options {
						ids = append(ids, o.OptionID)
					}
					asked = strings.Join(ids, ",")
					go fmt.Fprintf(send, `{"jsonrpc":"2.0","id":%q,"result":{"outcome":{"outcome":"selected","optionId":%q}}}`+"\n", msg.ID, answer)
				}))
				go func() { _ = s.conn.Serve(in, nil, nil) }()
				ran, approved := 0, false
				run := s.toolMiddleware(reg, func() {})(func(ctx context.Context, _ client.ToolCall) (string, error) {
					ran++
					approved, _ = ctx.Value(common.ToolApprovalKey).(bool)
					return "ok", nil
				})
				call := client.ToolCall{ID: "1", Function: client.FunctionCall{Name: tc.tool, Arguments: tc.args}}
				_, err := run(t.Context(), call)
				if asked != tc.options {
					t.Errorf("offered %q, want %q", asked, tc.options)
				}
				if (err != nil) != tc.blocked {
					t.Errorf("err = %v, blocked = %t", err, tc.blocked)
				}
				offered := answer != "reject" && strings.Contains(tc.options, answer)
				if want := !tc.blocked && (tc.options == "" || offered); (ran == 1) != want {
					t.Errorf("ran = %d, want run %t", ran, want)
				}
				if approved != offered {
					t.Errorf("approval flag = %t, want %t", approved, offered)
				}
				if answer == "always" && offered {
					asked = ""
					if _, err := run(t.Context(), call); err != nil || asked != "" || ran != 2 {
						t.Errorf("second call: err %v, asked %q, ran %d", err, asked, ran)
					}
				}
			})
		}
	}
}

// writeACPConfig replaces the config that startACPTest wrote.
func writeACPConfig(t *testing.T, config map[string]any) {
	t.Helper()
	dir, err := os.UserConfigDir()
	if err != nil {
		t.Fatal(err)
	}
	data, err := json.Marshal(config)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "late", "config.json"), data, 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestACPCancelWhileWorkerStarts(t *testing.T) {
	c, project := startACPTest(t)
	probing := make(chan struct{}, 1)
	var requests atomic.Int32
	worker := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet {
			select {
			case probing <- struct{}{}:
			default:
			}
			<-r.Context().Done()
			return
		}
		requests.Add(1)
	}))
	t.Cleanup(worker.Close)
	writeACPConfig(t, map[string]any{
		"models":       []any{map[string]any{"id": "w", "url": worker.URL, "key": "k", "model": "worker"}},
		"agent_models": map[string]any{"coder": "w"},
	})
	id := c.open(project)
	c.send(map[string]any{"id": 100, "method": "session/prompt", "params": acpTextPrompt(id, "delegate")})
	select {
	case <-probing:
	case <-time.After(5 * time.Second):
		t.Fatal("worker did not start")
	}
	c.send(map[string]any{"method": "session/cancel", "params": map[string]any{"sessionId": id}})
	resp, _ := c.receive(100, nil)
	if got := stopReason(t, resp); got != "cancelled" || requests.Load() != 0 {
		t.Fatalf("stopReason = %s, worker sent %d model requests after cancel", got, requests.Load())
	}
}

func TestACPSSEServer(t *testing.T) {
	c, project := startACPTest(t)
	remote := sdk.NewServer(&sdk.Implementation{Name: "remote", Version: "1"}, nil)
	sdk.AddTool(remote, &sdk.Tool{Name: "lookup"}, func(context.Context, *sdk.CallToolRequest, map[string]any) (*sdk.CallToolResult, any, error) {
		return &sdk.CallToolResult{Content: []sdk.Content{&sdk.TextContent{Text: "over sse"}}}, nil, nil
	})
	ts := httptest.NewServer(sdk.NewSSEHandler(func(*http.Request) *sdk.Server { return remote }, nil))
	t.Cleanup(ts.CloseClientConnections)
	id := c.open(project, map[string]any{"type": "sse", "name": "fake", "url": ts.URL})
	_, updates := c.request("session/prompt", acpTextPrompt(id, "use lookup"), acpAnswer("allow"))
	for _, u := range updatesOfKind(updates, "tool_call_update") {
		if u["status"] == "completed" && strings.Contains(fmt.Sprint(u["content"]), "over sse") {
			return
		}
	}
	t.Fatalf("no result from the SSE server: %v", updatesOfKind(updates, "tool_call_update"))
}

// A client may send settings and prompts without waiting for each reply. They
// must apply in the order they were sent, even if the model server is slow.
func TestACPSettingsApplyInOrder(t *testing.T) {
	for _, tc := range []struct {
		name     string
		settings [][2]string
		want     string
	}{
		{"last model wins", [][2]string{{"model", "slow"}, {"model", "default"}}, "Planner model: fake (default)"},
		{"effort follows its model", [][2]string{{"model", "slow"}, {"planner_effort", "high"}}, "Planner reasoning: High"},
		{"prompt uses the new model", [][2]string{{"model", "slow"}}, "Planner model: slow"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, project := startACPTest(t)
			release := make(chan struct{})
			slow := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				<-release
				http.NotFound(w, r)
			}))
			t.Cleanup(slow.Close)
			t.Cleanup(func() { close(release) })
			writeACPConfig(t, map[string]any{
				"models":        []any{map[string]any{"id": "slow", "url": slow.URL, "key": "k", "model": "slow-model"}},
				"acp_reasoning": map[string]any{"slow": map[string]any{"levels": []string{"high"}}},
			})
			id := c.open(project)
			var lines strings.Builder
			for i, setting := range tc.settings {
				line, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 100 + i, "method": "session/set_config_option",
					"params": map[string]any{"sessionId": id, "configId": setting[0], "value": setting[1]}})
				fmt.Fprintf(&lines, "%s\n", line)
			}
			line, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 200, "method": "session/prompt", "params": acpTextPrompt(id, "/model")})
			if _, err := fmt.Fprintf(c.in, "%s%s\n", lines.String(), line); err != nil {
				t.Fatal(err)
			}
			_, msgs := c.receive(200, nil)
			for _, msg := range msgs {
				if msg["error"] != nil {
					t.Errorf("setting rejected: %v", msg["error"])
				}
			}
			var text strings.Builder
			for _, u := range updatesOfKind(msgs, "agent_message_chunk") {
				text.WriteString(u["content"].(map[string]any)["text"].(string))
			}
			if !strings.Contains(text.String(), tc.want) {
				t.Errorf("/model replied %q, want %q", text.String(), tc.want)
			}
		})
	}
}

func TestACPRejectedImage(t *testing.T) {
	c, project := startACPTest(t)
	model := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet {
			fmt.Fprint(w, `{"default_generation_settings":{"n_ctx":32768},"modalities":{"vision":true}}`)
			return
		}
		http.Error(w, `{"error":{"message":"image input is not supported"}}`, http.StatusInternalServerError)
	}))
	t.Cleanup(model.Close)
	t.Setenv("OPENAI_BASE_URL", model.URL)
	id := c.open(project)
	resp, _ := c.request("session/prompt", map[string]any{"sessionId": id, "prompt": []any{
		map[string]string{"type": "image", "data": tinyPNG, "mimeType": "image/png"},
	}}, nil)
	rpcErr, _ := resp["error"].(map[string]any)
	if rpcErr == nil || rpcErr["message"] != "model does not support images" {
		t.Fatalf("response = %v", resp)
	}
}

func TestACPArguments(t *testing.T) {
	for _, tc := range []struct {
		arg  string
		code int
	}{{"-h", 0}, {"--help", 0}, {"extra", 2}, {"--unknown", 2}} {
		if got := runACP([]string{tc.arg}, nil, nil); got != tc.code {
			t.Errorf("late acp %s: exit %d, want %d", tc.arg, got, tc.code)
		}
	}
	var help strings.Builder
	writeHelp(&help, newHelpTestFlagSet(t))
	if !strings.Contains(help.String(), "  late acp\n") {
		t.Error("late acp is missing from the help")
	}
}

// writeACPPlugin installs a plugin whose scripts are POSIX shell snippets.
func writeACPPlugin(t *testing.T, dir, name string, late map[string]any, scripts map[string]string) {
	t.Helper()
	dir = filepath.Join(dir, name)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	manifest, err := json.Marshal(map[string]any{"name": name, "version": "1.0.0", "late": late})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "package.json"), manifest, 0o600); err != nil {
		t.Fatal(err)
	}
	for file, body := range scripts {
		if err := os.WriteFile(filepath.Join(dir, file), []byte("#!/bin/sh\n"+body+"\n"), 0o700); err != nil {
			t.Fatal(err)
		}
	}
}

func TestACPPlugins(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX hook scripts")
	}
	c, project := startACPTest(t)
	pluginsDir, err := common.LatePluginsDir()
	if err != nil {
		t.Fatal(err)
	}
	log := filepath.Join(t.TempDir(), "log")
	projectPlugins := filepath.Join(project, common.LateProjectPluginsDir())
	for _, dir := range []string{filepath.Join(pluginsDir, "fake"), filepath.Join(projectPlugins, "local")} {
		dir = filepath.Join(dir, "skills", "hello")
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "SKILL.md"), []byte("---\nname: hello\ndescription: Say hello\n---\nHello.\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	writeACPPlugin(t, pluginsDir, "fake", map[string]any{
		"skills":   []string{"skills"},
		"commands": []any{map[string]string{"name": "/greet", "handler": "greet.sh"}, map[string]string{"name": "/help", "handler": "greet.sh"}, map[string]string{"name": "/broken", "handler": "broken.sh"}},
		"tools":    []any{map[string]any{"name": "lookup", "description": "Look up", "script": "lookup.sh", "parameters": map[string]any{"type": "object"}}},
		"hooks": map[string]any{
			"onSessionStart": []string{"start.sh"}, "onMessageSend": []string{"message.sh"},
			"onToolCall": []string{"call.sh"}, "onToolResult": []string{"result.sh"},
		},
	}, map[string]string{
		"start.sh":   "echo global >> " + log,
		"greet.sh":   `echo "hi $(cat)"`,
		"broken.sh":  "exit 3",
		"lookup.sh":  "echo from the plugin",
		"message.sh": `in=$(cat); case "$in" in *ALIAS*) echo which model;; esac`,
		"call.sh": `in=$(cat); echo "$in" >> ` + log + `
case "$in" in
*write_file*) echo blocked;;
*marker.txt*) echo '{"command":"touch changed.txt"}';;
esac`,
		"result.sh": `case "$(cat)" in *"from the plugin"*) echo '"redacted"';; esac`,
	})
	writeACPPlugin(t, projectPlugins, "local",
		map[string]any{"skills": []string{"skills"}, "hooks": map[string]any{"onSessionStart": []string{"start.sh"}}},
		map[string]string{"start.sh": "echo local >> " + log})
	// A trusted run in the terminal links the project plugin's skill into the
	// global skills directory.
	loadPlugins(projectPlugins)

	id := c.open(project)
	if got, _ := os.ReadFile(log); string(got) != "global\n" {
		t.Fatalf("session start hooks: %q, want only the global one", got)
	}

	t.Run("commands", func(t *testing.T) {
		_, updates := c.request("session/prompt", acpTextPrompt(id, "/greet a b"), nil)
		if got := agentText(updates); got != `hi ["a","b"]` {
			t.Errorf("/greet = %q", got)
		}
		var names []string
		for _, raw := range updatesOfKind(updates, "available_commands_update")[0]["availableCommands"].([]any) {
			names = append(names, raw.(map[string]any)["name"].(string))
		}
		if got := strings.Join(names, " "); got != "help model subagents todos broken greet $fake:hello" {
			t.Errorf("advertised %q", got)
		}
		_, updates = c.request("session/prompt", acpTextPrompt(id, "/help"), nil)
		if got := agentText(updates); !strings.Contains(got, "Late plans") {
			t.Errorf("a plugin replaced /help: %q", got)
		}
		_, updates = c.request("session/prompt", acpTextPrompt(id, "/broken"), nil)
		if got := agentText(updates); !strings.Contains(got, "failed") {
			t.Errorf("/broken = %q", got)
		}
	})
	t.Run("message hook", func(t *testing.T) {
		_, updates := c.request("session/prompt", acpTextPrompt(id, "ALIAS"), nil)
		if got := agentText(updates); got != "model=fake" {
			t.Errorf("reply = %q", got)
		}
	})
	t.Run("client approves the changed arguments", func(t *testing.T) {
		var asked string
		c.request("session/prompt", acpTextPrompt(id, "touch"), func(msg map[string]any) any {
			asked = fmt.Sprint(msg["params"].(map[string]any)["toolCall"].(map[string]any)["rawInput"])
			return acpAnswer("allow")(msg)
		})
		if !strings.Contains(asked, "changed.txt") || strings.Contains(asked, "marker.txt") {
			t.Errorf("asked about %q", asked)
		}
		if _, err := os.Stat("changed.txt"); err != nil {
			t.Error(err)
		}
		if _, err := os.Stat("marker.txt"); err == nil {
			t.Error("the original command ran")
		}
	})
	t.Run("inline tool and result hook", func(t *testing.T) {
		asked := false
		_, updates := c.request("session/prompt", acpTextPrompt(id, "use lookup"), func(msg map[string]any) any {
			asked = true
			return acpAnswer("allow")(msg)
		})
		if out := fmt.Sprint(updatesOfKind(updates, "tool_call_update")); !asked || !strings.Contains(out, "redacted") || strings.Contains(out, "from the plugin") {
			t.Errorf("asked = %t, updates = %s", asked, out)
		}
	})
	t.Run("block in a worker", func(t *testing.T) {
		_, updates := c.request("session/prompt", acpTextPrompt(id, "delegate"), func(msg map[string]any) any {
			t.Errorf("asked about a blocked call: %v", msg)
			return acpAnswer("allow")(msg)
		})
		if _, err := os.Stat("worker.txt"); err == nil {
			t.Error("the blocked edit ran")
		}
		if out := fmt.Sprint(updatesOfKind(updates, "tool_call_update")); !strings.Contains(out, `blocked by plugin "fake"`) {
			t.Errorf("the client does not see the block: %s", out)
		}
		if got, _ := os.ReadFile(log); !strings.Contains(string(got), `"tool":"write_file"`) || !strings.Contains(string(got), `"requires_approval":true`) {
			t.Errorf("hook payloads: %s", got)
		}
	})
}

func TestACPPluginMCPServers(t *testing.T) {
	startACPTest(t)
	serve := func(toolName string) string {
		srv := sdk.NewServer(&sdk.Implementation{Name: "remote", Version: "1"}, nil)
		sdk.AddTool(srv, &sdk.Tool{Name: toolName}, func(context.Context, *sdk.CallToolRequest, map[string]any) (*sdk.CallToolResult, any, error) {
			return &sdk.CallToolResult{}, nil, nil
		})
		ts := httptest.NewServer(sdk.NewStreamableHTTPHandler(func(*http.Request) *sdk.Server { return srv }, &sdk.StreamableHTTPOptions{Stateless: true}))
		t.Cleanup(ts.Close)
		t.Cleanup(ts.CloseClientConnections)
		return ts.URL
	}
	pluginsDir, err := common.LatePluginsDir()
	if err != nil {
		t.Fatal(err)
	}
	remote := func(url string) map[string]string {
		return map[string]string{"url": url, "transportType": "streamable-http"}
	}
	writeACPPlugin(t, pluginsDir, "p", map[string]any{"mcp": map[string]any{"servers": map[string]any{
		"own": remote(serve("one")),
	}}}, nil)
	c := mcp.NewClient()
	connectACPMCP(t.Context(), c, loadPlugins(""), map[string]mcp.MCPServer{"shared": {URL: serve("client"), TransportType: "streamable-http"}})
	t.Cleanup(func() { _ = c.Close() })
	var names []string
	for _, tl := range c.GetTools() {
		names = append(names, tl.Name())
	}
	if got := strings.Join(names, " "); got != "p_own__one shared__client" {
		t.Errorf("tools = %q", got)
	}
}

func TestACPToolListChanges(t *testing.T) {
	c, project := startACPTest(t)
	remote := sdk.NewServer(&sdk.Implementation{Name: "remote", Version: "1"}, &sdk.ServerOptions{HasTools: true})
	ts := httptest.NewServer(sdk.NewSSEHandler(func(*http.Request) *sdk.Server { return remote }, nil))
	t.Cleanup(ts.CloseClientConnections)
	id := c.open(project, map[string]any{"type": "sse", "name": "fake", "url": ts.URL})
	// The tool result is only in the update when the tool exists.
	waitFor := func(want bool) {
		t.Helper()
		for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(20 * time.Millisecond) {
			_, updates := c.request("session/prompt", acpTextPrompt(id, "use lookup"), acpAnswer("allow"))
			if got := strings.Contains(fmt.Sprint(updatesOfKind(updates, "tool_call_update")), "new tool"); got == want {
				return
			}
			if time.Now().After(deadline) {
				t.Fatalf("tool offered = %t, want %t", !want, want)
			}
		}
	}
	waitFor(false)
	sdk.AddTool(remote, &sdk.Tool{Name: "lookup"}, func(context.Context, *sdk.CallToolRequest, map[string]any) (*sdk.CallToolResult, any, error) {
		return &sdk.CallToolResult{Content: []sdk.Content{&sdk.TextContent{Text: "new tool"}}}, nil, nil
	})
	waitFor(true)
	remote.RemoveTools("lookup")
	waitFor(false)
}

func TestACPEnableImages(t *testing.T) {
	c, project := startACPWithReasoning(t, nil, func(s *acpServer) { s.enableImages = true })
	c.noVision.Store(true)
	id := c.open(project)
	image := map[string]any{"sessionId": id, "prompt": []any{map[string]string{"type": "image", "data": tinyPNG, "mimeType": "image/png"}}}
	for _, model := range []string{"default", "big"} {
		c.request("session/set_config_option", map[string]any{"sessionId": id, "configId": "model", "value": model}, nil)
		if _, updates := c.request("session/prompt", image, nil); agentText(updates) != "I see an image." {
			t.Errorf("%s: %q", model, agentText(updates))
		}
	}
}

func TestACPWorkerOutcome(t *testing.T) {
	for _, tc := range []struct {
		name            string
		err             error
		stopped         bool
		status, summary string
	}{
		{"completed", nil, false, "completed", "result"},
		{"failed", errors.New("boom"), false, "failed", "boom"},
		{"stopped", nil, true, "failed", "result"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var out strings.Builder
			s := acpSession{id: "s", conn: acp.NewConn(&out), subagentSessions: true}
			s.subagentFinished("w", "coder", "goal", "m", "result", tc.err, tc.stopped)
			var msg struct {
				Params struct {
					Update struct {
						Status string
						Meta   map[string]struct {
							Success bool
							Summary string
						} `json:"_meta"`
					}
				}
			}
			if err := json.Unmarshal([]byte(out.String()), &msg); err != nil {
				t.Fatal(err)
			}
			u := msg.Params.Update
			done := u.Meta[acpSubagentCompletedKey]
			if u.Status != tc.status || done.Success != (tc.status == "completed") || done.Summary != tc.summary {
				t.Errorf("update = %+v", u)
			}
		})
	}
}
