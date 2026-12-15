package client

import (
	"context"
	"io"
	"net/http"
	"strings"
	"sync"
	"testing"
)

// capturedRequest is one outgoing chat completion request seen by
// captureTransport.
type capturedRequest struct {
	header http.Header
	body   string
}

// captureTransport answers chat completion requests locally (no network) and
// records them, so tests can point a client at an opencode.ai base URL and
// inspect exactly what would have been sent. Every other path (backend
// discovery probes) gets a 404 so the backend stays generic.
type captureTransport struct {
	mu       sync.Mutex
	requests []capturedRequest
}

func (ct *captureTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	if !strings.HasSuffix(r.URL.Path, "/chat/completions") {
		return &http.Response{
			StatusCode: http.StatusNotFound,
			Body:       io.NopCloser(strings.NewReader("not found")),
			Header:     http.Header{},
			Request:    r,
		}, nil
	}
	var body []byte
	if r.Body != nil {
		body, _ = io.ReadAll(r.Body)
	}
	ct.mu.Lock()
	ct.requests = append(ct.requests, capturedRequest{header: r.Header.Clone(), body: string(body)})
	ct.mu.Unlock()

	resp := &http.Response{StatusCode: http.StatusOK, Header: http.Header{}, Request: r}
	if r.Header.Get("Accept") == "text/event-stream" {
		resp.Header.Set("Content-Type", "text/event-stream")
		resp.Body = io.NopCloser(strings.NewReader(sseChunks(sampleChunkStop) + "data: [DONE]\n"))
	} else {
		resp.Header.Set("Content-Type", "application/json")
		resp.Body = io.NopCloser(strings.NewReader(`{"choices":[{"message":{"content":"ok"}}]}`))
	}
	return resp, nil
}

func (ct *captureTransport) last(t *testing.T) capturedRequest {
	t.Helper()
	ct.mu.Lock()
	defer ct.mu.Unlock()
	if len(ct.requests) == 0 {
		t.Fatal("no chat completion request was captured")
	}
	return ct.requests[len(ct.requests)-1]
}

func newCaptureClient(baseURL string) (*Client, *captureTransport) {
	ct := &captureTransport{}
	c := NewClient(Config{BaseURL: baseURL, Model: "test-model"})
	c.httpClient = &http.Client{Transport: ct}
	return c, ct
}

// sendBoth issues one non-streaming and one streaming request and returns the
// two captured requests in that order.
func sendBoth(t *testing.T, c *Client, ct *captureTransport, req ChatCompletionRequest) []capturedRequest {
	t.Helper()
	if _, err := c.ChatCompletion(context.Background(), req); err != nil {
		t.Fatalf("ChatCompletion: %v", err)
	}
	nonStream := ct.last(t)
	if _, err := collectStream(t, context.Background(), c, req); err != nil {
		t.Fatalf("ChatCompletionStream: %v", err)
	}
	stream := ct.last(t)
	return []capturedRequest{nonStream, stream}
}

func TestOpenCodeSessionHeader_SentToOpenCode(t *testing.T) {
	for _, baseURL := range []string{
		"https://opencode.ai/inference/go/openai/v1",
		"https://opencode.ai/inference/openai/v1",
		"https://api.opencode.ai/v1",
	} {
		t.Run(baseURL, func(t *testing.T) {
			c, ct := newCaptureClient(baseURL)
			req := defaultRequest()
			req.SessionID = "ses_test123"

			for i, got := range sendBoth(t, c, ct, req) {
				if v := got.header.Get("x-opencode-session"); v != "ses_test123" {
					t.Errorf("request %d: x-opencode-session = %q, want %q", i, v, "ses_test123")
				}
				if strings.Contains(got.body, "ses_test123") {
					t.Errorf("request %d: session ID leaked into the JSON body: %s", i, got.body)
				}
				if ua := got.header.Get("User-Agent"); !strings.HasPrefix(ua, "late-cli/") {
					t.Errorf("request %d: User-Agent = %q, want late-cli/...", i, ua)
				}
			}
		})
	}
}

func TestOpenCodeSessionHeader_NotSentToOtherHosts(t *testing.T) {
	for _, baseURL := range []string{
		"http://localhost:9931",
		"https://openrouter.ai/api/v1",
		"https://notopencode.ai/v1",
		"https://opencode.ai.example.com/v1",
		"https://example.com/opencode.ai/v1",
	} {
		t.Run(baseURL, func(t *testing.T) {
			c, ct := newCaptureClient(baseURL)
			req := defaultRequest()
			req.SessionID = "ses_test123"

			for i, got := range sendBoth(t, c, ct, req) {
				if v := got.header.Get("x-opencode-session"); v != "" {
					t.Errorf("request %d: x-opencode-session = %q, want no header", i, v)
				}
				if strings.Contains(got.body, "ses_test123") {
					t.Errorf("request %d: session ID leaked into the JSON body: %s", i, got.body)
				}
			}
		})
	}
}

func TestOpenCodeSessionHeader_OmittedWithoutSessionID(t *testing.T) {
	c, ct := newCaptureClient("https://opencode.ai/inference/go/openai/v1")

	for i, got := range sendBoth(t, c, ct, defaultRequest()) {
		if _, present := got.header["X-Opencode-Session"]; present {
			t.Errorf("request %d: x-opencode-session sent without a session ID: %q", i, got.header.Get("x-opencode-session"))
		}
	}
}
