package client

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"
)

type Config struct {
	BaseURL             string
	APIKey              string
	Model               string
	SessionIDHeaderName string
	Timeout             time.Duration
	EnableImages        bool
	LogitBias           map[string]int
	AppVersion          string
	UserAgent           string
}

type BackendType string

const (
	BackendUnknown       BackendType = "unknown"
	BackendLlamaCPP      BackendType = "llama.cpp"
	BackendGenericOpenAI BackendType = "openai"
)

type Client struct {
	mu         sync.RWMutex
	cfg        Config
	httpClient *http.Client
	backend    BackendType
	ctxSize    int
	// explicitlySetContextSize records that ctxSize came from SetContextSize
	// (a user-declared models[].context-size-tokens) rather than discovery,
	// so DiscoverBackend/RefreshContextSize never overwrite it with a probe
	// result — the explicit declaration wins for the process lifetime.
	explicitlySetContextSize bool
	supportsVision           bool
	userAgent                string
}

func NewClient(cfg Config) *Client {
	ua := cfg.UserAgent
	if ua == "" {
		ver := cfg.AppVersion
		if ver == "" {
			ver = "dev"
		}
		ua = fmt.Sprintf("late-cli/%s (+https://github.com/mlhher/late-cli)", ver)
	}

	return &Client{
		cfg:       cfg,
		backend:   BackendUnknown,
		ctxSize:   -1, // -1 means unknown or not applicable
		userAgent: ua,
		httpClient: &http.Client{
			Transport: &http.Transport{
				DisableKeepAlives: true,
			},
			Timeout: 0, // Streaming needs no timeout here
		},
	}
}

func (c *Client) applyHeaders(req *http.Request) {
	if c.userAgent != "" {
		req.Header.Set("User-Agent", c.userAgent)
	}
	if strings.Contains(strings.ToLower(c.cfg.BaseURL), "openrouter.ai") {
		req.Header.Set("HTTP-Referer", "https://github.com/mlhher/late-cli")
		req.Header.Set("X-OpenRouter-Title", "Late-CLI")
		req.Header.Set("X-OpenRouter-Categories", "cli-agent")
	}
}

// openCodeSessionHeader is the per-conversation header OpenCode uses to pin a
// conversation to one backend (prompt-cache affinity). OpenCode Go rejects
// requests without it.
const openCodeSessionHeader = "x-opencode-session"

// isOpenCodeHost reports whether baseURL points at opencode.ai or one of its
// subdomains.
func isOpenCodeHost(baseURL string) bool {
	u, err := url.Parse(baseURL)
	if err != nil {
		return false
	}
	host := strings.ToLower(u.Hostname())
	return host == "opencode.ai" || strings.HasSuffix(host, ".opencode.ai")
}

// applySessionHeader sends the conversation's session ID in the header named
// by the model configuration. When no name is configured, OpenCode hosts keep
// their default x-opencode-session header so existing OpenCode Go setups keep
// working unchanged; every other provider sends no session header.
func (c *Client) applySessionHeader(req *http.Request, sessionID string) {
	headerName := c.cfg.SessionIDHeaderName
	if headerName == "" && isOpenCodeHost(c.cfg.BaseURL) {
		headerName = openCodeSessionHeader
	}
	if sessionID == "" || headerName == "" {
		return
	}
	req.Header.Set(headerName, sessionID)
}

// chatCompletionURL builds the chat completions endpoint from BaseURL.
// If the base URL has no path (e.g. "http://localhost:9931"), /v1 is
// appended automatically for backwards compatibility. If a path is already
// present (e.g. "https://api.z.ai/api/coding/paas/v4"), it is used as-is
// and only /chat/completions is appended — consistent with the OpenAI SDK
// convention that base_url is a true base the caller controls.
func (c *Client) chatCompletionURL() string {
	base := strings.TrimSuffix(c.cfg.BaseURL, "/")
	if u, err := url.Parse(base); err == nil && (u.Path == "" || u.Path == "/") {
		base += "/v1"
	}
	return base + "/chat/completions"
}

