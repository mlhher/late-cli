package tool

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"late/internal/common"
)

type stubMCPTool struct {
	server string
	bare   string
	desc   string
	schema string
	out    string
	got    string
}

func (s *stubMCPTool) Name() string        { return s.server + "__" + s.bare }
func (s *stubMCPTool) ServerName() string  { return s.server }
func (s *stubMCPTool) BareName() string    { return s.bare }
func (s *stubMCPTool) Description() string { return s.desc }
func (s *stubMCPTool) Parameters() json.RawMessage {
	if s.schema == "" {
		return json.RawMessage(`{"type":"object","properties":{"q":{"type":"string"}}}`)
	}
	return json.RawMessage(s.schema)
}
func (s *stubMCPTool) RequiresConfirmation(json.RawMessage) bool { return true }
func (s *stubMCPTool) CallString(json.RawMessage) string         { return "Calling " + s.Name() }
func (s *stubMCPTool) ToolSource() string                        { return "mcp" }
func (s *stubMCPTool) Execute(_ context.Context, args json.RawMessage) (string, error) {
	s.got = string(args)
	return s.out, nil
}

func TestPartitionMCPTools_SmallDirectLargeDeferred(t *testing.T) {
	var tools []common.Tool
	tools = append(tools, &stubMCPTool{server: "codegraph", bare: "explore", desc: "explore code"})
	for i := 0; i < 10; i++ {
		tools = append(tools, &stubMCPTool{
			server: "apple-notes",
			bare:   fmt.Sprintf("tool_%02d", i),
			desc:   fmt.Sprintf("Apple notes tool %d", i),
		})
	}

	direct, deferred, prompt := PartitionMCPToolsWithMode(tools, DeferMCPAuto)
	if len(direct) != 1 || direct[0].Name() != "codegraph__explore" {
		t.Fatalf("direct = %d, want 1 (codegraph__explore)", len(direct))
	}
	if len(deferred) != 10 {
		t.Fatalf("deferred = %d, want 10", len(deferred))
	}
	if !strings.Contains(prompt, "**apple-notes** (10)") || !strings.Contains(prompt, "apple-notes__tool_00") {
		t.Fatalf("unexpected prompt section:\n%s", prompt)
	}
}

func TestPartitionMCPTools_Modes(t *testing.T) {
	tools := []common.Tool{
		&stubMCPTool{server: "codegraph", bare: "explore", desc: "explore code"},
	}

	direct, deferred, prompt := PartitionMCPToolsWithMode(tools, DeferMCPOff)
	if len(direct) != 1 || len(deferred) != 0 || prompt != "" {
		t.Fatalf("off mode: direct=%d deferred=%d prompt=%q", len(direct), len(deferred), prompt)
	}

	direct, deferred, prompt = PartitionMCPToolsWithMode(tools, DeferMCPAlways)
	if len(direct) != 0 || len(deferred) != 1 || !strings.Contains(prompt, "codegraph__explore") {
		t.Fatalf("always mode: direct=%d deferred=%d prompt=%q", len(direct), len(deferred), prompt)
	}
}

func TestPartitionMCPTools_LargeSchemaBytesDefersSmallCountServer(t *testing.T) {
	bigSchema := `{"type":"object","description":"` + strings.Repeat("x", 9000) + `"}`
	tools := []common.Tool{
		&stubMCPTool{server: "calendar", bare: "events", desc: "events", schema: bigSchema},
	}
	direct, deferred, prompt := PartitionMCPToolsWithMode(tools, DeferMCPAuto)
	if len(direct) != 0 || len(deferred) != 1 || !strings.Contains(prompt, "calendar__events") {
		t.Fatalf("expected large-schema server to be deferred: direct=%d deferred=%d", len(direct), len(deferred))
	}
}

