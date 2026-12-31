package mcp

import (
	"bytes"
	"context"
	"fmt"
	"late/internal/common"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	sdkmcp "github.com/modelcontextprotocol/go-sdk/mcp"
)

// truncateOutput replicates the truncation logic in ToolAdapter.Execute so it
// can be tested independently without a live MCP server.
func truncateOutput(output string) string {
	const maxChars = 32768
	runes := []rune(output)
	if len(runes) > maxChars {
		return string(runes[:maxChars]) + "\n\n[... truncated, output exceeded limit ...]"
	}
	return output
}

func TestTruncateOutput_UnderLimit(t *testing.T) {
	input := strings.Repeat("a", 100)
	got := truncateOutput(input)
	if got != input {
		t.Errorf("expected output to pass through unchanged, got len=%d", len(got))
	}
}

func TestTruncateOutput_AtLimit(t *testing.T) {
	input := strings.Repeat("a", 32768)
	got := truncateOutput(input)
	if got != input {
		t.Errorf("expected output at exactly the limit to pass through unchanged")
	}
}

func TestTruncateOutput_OverLimit(t *testing.T) {
	input := strings.Repeat("a", 32769)
	got := truncateOutput(input)
	if !strings.HasSuffix(got, "\n\n[... truncated, output exceeded limit ...]") {
		t.Errorf("expected truncation marker at end of output, got: %q", got[len(got)-50:])
	}
	runes := []rune(got)
	// Should be exactly maxChars runes plus the marker
	marker := "\n\n[... truncated, output exceeded limit ...]"
	content := string(runes[:len(runes)-len([]rune(marker))])
	if len([]rune(content)) != 32768 {
		t.Errorf("expected 32768 content runes before marker, got %d", len([]rune(content)))
	}
}

// TestTruncateOutput_MultibyteUTF8 verifies that truncation never splits a
// multi-byte UTF-8 character. Each '日' is 3 bytes; byte-slicing at 32768
// would produce invalid UTF-8 if the boundary falls inside a character.
func TestTruncateOutput_MultibyteUTF8(t *testing.T) {
	// Build a string of 32769 Japanese characters (each 3 bytes = 98307 bytes total).
	input := strings.Repeat("日", 32769)
	got := truncateOutput(input)

	// Must be valid UTF-8
	if !strings.ContainsRune(got, '日') {
		t.Error("truncated output contains no valid Japanese characters")
	}

	// The truncated portion must end with the marker, not a broken character
	if !strings.HasSuffix(got, "\n\n[... truncated, output exceeded limit ...]") {
		t.Error("expected truncation marker after multi-byte content")
	}

	// Verify the result decodes cleanly — if any rune is utf8.RuneError it was split
	for i, r := range got {
		if r == '\uFFFD' {
			t.Errorf("invalid UTF-8 rune at position %d — character was split at boundary", i)
			break
		}
	}
}

func TestToolAdapterName_WithServerName(t *testing.T) {
	adapter := &ToolAdapter{
		mcpTool:    &sdkmcp.Tool{Name: "list_files"},
		serverName: "graph-rag",
	}
	want := "graph-rag__list_files"
	if got := adapter.Name(); got != want {
		t.Errorf("Name() = %q, want %q", got, want)
	}
}

func TestToolAdapterName_WithInvalidChars(t *testing.T) {
	adapter := &ToolAdapter{
		mcpTool:    &sdkmcp.Tool{Name: "query:docs.v1"},
		serverName: "context.7",
	}
	want := "context_7__query_docs_v1"
	if got := adapter.Name(); got != want {
		t.Errorf("Name() = %q, want %q", got, want)
	}
}

func TestToolAdapterName_WithoutServerName(t *testing.T) {
	adapter := &ToolAdapter{
		mcpTool: &sdkmcp.Tool{Name: "list_files"},
	}
	want := "list_files"
	if got := adapter.Name(); got != want {
		t.Errorf("Name() = %q, want %q", got, want)
	}
}

func TestToolAdapterBareName(t *testing.T) {
	adapter := &ToolAdapter{
		mcpTool:    &sdkmcp.Tool{Name: "list_files"},
		serverName: "graph-rag",
	}
	want := "list_files"
	if got := adapter.BareName(); got != want {
		t.Errorf("BareName() = %q, want %q", got, want)
	}
}