// ChatCompletion sends a chat prompt to the OpenAI-compatible endpoint.
func (c *Client) ChatCompletion(ctx context.Context, req ChatCompletionRequest) (*ChatCompletionResponse, error) {
	if c.getBackend() == BackendUnknown || (c.getBackend() == BackendLlamaCPP && c.ContextSize() == -1) {
		_ = c.DiscoverBackend(ctx)
	}

	if req.Model == "" && c.cfg.Model != "" {
		req.Model = c.cfg.Model
	}

	req.LogitBias = c.mergeLogitBias(req.LogitBias)

	body, err := c.marshalFlattened(req)
	if err != nil {
		return nil, err
	}

	url := c.chatCompletionURL()
	httpReq, err := http.NewRequestWithContext(ctx, "POST", url, bytes.NewBuffer(body))
	if err != nil {
		return nil, err
	}
	httpReq.Header.Set("Content-Type", "application/json")

	if c.cfg.APIKey != "" {
		httpReq.Header.Set("Authorization", "Bearer "+c.cfg.APIKey)
	}
	c.applyHeaders(httpReq)
	c.applySessionHeader(httpReq, req.SessionID)

	resp, err := c.httpClient.Do(httpReq)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return nil, c.formatError(resp)
	}

	var chatResp ChatCompletionResponse
	// Read one byte past the cap: a body of exactly maxCompletionBodyBytes
	// is legal, but the presence of a (max+1)-th byte proves the response
	// exceeded the cap. A silently truncated read would instead fail decode
	// with a confusing "unexpected end of JSON input".
	body, err = io.ReadAll(io.LimitReader(resp.Body, maxCompletionBodyBytes+1))
	if err != nil {
		return nil, err
	}
	if int64(len(body)) > maxCompletionBodyBytes {
		return nil, &BodyTooLargeError{Limit: maxCompletionBodyBytes}
	}
	// Tolerate a UTF-8 BOM prepended by gateways/proxies: encoding/json
	// rejects it, which would surface as a confusing parse error.
	body = bytes.TrimPrefix(body, []byte(utf8BOM))
	if err := json.Unmarshal(body, &chatResp); err != nil {
		return nil, err
	}
	return &chatResp, nil
}

// ChatCompletionStream streams responses from the OpenAI-compatible endpoint.
func (c *Client) ChatCompletionStream(ctx context.Context, req ChatCompletionRequest) (<-chan ChatCompletionChunk, <-chan error) {
	req.Stream = true
	req.StreamOptions = &StreamOptions{IncludeUsage: true}
	out := make(chan ChatCompletionChunk)
	errCh := make(chan error, 1)

	go func() {
		defer close(out)
		defer close(errCh)

		if c.getBackend() == BackendUnknown || (c.getBackend() == BackendLlamaCPP && c.ContextSize() == -1) {
			_ = c.DiscoverBackend(ctx)
		}

		if req.Model == "" && c.cfg.Model != "" {
			req.Model = c.cfg.Model
		}

		req.LogitBias = c.mergeLogitBias(req.LogitBias)
		if c.getBackend() == BackendLlamaCPP {
			req.ExtraBody = withLlamaTelemetry(req.ExtraBody)
		}

		body, err := c.marshalFlattened(req)
		if err != nil {
			errCh <- err
			return
		}

		url := c.chatCompletionURL()
		httpReq, err := http.NewRequestWithContext(ctx, "POST", url, bytes.NewBuffer(body))
		if err != nil {
			errCh <- err
			return
		}
		httpReq.Header.Set("Content-Type", "application/json")
		httpReq.Header.Set("Accept", "text/event-stream")

		if c.cfg.APIKey != "" {
			httpReq.Header.Set("Authorization", "Bearer "+c.cfg.APIKey)
		}
		c.applyHeaders(httpReq)
		c.applySessionHeader(httpReq, req.SessionID)

		resp, err := c.httpClient.Do(httpReq)
		if err != nil {
			errCh <- err
			return
		}
		defer resp.Body.Close()

		if resp.StatusCode != http.StatusOK {
			errCh <- c.formatError(resp)
			return
		}

		if req.OnConnect != nil {
			req.OnConnect()
		}

		scanner := bufio.NewScanner(resp.Body)
		// Some providers emit very long SSE lines (e.g. huge tool-call argument
		// deltas or inline base64 parts). The default 64 KB scanner limit would
		// abort the stream with bufio.ErrTooLong, which callers cannot recover
		// from, so raise the cap.
		scanner.Buffer(make([]byte, 0, 64*1024), 1<<20)
		sawDone := false
		sawFinishReason := false
		for scanner.Scan() {
			line := scanner.Text()
			// Tolerate a UTF-8 BOM glued to the first line by gateways and
			// proxies: unstripped, it breaks the "data:" prefix match below
			// and the line is silently dropped.
			line = strings.TrimPrefix(line, "\ufeff")
			// SSE data field: the spec makes the space after the colon
			// optional ("data: {...}" and "data:{...}" are both legal), so
			// match on the colon and strip a single optional space. Matching
			// on "data: " alone silently dropped no-space lines — the chunks
			// vanished without any error, so no retry tier ever saw them.
			if !strings.HasPrefix(line, "data:") {
				continue
			}
			data := strings.TrimPrefix(strings.TrimPrefix(line, "data:"), " ")

			// Handle [DONE] sentinel (OpenAI standard)
			if data == "[DONE]" {
				sawDone = true
				break
			}

			// Bare "data:" line (nothing after the colon): SSE keepalives
			// and heartbeats are commonly sent this way. Skip it instead of
			// treating it as end-of-stream — a keepalive interleaved with
			// real chunks would otherwise end the turn early, committing a
			// truncated response with no error for any retry tier to see.
			if data == "" {
				continue
			}

			var chunk ChatCompletionChunk
			if err := json.Unmarshal([]byte(data), &chunk); err != nil {
				continue
			}
			for _, choice := range chunk.Choices {
				if choice.FinishReason != "" {
					sawFinishReason = true
					break
				}
			}
			select {
			case out <- chunk:
			case <-ctx.Done():
				return
			}
		}

		// The loop exits when scanner.Scan() returns false (connection
		// closed) or on the [DONE] sentinel. Empty data lines (keepalives)
		// were skipped above, so a transport failure on the next read still
		// reaches scanner.Err() and is propagated.
		if err := scanner.Err(); err != nil {
			select {
			case errCh <- &StreamInterruptedError{Err: err}:
			default:
			}
			return
		}
		if ctx.Err() == nil && !sawDone && !sawFinishReason {
			select {
			case errCh <- &StreamInterruptedError{Err: io.ErrUnexpectedEOF}:
			default:
			}
		}
	}()

	return out, errCh
}

