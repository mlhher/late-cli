package session

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"late/internal/client"
)

// TestStartStream_SanitizesInterruptedToolRun drives StartStream end-to-end
// against a fake OpenAI-compatible server (the client.Config{BaseURL} approach
// used by the client package's own stream tests) and asserts that a history
// interrupted mid-tool-run is repaired in the outgoing request messages while
// s.History itself is left untouched.
func TestStartStream_SanitizesInterruptedToolRun(t *testing.T) {
	// requestBodies carries the raw JSON body of each /chat/completions
	// request the fake server receives.
	server, requestBodies := startStreamTestServer(t, 1)

	history := []client.ChatMessage{
		{Role: "user", Content: client.TextContent("run the tools")},
		{Role: "assistant", ToolCalls: []client.ToolCall{
			{ID: "call_1", Type: "function", Function: client.FunctionCall{Name: "read_file", Arguments: "{}"}},
			{ID: "call_2", Type: "function", Function: client.FunctionCall{Name: "list_dir", Arguments: "{}"}},
		}},
		{Role: "tool", ToolCallID: "call_1", Content: client.TextContent("first result")},
	}
	// Deep snapshot of the saved history, to prove StartStream does not
	// mutate it (the sanitizer must only repair the request copy).
	snapshot, err := json.Marshal(history)
	if err != nil {
		t.Fatalf("marshal history snapshot: %v", err)
	}

	c := client.NewClient(client.Config{BaseURL: server.URL, Model: "test-model"})
	s := New(c, "", history, "", false)

	payload := streamImgTestStreamRequest(t, s, requestBodies)

	// Expect: user, assistant(2 tool_calls), tool(call_1), tool(call_2 placeholder).
	if len(payload.Messages) != 4 {
		t.Fatalf("outgoing messages = %d, want 4:\n%s", len(payload.Messages), payload.raw)
	}
	if got := payload.Messages[1].Role; got != "assistant" || len(payload.Messages[1].ToolCalls) != 2 {
		t.Fatalf("outgoing messages[1] = role %q with %d tool_calls, want assistant with 2",
			got, len(payload.Messages[1].ToolCalls))
	}
	wantIDs := [2]string{"call_1", "call_2"}
	for i, wantID := range wantIDs {
		m := payload.Messages[2+i]
		if m.Role != "tool" {
			t.Fatalf("outgoing messages[%d].Role = %q, want %q", 2+i, m.Role, "tool")
		}
		if m.ToolCallID != wantID {
			t.Fatalf("outgoing messages[%d].ToolCallID = %q, want %q", 2+i, m.ToolCallID, wantID)
		}
	}
	if got := payload.Messages[3].Content.String(); got != interruptedToolResultText {
		t.Fatalf("synthesized tool result content = %q, want %q", got, interruptedToolResultText)
	}

	// The saved history must remain untouched.
	after, err := json.Marshal(s.History)
	if err != nil {
		t.Fatalf("marshal history after StartStream: %v", err)
	}
	if !bytes.Equal(snapshot, after) {
		t.Fatalf("s.History was mutated by StartStream:\nbefore: %s\nafter:  %s", snapshot, after)
	}
	if len(s.History) != 3 {
		t.Fatalf("len(s.History) = %d, want 3 (no synthesized tool result persisted)", len(s.History))
	}
}

func TestSessionSystemPromptSkipsDeferredMCPIndexWhenToolsDisabled(t *testing.T) {
	c := client.NewClient(client.Config{BaseURL: "http://example.invalid", Model: "test"})

	noTools := New(c, "", nil, "Base prompt", false)
	noTools.SetDeferredMCPPrompt("## Deferred MCP Tools\n- notes")
	if got := noTools.SystemPrompt(); got != "Base prompt" {
		t.Fatalf("useTools=false SystemPrompt() = %q, want %q", got, "Base prompt")
	}

	withTools := New(c, "", nil, "Base prompt", true)
	withTools.SetDeferredMCPPrompt("## Deferred MCP Tools\n- notes")
	if got := withTools.SystemPrompt(); got != "Base prompt\n\n## Deferred MCP Tools\n- notes" {
		t.Fatalf("useTools=true SystemPrompt() = %q", got)
	}
}