// TestToolAdapterNameCollisionPrevention verifies that two MCP servers exposing
// a tool with the same bare name produce distinct registry keys.
func TestToolAdapterNameCollisionPrevention(t *testing.T) {
	a1 := &ToolAdapter{
		mcpTool:    &sdkmcp.Tool{Name: "list_files"},
		serverName: "graph-rag",
	}
	a2 := &ToolAdapter{
		mcpTool:    &sdkmcp.Tool{Name: "list_files"},
		serverName: "github",
	}
	if a1.Name() == a2.Name() {
		t.Errorf("two servers with the same bare tool name produced identical keys: %q", a1.Name())
	}
}

// TestBareNameDoesNotMatchNamespacedKey verifies that a legacy allowed_tools.json
// entry keyed by bare name ("list_files") does not match the namespaced key
// ("graph-rag__list_files"), so users are prompted for re-approval after upgrading.
func TestBareNameDoesNotMatchNamespacedKey(t *testing.T) {
	adapter := &ToolAdapter{
		mcpTool:    &sdkmcp.Tool{Name: "list_files"},
		serverName: "graph-rag",
	}

	// Simulate what LoadAllAllowedTools would return for an old config.
	legacyAllowed := map[string]bool{
		"list_files": true,
	}

	if legacyAllowed[adapter.Name()] {
		t.Errorf("legacy bare-name entry %q should not match namespaced key %q", "list_files", adapter.Name())
	}
}

func TestAssignToolNames_DeterministicOrderingAndCollisionSuffix(t *testing.T) {
	c := NewClient()

	// Server 1
	a1 := &ToolAdapter{
		mcpTool:    &sdkmcp.Tool{Name: "run"},
		serverName: "server.a",
	}
	c.assignToolNames("server.a", []*ToolAdapter{a1})
	c.tools[a1.Name()] = a1

	// Server 2 whose sanitized name collides with server 1 ("server_a__run")
	a2 := &ToolAdapter{
		mcpTool:    &sdkmcp.Tool{Name: "run"},
		serverName: "server_a",
	}
	c.assignToolNames("server_a", []*ToolAdapter{a2})

	if a1.Name() != "server_a__run" {
		t.Errorf("expected first tool to keep base name, got %q", a1.Name())
	}
	if a2.Name() == a1.Name() {
		t.Errorf("colliding tool must be disambiguated")
	}
	if !strings.HasPrefix(a2.Name(), "server_a__run-") {
		t.Errorf("expected hash suffix on colliding tool, got %q", a2.Name())
	}

	// Must be endpoint-safe [A-Za-z0-9_-]
	for _, r := range a2.Name() {
		if !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '_' || r == '-') {
			t.Errorf("tool name contains invalid character %q: %q", r, a2.Name())
		}
	}
}

func TestGetTools_Sorted(t *testing.T) {
	c := NewClient()
	c.tools["z_tool"] = &ToolAdapter{name: "z_tool"}
	c.tools["a_tool"] = &ToolAdapter{name: "a_tool"}
	c.tools["m_tool"] = &ToolAdapter{name: "m_tool"}

	tools := c.GetTools()
	if len(tools) != 3 {
		t.Fatalf("expected 3 tools, got %d", len(tools))
	}
	if tools[0].Name() != "a_tool" || tools[1].Name() != "m_tool" || tools[2].Name() != "z_tool" {
		t.Errorf("GetTools() not sorted alphabetically: %v, %v, %v", tools[0].Name(), tools[1].Name(), tools[2].Name())
	}
}

func TestStreamableHTTP_SendsConfiguredHeaders(t *testing.T) {
	t.Setenv("TEST_MCP_BEARER", "tok-123")

	srv := sdkmcp.NewServer(&sdkmcp.Implementation{Name: "remote", Version: "1"}, nil)
	type input struct {
		Q string `json:"q"`
	}
	sdkmcp.AddTool(srv, &sdkmcp.Tool{Name: "ping", Description: "Ping"}, func(_ context.Context, _ *sdkmcp.CallToolRequest, in input) (*sdkmcp.CallToolResult, any, error) {
		return &sdkmcp.CallToolResult{Content: []sdkmcp.Content{&sdkmcp.TextContent{Text: "pong " + in.Q}}}, nil, nil
	})
	handler := sdkmcp.NewStreamableHTTPHandler(func(*http.Request) *sdkmcp.Server { return srv }, &sdkmcp.StreamableHTTPOptions{Stateless: true})
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer tok-123" || r.Header.Get("X-Custom") != "yes" {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		handler.ServeHTTP(w, r)
	}))
	defer ts.Close()

	c := NewClient()
	defer c.Close()

	cfg := &MCPConfig{McpServers: map[string]MCPServer{
		"remote": {
			URL:           ts.URL,
			TransportType: "streamable-http",
			Headers: map[string]string{
				"Authorization": "Bearer ${TEST_MCP_BEARER}",
				"X-Custom":      "yes",
			},
		},
	}}
	if err := c.ConnectFromConfig(context.Background(), cfg); err != nil {
		t.Fatalf("ConnectFromConfig failed: %v", err)
	}
	// Verify ConnectFromConfig did not mutate the caller's map in place.
	if cfg.McpServers["remote"].Headers["Authorization"] != "Bearer ${TEST_MCP_BEARER}" {
		t.Fatalf("caller Headers map mutated: %q", cfg.McpServers["remote"].Headers["Authorization"])
	}
	tool := c.GetTool("remote__ping")
	if tool == nil {
		t.Fatalf("expected tool remote__ping, got %v", c.GetTools())
	}
	out, err := tool.Execute(context.Background(), []byte(`{"q":"ok"}`))
	if err != nil {
		t.Fatalf("Execute failed: %v", err)
	}
	if out != "pong ok" {
		t.Fatalf("output = %q, want %q", out, "pong ok")
	}
}

