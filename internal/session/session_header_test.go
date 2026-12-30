package session

import (
	"context"
	"io"
	"net/http"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"late/internal/client"
)

// sessionHeaderCapture answers chat completion requests locally (no network)
// and records the configured session header of each, so sessions can point at
// any provider base URL without a subscription.
type sessionHeaderCapture struct {
	headerName string
	mu         sync.Mutex
	sessions   []string
}

func (sc *sessionHeaderCapture) RoundTrip(r *http.Request) (*http.Response, error) {
	if !strings.HasSuffix(r.URL.Path, "/chat/completions") {
		return &http.Response{
			StatusCode: http.StatusNotFound,
			Body:       io.NopCloser(strings.NewReader("not found")),
			Header:     http.Header{},
			Request:    r,
		}, nil
	}
	sc.mu.Lock()
	sc.sessions = append(sc.sessions, r.Header.Get(sc.headerName))
	sc.mu.Unlock()
	h := http.Header{}
	h.Set("Content-Type", "text/event-stream")
	return &http.Response{
		StatusCode: http.StatusOK,
		Header:     h,
		Body: io.NopCloser(strings.NewReader(
			"data: {\"id\":\"c1\",\"choices\":[{\"delta\":{\"content\":\"ok\"},\"finish_reason\":\"stop\"}]}\n" +
				"data: [DONE]\n")),
		Request: r,
	}, nil
}

func newSessionHeaderClient(capture *sessionHeaderCapture, baseURL, headerName string) *client.Client {
	c := client.NewClient(client.Config{
		BaseURL:             baseURL,
		Model:               "test-model",
		SessionIDHeaderName: headerName,
	})
	c.HTTPClient().Transport = capture
	return c
}

// streamOnce runs one StartStream round trip and returns the session header
// value the request carried.
func streamOnce(t *testing.T, s *Session, capture *sessionHeaderCapture) string {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	outCh, errCh := s.StartStream(ctx, nil)
	for range outCh {
	}
	if err, ok := <-errCh; ok && err != nil {
		t.Fatalf("unexpected stream error: %v", err)
	}

	capture.mu.Lock()
	defer capture.mu.Unlock()
	if len(capture.sessions) == 0 {
		t.Fatal("no chat completion request was captured")
	}
	return capture.sessions[len(capture.sessions)-1]
}

func userHistory() []client.ChatMessage {
	return []client.ChatMessage{{Role: "user", Content: client.TextContent("hi")}}
}

func TestSessionHeader_StableWithinConversation(t *testing.T) {
	const headerName = "x-litellm-session-id"
	capture := &sessionHeaderCapture{headerName: headerName}
	s := New(newSessionHeaderClient(capture, "https://litellm.example.com/v1", headerName), "", userHistory(), "", false)

	first := streamOnce(t, s, capture)
	if first == "" {
		t.Fatalf("%s is empty, want a non-empty session ID", headerName)
	}

	if err := s.AddAssistantMessage("ok", ""); err != nil {
		t.Fatalf("AddAssistantMessage: %v", err)
	}
	if err := s.AddUserMessage("again"); err != nil {
		t.Fatalf("AddUserMessage: %v", err)
	}
	if second := streamOnce(t, s, capture); second != first {
		t.Fatalf("%s changed within one conversation: %q then %q", headerName, first, second)
	}
}

func TestSessionHeader_NewConversationGetsNewID(t *testing.T) {
	const headerName = "CommandCode-Session-Id"
	capture := &sessionHeaderCapture{headerName: headerName}
	historyPath := filepath.Join(t.TempDir(), "session-test.json")
	s := New(newSessionHeaderClient(capture, "https://api.commandcode.ai/provider/v1", headerName), historyPath, userHistory(), "", false)

	before := streamOnce(t, s, capture)

	if err := s.StartNewConversation(); err != nil {
		t.Fatalf("StartNewConversation: %v", err)
	}
	if err := s.AddUserMessage("fresh start"); err != nil {
		t.Fatalf("AddUserMessage: %v", err)
	}
	after := streamOnce(t, s, capture)

	if after == "" {
		t.Fatalf("%s after new conversation is empty, want a session ID", headerName)
	}
	if after == before {
		t.Fatalf("%s was reused across conversations: %q", headerName, after)
	}
}

func TestSessionHeader_EachSessionHasItsOwnID(t *testing.T) {
	// The root session and a subagent session share one client, as they do
	// in Late when the subagent uses the same model settings.
	const headerName = "x-opencode-session"
	capture := &sessionHeaderCapture{headerName: headerName}
	c := newSessionHeaderClient(capture, "https://opencode.ai/inference/go/openai/v1", headerName)
	root := New(c, "", userHistory(), "", false)
	sub := NewSubagentSession(c, "", userHistory(), "")

	rootID := streamOnce(t, root, capture)
	subID := streamOnce(t, sub, capture)

	if rootID == "" || subID == "" {
		t.Fatalf("missing %s: root %q, subagent %q", headerName, rootID, subID)
	}
	if rootID == subID {
		t.Fatalf("root and subagent sessions share %s %q", headerName, rootID)
	}
}

func TestSessionHeader_KeptAcrossClientSwitch(t *testing.T) {
	// A mid-conversation model switch replaces the session's client; the
	// conversation, and so its session ID, stays the same.
	const headerName = "x-opencode-session"
	capture := &sessionHeaderCapture{headerName: headerName}
	const baseURL = "https://opencode.ai/inference/go/openai/v1"
	s := New(newSessionHeaderClient(capture, baseURL, headerName), "", userHistory(), "", false)

	before := streamOnce(t, s, capture)
	s.SetClient(newSessionHeaderClient(capture, baseURL, headerName))
	after := streamOnce(t, s, capture)

	if before == "" || after != before {
		t.Fatalf("%s across client switch: %q then %q, want the same non-empty ID", headerName, before, after)
	}
}

func TestSessionHeader_NotSentWithoutHeaderName(t *testing.T) {
	const probedHeader = "x-opencode-session"
	capture := &sessionHeaderCapture{headerName: probedHeader}
	s := New(newSessionHeaderClient(capture, "https://api.commandcode.ai/provider/v1", ""), "", userHistory(), "", false)

	if got := streamOnce(t, s, capture); got != "" {
		t.Fatalf("%s = %q, want no header when session_id_header_name is empty on a non-OpenCode host", probedHeader, got)
	}
}

func TestSessionHeader_OpenCodeDefaultWhenUnconfigured(t *testing.T) {
	const headerName = "x-opencode-session"
	capture := &sessionHeaderCapture{headerName: headerName}
	s := New(newSessionHeaderClient(capture, "https://opencode.ai/inference/go/openai/v1", ""), "", userHistory(), "", false)

	if got := streamOnce(t, s, capture); got == "" {
		t.Fatalf("%s is empty, want the OpenCode default header without session_id_header_name config", headerName)
	}
}