// TestStartStream_ImageRefsResolveDeterministicallyAcrossTurns drives
// StartStream twice against a fake OpenAI-compatible server, with a history
// that carries a late_image_ref in a tool result, and asserts the cache-prefix
// property: the second turn's outgoing messages extend the first turn's array
// element-for-element instead of rewriting it. It also checks that the ref is
// resolved into a user-message image_url data part (never left in the tool
// message) and that the two StartStream calls leave s.History untouched.
func TestStartStream_ImageRefsResolveDeterministicallyAcrossTurns(t *testing.T) {
	server, requestBodies := startStreamTestServer(t, 2)

	c := client.NewClient(client.Config{BaseURL: server.URL, Model: "test-model"})

	// A real history path so the session has an images directory.
	historyPath := filepath.Join(t.TempDir(), "session-img.json")
	sess := New(c, historyPath, []client.ChatMessage{
		{Role: "user", Content: client.TextContent("describe the screenshot")},
	}, "", false)

	dir, ok := sess.ImagesDir()
	if !ok {
		t.Fatalf("session with history path %q has no images directory", historyPath)
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatalf("create images dir %q: %v", dir, err)
	}
	blobName, mime, err := PutImage(dir, testImagePNG(t, 20, 10, 0))
	if err != nil {
		t.Fatalf("PutImage: %v", err)
	}
	if mime != "image/png" {
		t.Fatalf("PutImage mime = %q, want %q", mime, "image/png")
	}

	sess.History = append(sess.History,
		client.ChatMessage{
			Role: "assistant",
			ToolCalls: []client.ToolCall{
				{ID: "tc_1", Type: "function", Function: client.FunctionCall{Name: "read_file", Arguments: "{}"}},
			},
		},
		client.ChatMessage{
			Role:       "tool",
			ToolCallID: "tc_1",
			Content: client.MessageContent{Parts: []client.ContentPart{
				{Type: client.ContentPartText, Text: "screenshot attached"},
				{
					Type:        client.ContentPartImageRef,
					ImageRef:    blobName,
					ImageName:   "shot.png",
					ImageWidth:  20,
					ImageHeight: 10,
				},
			}},
		},
	)

	// Snapshot before the first request so any mutation by either StartStream
	// call is caught.
	snapshotBeforeFirst, err := json.Marshal(sess.History)
	if err != nil {
		t.Fatalf("marshal history snapshot: %v", err)
	}

	first := streamImgTestStreamRequest(t, sess, requestBodies)
	streamImgTestAssertResolvedImages(t, "first turn", first.Messages)

	// Simulate the next turn: one more user message appended to history.
	sess.History = append(sess.History, client.ChatMessage{Role: "user", Content: client.TextContent("what is in the corners?")})

	snapshotBeforeSecond, err := json.Marshal(sess.History)
	if err != nil {
		t.Fatalf("marshal history snapshot before second start stream: %v", err)
	}

	second := streamImgTestStreamRequest(t, sess, requestBodies)
	streamImgTestAssertResolvedImages(t, "second turn", second.Messages)

	if len(first.Messages) != 4 {
		t.Fatalf("first request messages = %d, want 4 (user, assistant, tool, synthesized image user):\n%+v",
			len(first.Messages), first.Messages)
	}
	if len(second.Messages) != len(first.Messages)+1 {
		t.Fatalf("second request messages = %d, want %d (first %d + 1)",
			len(second.Messages), len(first.Messages)+1, len(first.Messages))
	}
	for i := range first.Messages {
		if !reflect.DeepEqual(second.Messages[i], first.Messages[i]) {
			t.Fatalf("cache prefix diverged at messages[%d]:\nfirst:  %+v\nsecond: %+v",
				i, first.Messages[i], second.Messages[i])
		}
	}

	afterFirst, err := json.Marshal(sess.History[:3])
	if err != nil {
		t.Fatalf("marshal history after StartStream calls: %v", err)
	}
	if !bytes.Equal(snapshotBeforeFirst, afterFirst) {
		t.Fatalf("the first turn's history slice was mutated by StartStream:\nbefore: %s\nafter:  %s", snapshotBeforeFirst, afterFirst)
	}
	afterSecond, err := json.Marshal(sess.History)
	if err != nil {
		t.Fatalf("marshal history after second StartStream: %v", err)
	}
	if !bytes.Equal(snapshotBeforeSecond, afterSecond) {
		t.Fatalf("s.History was mutated by the second StartStream:\nbefore: %s\nafter:  %s", snapshotBeforeSecond, afterSecond)
	}
}