func TestHeaderRoundTripper_OriginBound(t *testing.T) {
	var gotAuth string
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth = r.Header.Get("Authorization")
		w.WriteHeader(http.StatusOK)
	}))
	defer other.Close()

	client, err := httpClientWithHeaders("https://allowed.example.com/mcp", map[string]string{"Authorization": "Bearer secret"})
	if err != nil {
		t.Fatal(err)
	}
	resp, err := client.Get(other.URL)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if gotAuth != "" {
		t.Fatalf("leaked Authorization header to different origin: %q", gotAuth)
	}
}

func TestMCPServerEqual_Headers(t *testing.T) {
	a := MCPServer{URL: "https://example.com/mcp", TransportType: "streamable-http", Headers: map[string]string{"Authorization": "Bearer a"}}
	b := MCPServer{URL: "https://example.com/mcp", TransportType: "streamable-http", Headers: map[string]string{"Authorization": "Bearer b"}}
	if mcpServerEqual(a, b) {
		t.Fatal("expected servers with different headers not to be equal")
	}
	b.Headers["Authorization"] = "Bearer a"
	if !mcpServerEqual(a, b) {
		t.Fatal("expected servers with identical headers to be equal")
	}
}

// newImageToolHarness spins up a stateless streamable-HTTP MCP server exposing
// a single "shot" tool whose result is produced by resultFn, connects a fresh
// Client to it, and returns the registered *ToolAdapter. The httptest server
// and the MCP session are torn down via t.Cleanup, so each calling test stays
// hermetic.
func newImageToolHarness(t *testing.T, resultFn func() (*sdkmcp.CallToolResult, error)) *ToolAdapter {
	t.Helper()

	type input struct {
		Q string `json:"q"`
	}
	srv := sdkmcp.NewServer(&sdkmcp.Implementation{Name: "remote", Version: "1"}, nil)
	sdkmcp.AddTool(srv, &sdkmcp.Tool{Name: "shot", Description: "Take a screenshot"}, func(_ context.Context, _ *sdkmcp.CallToolRequest, _ input) (*sdkmcp.CallToolResult, any, error) {
		res, err := resultFn()
		if err != nil {
			return nil, nil, err
		}
		return res, nil, nil
	})
	handler := sdkmcp.NewStreamableHTTPHandler(func(*http.Request) *sdkmcp.Server { return srv }, &sdkmcp.StreamableHTTPOptions{Stateless: true})
	ts := httptest.NewServer(handler)
	t.Cleanup(ts.Close)

	c := NewClient()
	t.Cleanup(func() { _ = c.Close() })

	cfg := &MCPConfig{McpServers: map[string]MCPServer{
		"remote": {
			URL:           ts.URL,
			TransportType: "streamable-http",
		},
	}}
	if err := c.ConnectFromConfig(context.Background(), cfg); err != nil {
		t.Fatalf("ConnectFromConfig failed: %v", err)
	}
	tool := c.GetTool("remote__shot")
	if tool == nil {
		t.Fatalf("expected tool remote__shot, got %v", c.GetTools())
	}
	adapter, ok := tool.(*ToolAdapter)
	if !ok {
		t.Fatalf("expected *ToolAdapter, got %T", tool)
	}
	return adapter
}