// Completion sends a raw prompt to llama.cpp (used for Impersonation fallback).
func (c *Client) Completion(ctx context.Context, req CompletionRequest) (*CompletionResponse, error) {
	body, err := json.Marshal(req)
	if err != nil {
		return nil, err
	}

	url := strings.TrimSuffix(c.cfg.BaseURL, "/") + "/completion"
	httpReq, err := http.NewRequestWithContext(ctx, "POST", url, bytes.NewBuffer(body))
	if err != nil {
		return nil, err
	}
	httpReq.Header.Set("Content-Type", "application/json")

	if c.cfg.APIKey != "" {
		httpReq.Header.Set("Authorization", "Bearer "+c.cfg.APIKey)
	}
	c.applyHeaders(httpReq)

	resp, err := c.httpClient.Do(httpReq)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return nil, c.formatError(resp)
	}

	var completionResp CompletionResponse
	// Same one-byte-past-the-cap read as ChatCompletion above: diagnose an
	// oversized body as size, not as a confusing decode failure.
	body, err = io.ReadAll(io.LimitReader(resp.Body, maxCompletionBodyBytes+1))
	if err != nil {
		return nil, err
	}
	if int64(len(body)) > maxCompletionBodyBytes {
		return nil, &BodyTooLargeError{Limit: maxCompletionBodyBytes}
	}
	body = bytes.TrimPrefix(body, []byte(utf8BOM))
	if err := json.Unmarshal(body, &completionResp); err != nil {
		return nil, err
	}
	return &completionResp, nil
}

// HealthCheck asserts that the server is reachable and identifies its type.
func (c *Client) HealthCheck(ctx context.Context) error {
	if c.getBackend() == BackendUnknown {
		_ = c.DiscoverBackend(ctx)
	}

	url := strings.TrimSuffix(c.cfg.BaseURL, "/") + "/health"
	req, err := http.NewRequestWithContext(ctx, "GET", url, nil)
	if err != nil {
		return err
	}
	c.applyHeaders(req)
	resp, err := c.httpClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return &StatusError{StatusCode: resp.StatusCode, Status: resp.Status}
	}
	return nil
}

// RefreshContextSize re-probes the backend properties to update the context size if it's llama.cpp.
func (c *Client) RefreshContextSize(ctx context.Context) {
	c.mu.RLock()
	isLlama := c.backend == BackendLlamaCPP
	baseURL := strings.TrimSuffix(c.cfg.BaseURL, "/")
	apiKey := c.cfg.APIKey
	c.mu.RUnlock()
	if !isLlama {
		return
	}

	probeCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()

	propsURLs := []string{baseURL + "/props"}
	if u, err := url.Parse(baseURL); err == nil && u.Path != "" && u.Path != "/" {
		parent := strings.TrimSuffix(baseURL, u.Path)
		if parent != baseURL {
			propsURLs = append(propsURLs, parent+"/props")
		}
	}

	var newCtxSize int
	for _, propsURL := range propsURLs {
		req, err := http.NewRequestWithContext(probeCtx, "GET", propsURL, nil)
		if err != nil {
			continue
		}
		if apiKey != "" {
			req.Header.Set("Authorization", "Bearer "+apiKey)
		}
		c.applyHeaders(req)

		resp, err := c.httpClient.Do(req)
		if err != nil {
			continue
		}

		if resp.StatusCode == http.StatusOK {
			body, err := io.ReadAll(resp.Body)
			resp.Body.Close()
			if err == nil {
				nCtx, _ := parsePropsBodyData(body)
				newCtxSize = nCtx
				if newCtxSize <= 0 {
					newCtxSize = c.probeModelsEndpoint(probeCtx, baseURL)
				}
			}
			break
		}
		resp.Body.Close()
	}

	if newCtxSize <= 0 {
		newCtxSize = c.probeModelsEndpoint(probeCtx, baseURL)
	}

	if newCtxSize > 0 {
		c.mu.Lock()
		// An explicit context-size-tokens declaration wins over re-probing:
		// see SetContextSize.
		if !c.explicitlySetContextSize {
			c.ctxSize = newCtxSize
		}
		c.mu.Unlock()
	}
}