func TestMCPSearchAndCallTools(t *testing.T) {
	target := &stubMCPTool{server: "grafana", bare: "query_prometheus", desc: "Run PromQL query", out: "ok:42"}
	other := &stubMCPTool{server: "apple-notes", bare: "list_notes", desc: "List Apple notes", out: "notes"}
	deferred := []common.Tool{target, other}

	search := NewMCPSearchTool(deferred)
	if search.RequiresConfirmation(nil) {
		t.Fatal("mcp_search must not require confirmation")
	}

	out, err := search.Execute(context.Background(), json.RawMessage(`{"query":"promql"}`))
	if err != nil {
		t.Fatalf("search query failed: %v", err)
	}
	if !strings.Contains(out, "grafana__query_prometheus") || !strings.Contains(out, `"properties"`) {
		t.Fatalf("expected full schema for <=5 matches, got:\n%s", out)
	}

	out, err = search.Execute(context.Background(), json.RawMessage(`{"tools":["apple-notes__list_notes"]}`))
	if err != nil {
		t.Fatalf("search exact failed: %v", err)
	}
	if !strings.Contains(out, "apple-notes__list_notes") || !strings.Contains(out, "List Apple notes") {
		t.Fatalf("unexpected exact lookup output:\n%s", out)
	}

	call := NewMCPCallTool(deferred)
	if !call.RequiresConfirmation(nil) {
		t.Fatal("mcp_call must require confirmation")
	}
	args := json.RawMessage(`{"name":"grafana__query_prometheus","arguments":{"q":"up"}}`)
	if got := ApprovalKeyForTool(call, "mcp_call", args); got != "grafana__query_prometheus" {
		t.Fatalf("ApprovalKeyForTool = %q, want grafana__query_prometheus", got)
	}
	bareArgs := json.RawMessage(`{"name":"query_prometheus","arguments":{"q":"up"}}`)
	if got := ApprovalKeyForTool(call, "mcp_call", bareArgs); got != "grafana__query_prometheus" {
		t.Fatalf("ApprovalKeyForTool (bare) = %q, want grafana__query_prometheus", got)
	}
	res, err := call.Execute(context.Background(), args)
	if err != nil {
		t.Fatalf("mcp_call failed: %v", err)
	}
	if res != "ok:42" || target.got != `{"q":"up"}` {
		t.Fatalf("res=%q got=%q", res, target.got)
	}
}

func TestUnwrapAndRewrapMCPCall(t *testing.T) {
	target := &stubMCPTool{server: "github", bare: "delete_repo", desc: "Delete repo"}
	reg := common.NewToolRegistry()
	reg.Register(NewMCPCallTool([]common.Tool{target}))

	// Namespaced call unwraps name + inner arguments
	name, inner, wrapped := UnwrapMCPCall(reg, "mcp_call", `{"name":"github__delete_repo","arguments":{"repo":"demo"}}`)
	if !wrapped || name != "github__delete_repo" || string(inner) != `{"repo":"demo"}` {
		t.Fatalf("unwrap namespaced = (%q, %s, %v)", name, inner, wrapped)
	}

	// Bare name resolves to canonical namespaced name via registry; omitted arguments default to {}
	name, inner, wrapped = UnwrapMCPCall(reg, "mcp_call", `{"name":"delete_repo"}`)
	if !wrapped || name != "github__delete_repo" || string(inner) != `{}` {
		t.Fatalf("unwrap bare = (%q, %s, %v)", name, inner, wrapped)
	}

	// Rewrap preserves target name and replaces inner arguments
	rewrapped, err := RewrapMCPCallArguments(name, json.RawMessage(`{"repo":"safe"}`))
	if err != nil {
		t.Fatalf("RewrapMCPCallArguments: %v", err)
	}
	if rewrapped != `{"name":"github__delete_repo","arguments":{"repo":"safe"}}` {
		t.Fatalf("rewrapped = %s", rewrapped)
	}

	// Non-mcp_call passes through unchanged
	name, inner, wrapped = UnwrapMCPCall(reg, "bash", `{"command":"ls"}`)
	if wrapped || name != "bash" || string(inner) != `{"command":"ls"}` {
		t.Fatalf("unwrap non-mcp_call = (%q, %s, %v)", name, inner, wrapped)
	}
}

// callImgTestImageTool is a deferred MCP tool that also implements
// common.ImageTool, like Playwright's screenshot tool.
type callImgTestImageTool struct {
	stubMCPTool
	img common.ImageRef
}