// TestToolAdapter_ImageContentBecomesImageRef verifies that an MCP
// ImageContent block is lifted out of the text channel into a
// common.ImageRef carrying the raw (already base64-decoded) bytes, and that no
// "[Image: <mime>]" text stub is left behind.
func TestToolAdapter_ImageContentBecomesImageRef(t *testing.T) {
	raw := []byte{0x89, 'P', 'N', 'G', 0x00, 0x01}

	adapter := newImageToolHarness(t, func() (*sdkmcp.CallToolResult, error) {
		return &sdkmcp.CallToolResult{Content: []sdkmcp.Content{
			&sdkmcp.TextContent{Text: "shot taken"},
			&sdkmcp.ImageContent{MIMEType: "image/png", Data: raw},
		}}, nil
	})

	out, err := adapter.ExecuteWithImages(context.Background(), []byte(`{"q":"go"}`))
	if err != nil {
		t.Fatalf("ExecuteWithImages failed: %v", err)
	}

	if out.Text != "shot taken" {
		t.Errorf("out.Text = %q, want %q", out.Text, "shot taken")
	}
	if strings.Contains(out.Text, "[Image:") {
		t.Errorf("out.Text = %q, must not contain an [Image: ...] stub", out.Text)
	}
	if len(out.Images) != 1 {
		t.Fatalf("len(out.Images) = %d, want 1", len(out.Images))
	}
	if !bytes.Equal(out.Images[0].Data, raw) {
		t.Errorf("out.Images[0].Data = % x, want raw bytes % x (not base64 text)", out.Images[0].Data, raw)
	}
	if out.Images[0].Mime != "image/png" {
		t.Errorf("out.Images[0].Mime = %q, want %q", out.Images[0].Mime, "image/png")
	}
}

// TestToolAdapter_OversizedImageIsSkipped verifies that an image larger than
// common.MaxImageBytes is dropped from the image channel and reported in the
// text channel instead.
func TestToolAdapter_OversizedImageIsSkipped(t *testing.T) {
	big := make([]byte, common.MaxImageBytes+1)

	adapter := newImageToolHarness(t, func() (*sdkmcp.CallToolResult, error) {
		return &sdkmcp.CallToolResult{Content: []sdkmcp.Content{
			&sdkmcp.ImageContent{MIMEType: "image/png", Data: big},
		}}, nil
	})

	out, err := adapter.ExecuteWithImages(context.Background(), []byte(`{"q":"go"}`))
	if err != nil {
		t.Fatalf("ExecuteWithImages failed: %v", err)
	}

	if len(out.Images) != 0 {
		t.Fatalf("len(out.Images) = %d, want 0 for an oversized image", len(out.Images))
	}
	// Refusals use the session layer's vocabulary: [image not attached: <label>: <reason>].
	// The label is numbered by the accepted count, so the refused image is "tool (1)".
	want := fmt.Sprintf("[image not attached: %s (1): %d bytes exceeds the %d byte limit]", adapter.Name(), len(big), common.MaxImageBytes)
	if !strings.Contains(out.Text, want) {
		t.Errorf("out.Text = %q, want it to contain %q", out.Text, want)
	}
	if n := strings.Count(out.Text, "[image not attached"); n != 1 {
		t.Errorf("refusal note appears %d times in out.Text, want exactly 1: %q", n, out.Text)
	}
}

// TestToolAdapter_SkippedImageDoesNotBurnOrdinal verifies that labels are
// numbered by the ACCEPTED count: a refused image is not retained, so the
// next valid image is "tool (1)" rather than "tool (2)" with no "(1)" ever
// having existed.
func TestToolAdapter_SkippedImageDoesNotBurnOrdinal(t *testing.T) {
	big := make([]byte, common.MaxImageBytes+1)
	small := []byte{0x89, 'P', 'N', 'G', 0x07}

	adapter := newImageToolHarness(t, func() (*sdkmcp.CallToolResult, error) {
		return &sdkmcp.CallToolResult{Content: []sdkmcp.Content{
			&sdkmcp.ImageContent{MIMEType: "image/png", Data: big},
			&sdkmcp.ImageContent{MIMEType: "image/png", Data: small},
		}}, nil
	})

	out, err := adapter.ExecuteWithImages(context.Background(), []byte(`{"q":"go"}`))
	if err != nil {
		t.Fatalf("ExecuteWithImages failed: %v", err)
	}

	if len(out.Images) != 1 {
		t.Fatalf("len(out.Images) = %d, want 1 (only the oversized image is refused)", len(out.Images))
	}
	if want := adapter.Name() + " (1)"; out.Images[0].Name != want {
		t.Errorf("out.Images[0].Name = %q, want %q (a refused image must not burn an ordinal)", out.Images[0].Name, want)
	}
	want := fmt.Sprintf("[image not attached: %s (1): ", adapter.Name())
	if !strings.Contains(out.Text, want) {
		t.Errorf("out.Text = %q, want it to contain %q", out.Text, want)
	}
}