// DiscoverBackend probes certain endpoints to identify the inference engine.
// It tries `/props` at the raw BaseURL and at the parent path (in case
// BaseURL includes a path prefix like "/v1").
//
// Crucially, this function performs network requests without holding c.mu,
// so that concurrent readers (e.g. TUI rendering ContextSize) are never blocked.
func (c *Client) DiscoverBackend(ctx context.Context) BackendType {
	c.mu.RLock()
	if c.backend == BackendLlamaCPP && c.ctxSize != -1 {
		b := c.backend
		c.mu.RUnlock()
		return b
	}
	baseURL := strings.TrimSuffix(c.cfg.BaseURL, "/")
	apiKey := c.cfg.APIKey
	c.mu.RUnlock()

	// Bound the discovery probe so an unreachable server never hangs indefinitely
	probeCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()

	propsURLs := []string{baseURL + "/props"}
	if u, err := url.Parse(baseURL); err == nil && u.Path != "" && u.Path != "/" {
		parent := strings.TrimSuffix(baseURL, u.Path)
		if parent != baseURL {
			propsURLs = append(propsURLs, parent+"/props")
		}
	}

	var (
		discoveredBackend        = BackendUnknown
		discoveredCtxSize        = -1
		discoveredSupportsVision = false
	)

	for _, propsURL := range propsURLs {
		req, err := http.NewRequestWithContext(probeCtx, "GET", propsURL, nil)
		if err != nil {
			continue
		}
		if apiKey != "" {
			req.Header.Set("Authorization", "Bearer "+apiKey)
		}
		c.applyHeaders(req)

		resp, err := c.httpClient.Do(req)
		if err != nil {
			continue
		}

		if resp.StatusCode == http.StatusOK {
			body, err := io.ReadAll(resp.Body)
			resp.Body.Close()
			if err == nil {
				discoveredBackend = BackendLlamaCPP
				nCtx, vis := parsePropsBodyData(body)
				discoveredCtxSize = nCtx
				discoveredSupportsVision = vis
			}
			break
		}
		resp.Body.Close()
	}

	// If /props returned n_ctx <= 0 or failed entirely, try /v1/models
	if discoveredCtxSize <= 0 {
		ctxSize := c.probeModelsEndpoint(probeCtx, baseURL)
		if ctxSize > 0 {
			discoveredCtxSize = ctxSize
			discoveredBackend = BackendLlamaCPP
		}
	}

	if discoveredBackend == BackendUnknown {
		discoveredBackend = BackendGenericOpenAI
	}

	c.mu.Lock()
	c.backend = discoveredBackend
	if discoveredCtxSize > 0 && !c.explicitlySetContextSize {
		// An explicit context-size-tokens declaration wins over discovery:
		// see SetContextSize. The discovered value is discarded, not stored.
		c.ctxSize = discoveredCtxSize
	}
	if discoveredSupportsVision {
		c.supportsVision = discoveredSupportsVision
	}
	res := c.backend
	c.mu.Unlock()

	return res
}

