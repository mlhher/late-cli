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

// openCodeCapture answers chat completion requests locally (no network) and
// records the x-opencode-session header of each, so sessions can be pointed at
// an opencode.ai base URL without a subscription.
type openCodeCapture struct {
	mu       sync.Mutex
	sessions []string
}

func (oc *openCodeCapture) RoundTrip(r *http.Request) (*http.Response, error) {
	if !strings.HasSuffix(r.URL.Path, "/chat/completions") {
		return &http.Response{
			StatusCode: http.StatusNotFound,
			Body:       io.NopCloser(strings.NewReader("not found")),
			Header:     http.Header{},
			Request:    r,
		}, nil
	}
	oc.mu.Lock()
	oc.sessions = append(oc.sessions, r.Header.Get("x-opencode-session"))
	oc.mu.Unlock()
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

func newOpenCodeClient(capture *openCodeCapture) *client.Client {
	c := client.NewClient(client.Config{
		BaseURL: "https://opencode.ai/inference/go/openai/v1",
		Model:   "test-model",
	})
	c.HTTPClient().Transport = capture
	return c
}

// streamOnce runs one StartStream round trip and returns the
// x-opencode-session header the request carried.
func streamOnce(t *testing.T, s *Session, capture *openCodeCapture) string {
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

func TestOpenCodeSession_StableWithinConversation(t *testing.T) {
	capture := &openCodeCapture{}
	s := New(newOpenCodeClient(capture), "", userHistory(), "", false)

	first := streamOnce(t, s, capture)
	if !strings.HasPrefix(first, "ses_") || len(first) <= len("ses_") {
		t.Fatalf("x-opencode-session = %q, want a non-empty ses_ ID", first)
	}

	if err := s.AddAssistantMessage("ok", ""); err != nil {
		t.Fatalf("AddAssistantMessage: %v", err)
	}
	if err := s.AddUserMessage("again"); err != nil {
		t.Fatalf("AddUserMessage: %v", err)
	}
	if second := streamOnce(t, s, capture); second != first {
		t.Fatalf("x-opencode-session changed within one conversation: %q then %q", first, second)
	}
}

func TestOpenCodeSession_NewConversationGetsNewID(t *testing.T) {
	capture := &openCodeCapture{}
	historyPath := filepath.Join(t.TempDir(), "session-test.json")
	s := New(newOpenCodeClient(capture), historyPath, userHistory(), "", false)

	before := streamOnce(t, s, capture)

	if err := s.StartNewConversation(); err != nil {
		t.Fatalf("StartNewConversation: %v", err)
	}
	if err := s.AddUserMessage("fresh start"); err != nil {
		t.Fatalf("AddUserMessage: %v", err)
	}
	after := streamOnce(t, s, capture)

	if !strings.HasPrefix(after, "ses_") {
		t.Fatalf("x-opencode-session after new conversation = %q, want a ses_ ID", after)
	}
	if after == before {
		t.Fatalf("x-opencode-session was reused across conversations: %q", after)
	}
}

func TestOpenCodeSession_EachSessionHasItsOwnID(t *testing.T) {
	// The root session and a subagent session share one client, as they do
	// in Late when the subagent uses the same model settings.
	capture := &openCodeCapture{}
	c := newOpenCodeClient(capture)
	root := New(c, "", userHistory(), "", false)
	sub := NewSubagentSession(c, "", userHistory(), "")

	rootID := streamOnce(t, root, capture)
	subID := streamOnce(t, sub, capture)

	if rootID == "" || subID == "" {
		t.Fatalf("missing x-opencode-session: root %q, subagent %q", rootID, subID)
	}
	if rootID == subID {
		t.Fatalf("root and subagent sessions share x-opencode-session %q", rootID)
	}
}

func TestOpenCodeSession_KeptAcrossClientSwitch(t *testing.T) {
	// A mid-conversation model switch replaces the session's client; the
	// conversation, and so its session ID, stays the same.
	capture := &openCodeCapture{}
	s := New(newOpenCodeClient(capture), "", userHistory(), "", false)

	before := streamOnce(t, s, capture)
	s.SetClient(newOpenCodeClient(capture))
	after := streamOnce(t, s, capture)

	if before == "" || after != before {
		t.Fatalf("x-opencode-session across client switch: %q then %q, want the same non-empty ID", before, after)
	}
}