// TestToolAdapter_ImagesCappedPerResult verifies that a single result
// returning more than common.MaxImagesPerSession images is capped at that
// many, that the retained refs are numbered 1..N in arrival order, and that
// the drops are reported in a single note in the text channel.
func TestToolAdapter_ImagesCappedPerResult(t *testing.T) {
	const total = common.MaxImagesPerSession + 2

	adapter := newImageToolHarness(t, func() (*sdkmcp.CallToolResult, error) {
		content := make([]sdkmcp.Content, 0, total)
		for i := 0; i < total; i++ {
			// Distinct tiny payloads so a duplicate-append bug is visible.
			content = append(content, &sdkmcp.ImageContent{
				MIMEType: "image/png",
				Data:     []byte{0x89, 'P', 'N', 'G', byte(i)},
			})
		}
		return &sdkmcp.CallToolResult{Content: content}, nil
	})

	out, err := adapter.ExecuteWithImages(context.Background(), []byte(`{"q":"go"}`))
	if err != nil {
		t.Fatalf("ExecuteWithImages failed: %v", err)
	}

	if len(out.Images) != common.MaxImagesPerSession {
		t.Fatalf("len(out.Images) = %d, want %d", len(out.Images), common.MaxImagesPerSession)
	}
	want := fmt.Sprintf("[image not attached: %d image(s) dropped: a single result can carry at most %d images]",
		total-common.MaxImagesPerSession, common.MaxImagesPerSession)
	if !strings.Contains(out.Text, want) {
		t.Errorf("out.Text = %q, want it to contain %q", out.Text, want)
	}
	// One note per result, not one per dropped image.
	if n := strings.Count(out.Text, "[image not attached"); n != 1 {
		t.Errorf("dropped-count note appears %d times in out.Text, want exactly 1: %q", n, out.Text)
	}
	for i, img := range out.Images {
		if wantName := fmt.Sprintf("%s (%d)", adapter.Name(), i+1); img.Name != wantName {
			t.Errorf("out.Images[%d].Name = %q, want %q", i, img.Name, wantName)
		}
		if got := img.Data[len(img.Data)-1]; got != byte(i) {
			t.Errorf("out.Images[%d] payload tail = %d, want %d", i, got, byte(i))
		}
	}
}

// TestToolAdapter_MultipleImagesNumberedInOrder verifies that several image
// blocks in one result are numbered sequentially in the order they arrive.
func TestToolAdapter_MultipleImagesNumberedInOrder(t *testing.T) {
	first := []byte{0x89, 'P', 'N', 'G', 0x01}
	second := []byte{0xFF, 0xD8, 0xFF, 0x02}

	adapter := newImageToolHarness(t, func() (*sdkmcp.CallToolResult, error) {
		return &sdkmcp.CallToolResult{Content: []sdkmcp.Content{
			&sdkmcp.ImageContent{MIMEType: "image/png", Data: first},
			&sdkmcp.ImageContent{MIMEType: "image/jpeg", Data: second},
		}}, nil
	})

	out, err := adapter.ExecuteWithImages(context.Background(), []byte(`{"q":"go"}`))
	if err != nil {
		t.Fatalf("ExecuteWithImages failed: %v", err)
	}

	if len(out.Images) != 2 {
		t.Fatalf("len(out.Images) = %d, want 2", len(out.Images))
	}
	if want := adapter.Name() + " (1)"; out.Images[0].Name != want {
		t.Errorf("out.Images[0].Name = %q, want %q", out.Images[0].Name, want)
	}
	if want := adapter.Name() + " (2)"; out.Images[1].Name != want {
		t.Errorf("out.Images[1].Name = %q, want %q", out.Images[1].Name, want)
	}
	if !bytes.Equal(out.Images[0].Data, first) {
		t.Errorf("out.Images[0].Data = % x, want % x", out.Images[0].Data, first)
	}
	if !bytes.Equal(out.Images[1].Data, second) {
		t.Errorf("out.Images[1].Data = % x, want % x", out.Images[1].Data, second)
	}
	if out.Images[0].Mime != "image/png" || out.Images[1].Mime != "image/jpeg" {
		t.Errorf("mimes = %q, %q, want %q, %q", out.Images[0].Mime, out.Images[1].Mime, "image/png", "image/jpeg")
	}
}
