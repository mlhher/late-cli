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
// records them, so tests can point a client at any base URL and inspect
// exactly what would have been sent. Every other path (backend discovery
// probes) gets a 404 so the backend stays generic.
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

func newSessionHeaderClient(baseURL, headerName string) (*Client, *captureTransport) {
	ct := &captureTransport{}
	c := NewClient(Config{
		BaseURL:             baseURL,
		Model:               "test-model",
		SessionIDHeaderName: headerName,
	})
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

func headerValuePresent(header http.Header, value string) bool {
	for _, values := range header {
		for _, v := range values {
			if v == value {
				return true
			}
		}
	}
	return false
}

func TestSessionHeader_SentWithConfiguredName(t *testing.T) {
	cases := []struct {
		name         string
		baseURL      string
		header       string
		absentHeader string
	}{
		{
			name:    "litellm",
			baseURL: "https://litellm.example.com/v1",
			header:  "x-litellm-session-id",
		},
		{
			name:    "opencode",
			baseURL: "https://opencode.ai/inference/go/openai/v1",
			header:  "x-opencode-session",
		},
		{
			name:         "opencode configured override",
			baseURL:      "https://opencode.ai/inference/go/openai/v1",
			header:       "X-Custom-Session",
			absentHeader: "x-opencode-session",
		},
		{
			name:    "commandcode",
			baseURL: "https://api.commandcode.ai/provider/v1",
			header:  "CommandCode-Session-Id",
		},
		{
			name:    "localhost",
			baseURL: "http://localhost:9931",
			header:  "X-Session-Trace",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c, ct := newSessionHeaderClient(tc.baseURL, tc.header)
			req := defaultRequest()
			req.SessionID = "ses_test123"

			for i, got := range sendBoth(t, c, ct, req) {
				if v := got.header.Get(tc.header); v != "ses_test123" {
					t.Errorf("request %d: %s = %q, want %q", i, tc.header, v, "ses_test123")
				}
				if tc.absentHeader != "" {
					if v := got.header.Get(tc.absentHeader); v != "" {
						t.Errorf("request %d: %s = %q, want no default session header when overridden", i, tc.absentHeader, v)
					}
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

func TestSessionHeader_NotSentWithoutConfiguredName(t *testing.T) {
	for _, baseURL := range []string{
		"https://api.deepseek.com",
		"https://api.commandcode.ai/provider/v1",
		"https://openrouter.ai/api/v1",
		"https://notopencode.ai/v1",
		"https://opencode.ai.example.com/v1",
		"https://example.com/opencode.ai/v1",
		"http://localhost:9931",
	} {
		t.Run(baseURL, func(t *testing.T) {
			c, ct := newSessionHeaderClient(baseURL, "")
			req := defaultRequest()
			req.SessionID = "ses_test123"

			for i, got := range sendBoth(t, c, ct, req) {
				if headerValuePresent(got.header, "ses_test123") {
					t.Errorf("request %d: session ID sent in a header although no session_id_header_name is configured: %v", i, got.header)
				}
				if strings.Contains(got.body, "ses_test123") {
					t.Errorf("request %d: session ID leaked into the JSON body: %s", i, got.body)
				}
			}
		})
	}
}

func TestSessionHeader_OpenCodeDefaultWhenUnconfigured(t *testing.T) {
	for _, baseURL := range []string{
		"https://opencode.ai/inference/go/openai/v1",
		"https://opencode.ai/inference/go/v1",
		"https://api.opencode.ai/v1",
		"https://OPENCODE.AI/inference/go/openai/v1",
	} {
		t.Run(baseURL, func(t *testing.T) {
			c, ct := newSessionHeaderClient(baseURL, "")
			req := defaultRequest()
			req.SessionID = "ses_test123"

			for i, got := range sendBoth(t, c, ct, req) {
				if v := got.header.Get("x-opencode-session"); v != "ses_test123" {
					t.Errorf("request %d: x-opencode-session = %q, want %q", i, v, "ses_test123")
				}
				if strings.Contains(got.body, "ses_test123") {
					t.Errorf("request %d: session ID leaked into the JSON body: %s", i, got.body)
				}
			}
		})
	}
}

func TestSessionHeader_OmittedWithoutSessionID(t *testing.T) {
	cases := []struct {
		name       string
		baseURL    string
		headerName string
	}{
		{
			name:       "configured",
			baseURL:    "https://opencode.ai/inference/go/openai/v1",
			headerName: "x-opencode-session",
		},
		{
			name:       "configured custom",
			baseURL:    "https://litellm.example.com/v1",
			headerName: "x-litellm-session-id",
		},
		{
			name:       "opencode default",
			baseURL:    "https://opencode.ai/inference/go/openai/v1",
			headerName: "",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c, ct := newSessionHeaderClient(tc.baseURL, tc.headerName)
			checkedHeader := tc.headerName
			if checkedHeader == "" {
				checkedHeader = "x-opencode-session"
			}

			for i, got := range sendBoth(t, c, ct, defaultRequest()) {
				key := http.CanonicalHeaderKey(checkedHeader)
				if _, present := got.header[key]; present {
					t.Errorf("request %d: %s sent without a session ID: %q", i, checkedHeader, got.header.Get(checkedHeader))
				}
			}
		})
	}
}