// probeModelsEndpoint fetches /v1/models and extracts n_ctx from the loaded model.
func (c *Client) probeModelsEndpoint(ctx context.Context, baseURL string) int {
	modelsURLs := []string{baseURL + "/v1/models"}

	// Also try parent path
	if u, err := url.Parse(baseURL); err == nil && u.Path != "" && u.Path != "/" {
		parent := strings.TrimSuffix(baseURL, u.Path)
		if parent != baseURL {
			modelsURLs = append(modelsURLs, parent+"/v1/models")
		}
	}

	for _, url := range modelsURLs {
		req, err := http.NewRequestWithContext(ctx, "GET", url, nil)
		if err != nil {
			continue
		}
		if c.cfg.APIKey != "" {
			req.Header.Set("Authorization", "Bearer "+c.cfg.APIKey)
		}
		c.applyHeaders(req)

		resp, err := c.httpClient.Do(req)
		if err != nil {
			continue
		}

		body, err := io.ReadAll(resp.Body)
		resp.Body.Close()
		if err != nil {
			continue
		}

		// Parse the OpenAI /v1/models response to find the loaded model's n_ctx
		var modelsResp struct {
			Data []struct {
				ID     string `json:"id"`
				Status struct {
					Value string `json:"value"`
				} `json:"status"`
				Meta *struct {
					NCtx int `json:"n_ctx"`
				} `json:"meta,omitempty"`
			} `json:"data"`
		}

		if err := json.Unmarshal(body, &modelsResp); err != nil {
			continue
		}

		for _, m := range modelsResp.Data {
			if m.Status.Value == "loaded" && m.Meta != nil && m.Meta.NCtx > 0 {
				return m.Meta.NCtx
			}
		}

		// Also accept any model with meta.n_ctx, even if not marked loaded
		for _, m := range modelsResp.Data {
			if m.Meta != nil && m.Meta.NCtx > 0 {
				return m.Meta.NCtx
			}
		}
	}

	return 0
}

// parsePropsBodyData extracts ctxSize and vision support from a /props JSON body.
func parsePropsBodyData(body []byte) (int, bool) {
	var props PropsResponse
	if err := json.Unmarshal(body, &props); err == nil {
		return props.DefaultGenerationSettings.NCtx, props.Modalities.Vision
	}

	var rawMap map[string]json.RawMessage
	if err := json.Unmarshal(body, &rawMap); err != nil {
		return 0, false
	}

	var (
		nCtx int
		vis  bool
	)
	if dgs, ok := rawMap["default_generation_settings"]; ok {
		var dgsMap map[string]json.RawMessage
		if json.Unmarshal(dgs, &dgsMap) == nil {
			if nCtxRaw, ok := dgsMap["n_ctx"]; ok {
				_ = json.Unmarshal(nCtxRaw, &nCtx)
			}
		}
	}

	if modRaw, ok := rawMap["modalities"]; ok {
		var mods Modalities
		if json.Unmarshal(modRaw, &mods) == nil {
			vis = mods.Vision
		}
	}
	return nCtx, vis
}

func (c *Client) getBackend() BackendType {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.backend
}

func (c *Client) Backend() BackendType {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.backend
}

func (c *Client) BaseURL() string {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.cfg.BaseURL
}

func (c *Client) ContextSize() int {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.ctxSize
}