// startStreamTestServer starts the fake OpenAI-compatible SSE server the
// StartStream tests point client.Config{BaseURL} at. Any path other than
// /chat/completions answers non-200 so the client's backend discovery probe
// stays "unknown" and does not change request behavior. bodyBuf sizes the
// channel that carries the raw JSON body of each captured chat completion
// request.
func startStreamTestServer(t *testing.T, bodyBuf int) (*httptest.Server, <-chan []byte) {
	t.Helper()
	requestBodies := make(chan []byte, bodyBuf)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasSuffix(r.URL.Path, "/chat/completions") {
			http.NotFound(w, r)
			return
		}
		body, err := io.ReadAll(r.Body)
		if err != nil {
			http.Error(w, "read error", http.StatusBadRequest)
			return
		}
		requestBodies <- body

		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, "data: {\"id\":\"c1\",\"choices\":[{\"delta\":{\"content\":\"ok\"},\"finish_reason\":\"stop\"}]}\n")
		fmt.Fprint(w, "data: [DONE]\n")
	}))
	t.Cleanup(server.Close)
	return server, requestBodies
}

// streamImgTestPayload is the subset of a captured request body the
// StartStream tests decode; raw keeps the undecoded body for failure messages.
type streamImgTestPayload struct {
	Messages []client.ChatMessage `json:"messages"`
	raw      []byte
}

// streamImgTestStreamRequest runs one StartStream, drains both channels and
// returns the decoded request body the fake server captured.
func streamImgTestStreamRequest(t *testing.T, sess *Session, requestBodies <-chan []byte) streamImgTestPayload {
	t.Helper()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	outCh, errCh := sess.StartStream(ctx, nil)
	for range outCh {
	}
	if err, ok := <-errCh; ok && err != nil {
		t.Fatalf("unexpected stream error: %v", err)
	}

	var body []byte
	select {
	case body = <-requestBodies:
	case <-time.After(5 * time.Second):
		t.Fatal("fake server never received the chat completion request")
	}

	var payload streamImgTestPayload
	if err := json.Unmarshal(body, &payload); err != nil {
		t.Fatalf("decode captured request: %v\nbody: %s", err, body)
	}
	payload.raw = body
	return payload
}

// streamImgTestAssertResolvedImages checks the resolved body: there is at least
// one image_url data part (PNG) inside a role:"user" message, and no role:"tool"
// message still carries an image_url or late_image_ref part.
func streamImgTestAssertResolvedImages(t *testing.T, label string, msgs []client.ChatMessage) {
	t.Helper()
	foundImage := false
	for i, m := range msgs {
		for _, p := range m.Content.Parts {
			switch p.Type {
			case client.ContentPartImageURL:
				if m.Role != "user" {
					t.Fatalf("%s: messages[%d] has role %q but carries an image_url part; image parts must live in a user message",
						label, i, m.Role)
				}
				if p.ImageURL == nil || !strings.HasPrefix(p.ImageURL.URL, "data:image/png;base64,") {
					t.Fatalf("%s: messages[%d] image_url = %+v, want a data:image/png;base64, URL", label, i, p.ImageURL)
				}
				foundImage = true
			case client.ContentPartImageRef:
				if m.Role == "tool" {
					t.Fatalf("%s: messages[%d] (role tool) still carries a late_image_ref part", label, i)
				}
			}
		}
	}
	if !foundImage {
		t.Fatalf("%s: no resolved image_url part found in the request body", label)
	}
}