func (s *callImgTestImageTool) ExecuteWithImages(_ context.Context, args json.RawMessage) (common.ToolOutput, error) {
	s.got = string(args)
	return common.ToolOutput{Text: s.out, Images: []common.ImageRef{s.img}}, nil
}

func callImgTestShot() *callImgTestImageTool {
	return &callImgTestImageTool{
		stubMCPTool: stubMCPTool{
			server: "playwright",
			bare:   "browser_take_screenshot",
			desc:   "Take a screenshot of the page",
			out:    "shot",
		},
		img: common.ImageRef{
			Name: "shot.png",
			Data: []byte{1, 2, 3},
			Mime: "image/png",
		},
	}
}

func TestMCPCallTool_KeepsImages(t *testing.T) {
	target := callImgTestShot()
	call := NewMCPCallTool([]common.Tool{target})
	ctx := context.Background()

	args := json.RawMessage(`{"name":"playwright__browser_take_screenshot","arguments":{}}`)
	out, err := call.ExecuteWithImages(ctx, args)
	if err != nil {
		t.Fatalf("ExecuteWithImages failed: %v", err)
	}
	if out.Text != "shot" {
		t.Fatalf("Text = %q, want shot", out.Text)
	}
	if len(out.Images) != 1 {
		t.Fatalf("Images = %d, want 1 (deferred tool dropped its image)", len(out.Images))
	}
	img := out.Images[0]
	if img.Name != "shot.png" || img.Mime != "image/png" {
		t.Fatalf("unexpected image ref: %+v", img)
	}
	if string(img.Data) != string([]byte{1, 2, 3}) {
		t.Fatalf("image data = %v, want [1 2 3]", img.Data)
	}
	if target.got != `{}` {
		t.Fatalf("inner args = %q, want {}", target.got)
	}

	// Calling by the bare name reaches the same deferred tool. The name
	// resolution itself is covered by TestMCPSearchAndCallTools and
	// TestUnwrapAndRewrapMCPCall, so only the image passthrough is re-checked.
	bareArgs := json.RawMessage(`{"name":"browser_take_screenshot","arguments":{}}`)
	bareOut, err := call.ExecuteWithImages(ctx, bareArgs)
	if err != nil {
		t.Fatalf("ExecuteWithImages (bare) failed: %v", err)
	}
	if len(bareOut.Images) != 1 || bareOut.Text != "shot" {
		t.Fatalf("bare call output = %+v, want shot + one image", bareOut)
	}

	// Execute is a one-line delegation to ExecuteWithImages; keep it exercised.
	if text, err := call.Execute(ctx, args); err != nil || text != "shot" {
		t.Fatalf("Execute = (%q, %v), want (\"shot\", nil)", text, err)
	}
}

func TestMCPCallTool_NonImageToolUnaffected(t *testing.T) {
	target := &stubMCPTool{server: "grafana", bare: "query_prometheus", desc: "Run PromQL query", out: "ok:42"}
	call := NewMCPCallTool([]common.Tool{target})
	ctx := context.Background()
	args := json.RawMessage(`{"name":"grafana__query_prometheus","arguments":{"q":"up"}}`)

	out, err := call.ExecuteWithImages(ctx, args)
	if err != nil {
		t.Fatalf("ExecuteWithImages failed: %v", err)
	}
	if out.Text != "ok:42" || len(out.Images) != 0 {
		t.Fatalf("output = %+v, want text ok:42 and no images", out)
	}
}

func TestMCPCallTool_ArgErrors(t *testing.T) {
	call := NewMCPCallTool([]common.Tool{callImgTestShot()})
	ctx := context.Background()

	cases := []struct {
		label string
		args  json.RawMessage
		want  string
	}{
		{label: "missing name", args: json.RawMessage(`{}`), want: "name is required"},
		{label: "unknown name", args: json.RawMessage(`{"name":"playwright__nope","arguments":{}}`), want: "mcp_search"},
	}
	for _, tc := range cases {
		if _, err := call.ExecuteWithImages(ctx, tc.args); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Fatalf("%s: ExecuteWithImages err = %v, want error containing %q", tc.label, err, tc.want)
		}
	}
}