// SetContextSize sets the context window to an explicitly configured value
// (config.json models[].context-size-tokens) BEFORE any discovery ran:
// llama.cpp backends can auto-discover n_ctx, but other providers (or
// truncating local gateways) never advertise it, and the -1 default would
// keep the predictive compaction heuristic and the finish_reason=length
// discriminator dark forever. The value is stored under the
// explicitlySetContextSize flag, so DiscoverBackend and RefreshContextSize
// never clobber it with a probe result (possibly stale, possibly about a
// different loaded model): the user's declaration wins for the process
// lifetime. Zero or negative values are ignored — they cannot describe a
// real window, and ignoring them keeps SetContextSize(0) from silently
// un-setting a discovered value.
func (c *Client) SetContextSize(n int) {
	if n <= 0 {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.ctxSize = n
	c.explicitlySetContextSize = true
}

// IsContextSizeExplicit reports whether the context window came from
// SetContextSize (an explicit models[].context-size-tokens declaration)
// rather than from backend discovery. Tests use it to pin the
// discovery-does-not-clobber invariant.
func (c *Client) IsContextSizeExplicit() bool {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.explicitlySetContextSize
}

func (c *Client) IsLlamaCPP() bool {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.backend == BackendLlamaCPP
}

func (c *Client) SupportsVision() bool {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.cfg.EnableImages || c.supportsVision
}

// withLlamaTelemetry asks llama-server to report its own speed numbers on every
// streamed chunk (timings) and its progress through the prompt (prompt_progress).
// Only llama.cpp backends get these fields. Values the caller already set win,
// and the caller's map is never modified.
func withLlamaTelemetry(extra map[string]any) map[string]any {
	out := make(map[string]any, len(extra)+2)
	out["timings_per_token"] = true
	out["return_progress"] = true
	for k, v := range extra {
		out[k] = v
	}
	return out
}

func (c *Client) marshalFlattened(req ChatCompletionRequest) ([]byte, error) {
	// Marshal the request normally first
	raw, err := json.Marshal(req)
	if err != nil {
		return nil, err
	}

	// Unmarshal into a map
	var m map[string]any
	if err := json.Unmarshal(raw, &m); err != nil {
		return nil, err
	}

	// Move everything from extra_body to the root
	if extra, ok := m["extra_body"].(map[string]any); ok {
		for k, v := range extra {
			m[k] = v
		}
		// Remove the extra_body field
		delete(m, "extra_body")
	}

	return json.Marshal(m)
}

// StatusError is a non-2xx HTTP response returned by the LLM server.
// It is errors.As-able so callers can classify retryability by status code.
// When the provider's JSON error body includes error.type / error.code, they
// are preserved in Type and Code (the code may be a string or a number) for
// retry classification and incident diagnosis.
type StatusError struct {
	StatusCode int
	Status     string // e.g. "500 Internal Server Error"
	// Body is the diagnostic response body: the provider's error.message when
	// the body is a JSON API error, otherwise a bounded, sanitized text
	// fallback. It is truncated to at most 1024 bytes (rune-safe).
	Body string
	// RetryAfter is the delay requested by the server via the Retry-After
	// header (delta-seconds or HTTP-date form), 0 when absent or invalid.
	// The executor honors it as a floor for the retry backoff.
	RetryAfter time.Duration
	Code       any    // provider error code (JSON error.code), if provided
	Type       string // provider error type (JSON error.type), if provided
}

// Error renders the same messages the previous fmt.Errorf calls produced,
// so logs and tests that match on the text keep working:
// "API error (%d): %s" when a body/message is available, "status: %d" otherwise.
func (e *StatusError) Error() string {
	if e.Body != "" {
		return fmt.Sprintf("API error (%d): %s", e.StatusCode, e.Body)
	}
	return fmt.Sprintf("status: %d", e.StatusCode)
}

// ErrContextExceeded is the stable sentinel carried by every API error whose
// status AND body identify deterministic context exhaustion: the conversation
// (history + tools + system prompt) does not fit the model's context window,
// so resending the identical request can never succeed — the same fail-fast
// contract as ErrPayloadTooLarge, at the token level instead of the byte
// level. Unlike a 413 (the BODY was too big), the conversation can shrink:
// the executor's context guard runs the session compactor and retries once,
// so the error is terminal for the retry tiers but recoverable for the run.
// Callers classify with errors.Is anywhere in the wrap chain.
var ErrContextExceeded = errors.New("context exceeded")

// ContextExceededGuidance is the actionable message rendered for
// context-exhaustion failures. When no compactor is installed (or a run
// freed nothing) the executor surfaces this text verbatim; the TUI mirrors
// it in the transcript's context-limit card.
const ContextExceededGuidance = "the conversation exceeded this model's context window: late could not recover it automatically — start a new session with /new"

// contextExceededPatterns are the provider error signatures for deterministic
// context exhaustion, matched case-insensitively as substrings of the error
// body: OpenAI's "context_length_exceeded" code, Anthropic's "prompt is too
// long", llama.cpp/Ollama's "context window"/"context size", Gemini's "input
// token count", DeepSeek's "reduce the length of the messages", and the
// generic "too many tokens"/"input length exceeds".
var contextExceededPatterns = []string{
	"context_length_exceeded",
	"maximum context length",
	"prompt is too long",
	"context window",
	"too many tokens",
	"input token count",
	"input length exceeds",
	"context size",
	"reduce the length",
}

// isContextExceededBody reports whether a provider error body names context
// exhaustion. Matching is a case-insensitive substring scan over the
// (already bounded and sanitized) body text — the bodies are short, so the
// linear scan costs nothing compared to the network round trip.
func isContextExceededBody(body string) bool {
	if body == "" {
		return false
	}
	lower := strings.ToLower(body)
	for _, pattern := range contextExceededPatterns {
		if strings.Contains(lower, pattern) {
			return true
		}
	}
	return false
}

// ContextExceededError marks an API response as deterministic context
// exhaustion. It wraps the underlying StatusError so errors.As still recovers
// the status/body/code details, and it carries ErrContextExceeded so
// errors.Is classifies it anywhere in the executor's "stream error: %w" wrap
// chain. Its Error text is the actionable guidance (what happened and the
// recovery steps), with the provider's raw body appended for diagnostics.
type ContextExceededError struct {
	Status *StatusError
	// Reason names the detection path for diagnostics ("http 400", "http
	// 413", "finish_reason=length"). It is bookkeeping, not rendered text.
	Reason string
}

func (e *ContextExceededError) Error() string {
	if e.Status != nil && e.Status.Body != "" {
		return ContextExceededGuidance + " (provider: " + e.Status.Body + ")"
	}
	return ContextExceededGuidance
}

// Unwrap exposes both the sentinel (for errors.Is classification) and the
// underlying StatusError (for errors.As recovery of StatusCode/Body/Type).
func (e *ContextExceededError) Unwrap() []error {
	return []error{ErrContextExceeded, e.Status}
}

// statusReportsContextExhaustion decides whether a non-200 response is
// deterministic context exhaustion. Status-only matching is deliberately
// narrow: a bare 400/413 says nothing about WHY the request was rejected
// (OpenAI returns 400 for malformed tool arguments too), so the provider's
// body must name the limit — and only on 400/413, where a body naming the
// limit IS the verdict. A 429 is throttle semantics by definition: its body
// naming generic token phrases ("too many tokens") overwhelmingly means a
// tokens-per-minute/quota bucket, which is retryable and carries a
// Retry-After, so classifying it as deterministic exhaustion would skip
// retries that would have succeeded. A 429 that is genuinely context
// exhaustion signals it through OpenAI's "context_length_exceeded" error
// CODE, which stays recognized below (rate-limit status, body-level
// meaning — hard failure, never spins the infra budget).
func statusReportsContextExhaustion(status int, body string, code any) bool {
	if isContextExceededBody(body) {
		switch status {
		case http.StatusBadRequest, http.StatusRequestEntityTooLarge:
			return true
		}
		return false
	}
	if status == http.StatusTooManyRequests && code != nil && strings.Contains(strings.ToLower(fmt.Sprint(code)), "context_length_exceeded") {
		return true
	}
	return false
}

// StreamInterruptedError reports a transport failure while reading a
// 200-OK response body mid-stream: connection reset, HTTP/2 RST_STREAM
// or GOAWAY, truncated body. The server already accepted the request,
// so the failure is infrastructure, not the request's content.
type StreamInterruptedError struct {
	Err error // underlying transport error (e.g. http2 StreamError)
}

func (e *StreamInterruptedError) Error() string {
	return fmt.Sprintf("stream interrupted: %v", e.Err)
}

func (e *StreamInterruptedError) Unwrap() error { return e.Err }

// BodyTooLargeError reports a 200 response body that exceeded
// maxCompletionBodyBytes: the bounded read stops one byte past the cap
// before decoding, so the failure is diagnosed as size instead of surfacing
// as a confusing "unexpected end of JSON input" parse error. It is
// errors.As-able in the style of StatusError. It is not retryable: the same
// request would produce the same oversized response.
type BodyTooLargeError struct {
	Limit int64 // the body cap (in bytes) that the response exceeded
}

func (e *BodyTooLargeError) Error() string {
	return fmt.Sprintf("response body too large (> %d bytes)", e.Limit)
}

const (
	// maxErrorBodyBytes bounds how much of an error response body is read
	// before parsing: a hostile or broken server can send arbitrarily large
	// bodies, and slurping one whole could exhaust memory.
	maxErrorBodyBytes = 8192
	// maxErrorMessageBytes bounds the diagnostic text stored on StatusError,
	// for both the structured JSON message and the sanitized text fallback.
	maxErrorMessageBytes = 1024
	// maxCompletionBodyBytes bounds a non-streaming 200 response body before
	// decoding, mirroring the error-path bound above: a broken or hostile
	// server streaming an unbounded success body must not be able to exhaust
	// memory through the decoder. 8 MiB is generous — far above any real
	// completion response.
	maxCompletionBodyBytes = 8 << 20
	// utf8BOM is the UTF-8 byte order mark. Some gateways and proxies glue
	// it to response bodies; encoding/json rejects it outright, so it is
	// stripped before decoding. (Written as an escape: the character itself
	// is invisible.)
	utf8BOM = "\ufeff"
)

// formatError converts a non-2xx response into a *StatusError. The error body
// is read exactly once, bounded by maxErrorBodyBytes: a decoder that consumes
// bytes before failing would lose them, and an unbounded read could exhaust
// memory on a hostile server. When the body is a JSON API error, its message,
// type, and code are preserved; otherwise a bounded, sanitized text fallback
// keeps plain-text and HTML failures diagnosable. A Retry-After header
// (delta-seconds or HTTP-date form) is captured so the retry executor can
// honor the server's requested pacing.
func (c *Client) formatError(resp *http.Response) error {
	se := &StatusError{
		StatusCode: resp.StatusCode,
		Status:     resp.Status,
	}
	// Read the error body once, bounded. Read errors are best-effort: the
	// body is treated as empty so the status is still reported.
	body, _ := io.ReadAll(io.LimitReader(resp.Body, maxErrorBodyBytes))
	var apiErr APIErrorResponse
	if err := json.Unmarshal(body, &apiErr); err == nil {
		// Preserve provider error type/code when present; zero values stay unset.
		if apiErr.Error.Type != "" {
			se.Type = apiErr.Error.Type
		}
		if apiErr.Error.Code != nil {
			se.Code = apiErr.Error.Code
		}
		if apiErr.Error.Message != "" {
			se.Body = truncateErrorText(apiErr.Error.Message, maxErrorMessageBytes)
		} else {
			// JSON body without a structured message: fall back to the
			// sanitized text so something is still diagnosable.
			se.Body = sanitizeErrorText(string(body), maxErrorMessageBytes)
		}
	} else {
		// Structured message unavailable: bounded, sanitized text fallback
		// so plain-text/HTML failures are still diagnosable.
		se.Body = sanitizeErrorText(string(body), maxErrorMessageBytes)
	}
	if ra := parseRetryAfter(resp.Header.Get("Retry-After")); ra > 0 {
		se.RetryAfter = ra
	}
	// Body-level context-exhaustion detection: a 400/413/429 whose body
	// names the token limit is deterministic context exhaustion, not a
	// transient rejection — the sentinel drives the executor's compaction+
	// retry safeguard and fails fast on every stream-retry tier instead of
	// burning a budget on a request that can never fit.
	if statusReportsContextExhaustion(resp.StatusCode, se.Body, se.Code) {
		return &ContextExceededError{
			Status: se,
			Reason: "http " + strconv.Itoa(resp.StatusCode),
		}
	}
	return se
}

// parseRetryAfter parses a Retry-After header value in either delta-seconds
// ("2") or HTTP-date ("Wed, 21 Oct 2015 07:28:00 GMT") form. Empty, invalid,
// and non-positive values yield 0, which callers treat as "no requested
// delay"; HTTP dates are measured against the current time.
func parseRetryAfter(v string) time.Duration {
	return parseRetryAfterAt(v, time.Now())
}

// parseRetryAfterAt is parseRetryAfter with an injectable clock so the
// HTTP-date form can be tested deterministically.
func parseRetryAfterAt(v string, now time.Time) time.Duration {
	v = strings.TrimSpace(v)
	if v == "" {
		return 0
	}
	if secs, err := strconv.Atoi(v); err == nil {
		if secs <= 0 {
			return 0
		}
		return time.Duration(secs) * time.Second
	}
	if date, err := http.ParseTime(v); err == nil {
		// Delay until the requested instant; 0 when it already passed.
		if d := date.Sub(now); d > 0 {
			return d
		}
		return 0
	}
	return 0
}

// sanitizeErrorText turns an arbitrary error body (plain text, HTML, binary
// junk) into a bounded diagnostic string: \r is dropped, control characters
// other than \n and \t are stripped, and runs of whitespace (including
// newlines and tabs) collapse to a single space, so the result is effectively
// single-line. It is trimmed and then truncated to at most limit bytes
// (rune-safe).
func sanitizeErrorText(s string, limit int) string {
	var b strings.Builder
	b.Grow(len(s))
	lastSpace := false
	for _, r := range s {
		if r == '\r' {
			continue
		}
		if unicode.IsControl(r) && r != '\n' && r != '\t' {
			continue
		}
		if unicode.IsSpace(r) {
			if !lastSpace {
				b.WriteRune(' ')
				lastSpace = true
			}
			continue
		}
		lastSpace = false
		b.WriteRune(r)
	}
	return truncateErrorText(strings.TrimSpace(b.String()), limit)
}

// truncateErrorText limits s to at most limit bytes without splitting a
// multi-byte rune: when limit falls inside a rune, the cut moves back to the
// start of that rune.
func truncateErrorText(s string, limit int) string {
	if limit <= 0 {
		return ""
	}
	if len(s) <= limit {
		return s
	}
	cut := limit
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut]
}

func (c *Client) APIKey() string {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.cfg.APIKey
}

func (c *Client) HTTPClient() *http.Client {
	return c.httpClient
}

func (c *Client) LogitBias() map[string]int {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.cfg.LogitBias
}

func (c *Client) SetLogitBias(bias map[string]int) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.cfg.LogitBias = bias
}

// MergeLogitBiases merges dynamic biases with user overrides.
// User overrides take precedence over dynamic defaults on key collisions.
func MergeLogitBiases(defaults, overrides map[string]int) map[string]int {
	if len(defaults) == 0 && len(overrides) == 0 {
		return nil
	}
	merged := make(map[string]int, len(defaults)+len(overrides))
	for k, v := range defaults {
		merged[k] = v
	}
	for k, v := range overrides {
		merged[k] = v
	}
	return merged
}

func (c *Client) mergeLogitBias(reqBias map[string]int) map[string]int {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return MergeLogitBiases(c.cfg.LogitBias, reqBias)
}
