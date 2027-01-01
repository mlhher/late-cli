package executor

import (
	"bytes"
	"context"
	"encoding/json"
	"image"
	"image/color"
	"image/png"
	"late/internal/client"
	"late/internal/common"
	"late/internal/session"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"testing"
)

// fakeImageTool is a tool implementing both common.Tool and common.ImageTool.
// Each ExecuteWithImages call serves the next ToolOutput in outputs, repeating
// the last one once the list is exhausted.
type fakeImageTool struct {
	outputs []common.ToolOutput
	mu      sync.Mutex
	calls   int
}

func (f *fakeImageTool) Name() string        { return "fake_image" }
func (f *fakeImageTool) Description() string { return "fake image tool for tests" }
func (f *fakeImageTool) Parameters() json.RawMessage {
	return json.RawMessage(`{}`)
}

func (f *fakeImageTool) Execute(ctx context.Context, args json.RawMessage) (string, error) {
	return f.outputs[0].Text, nil
}

func (f *fakeImageTool) RequiresConfirmation(args json.RawMessage) bool { return false }
func (f *fakeImageTool) CallString(args json.RawMessage) string         { return "fake_image" }

func (f *fakeImageTool) ExecuteWithImages(ctx context.Context, args json.RawMessage) (common.ToolOutput, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	i := f.calls
	if i >= len(f.outputs) {
		i = len(f.outputs) - 1
	}
	f.calls++
	return f.outputs[i], nil
}

// fakePlainTool is a plain common.Tool (NOT an ImageTool): its result must take
// the untouched plain-string path.
type fakePlainTool struct {
	text string
}

func (f *fakePlainTool) Name() string                              { return "fake_plain" }
func (f *fakePlainTool) Description() string                       { return "fake plain tool for tests" }
func (f *fakePlainTool) Parameters() json.RawMessage               { return json.RawMessage(`{}`) }
func (f *fakePlainTool) RequiresConfirmation(json.RawMessage) bool { return false }
func (f *fakePlainTool) CallString(json.RawMessage) string         { return "fake_plain" }

func (f *fakePlainTool) Execute(ctx context.Context, args json.RawMessage) (string, error) {
	return f.text, nil
}

// encodeTestPNG builds a solid w×h PNG image and returns its encoded bytes.
func encodeTestPNG(t *testing.T, w, h int, c color.RGBA) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			img.SetRGBA(x, y, c)
		}
	}
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatalf("encode png: %v", err)
	}
	return buf.Bytes()
}

// newImageTestSession builds a session backed by a temp history file, with the
// shared sessions dir isolated so metadata sidecars never touch real state.
func newImageTestSession(t *testing.T, enableImages bool) *session.Session {
	t.Helper()
	isolateSessionDir(t)
	c := client.NewClient(client.Config{BaseURL: "http://localhost:0", EnableImages: enableImages})
	histPath := filepath.Join(t.TempDir(), "history.json")
	return session.New(c, histPath, nil, "", true)
}

func dirEntryCount(t *testing.T, dir string) int {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		if os.IsNotExist(err) {
			return 0
		}
		t.Fatalf("read images dir %s: %v", dir, err)
	}
	return len(entries)
}

// TestExecuteToolCalls_ImageVisionOn verifies that with vision enabled an
// ImageTool result becomes one role:"tool" message with a text part followed by
// a late_image_ref part, and that the blob is written to the images directory.
func TestExecuteToolCalls_ImageVisionOn(t *testing.T) {
	sess := newImageTestSession(t, true)
	pngBytes := encodeTestPNG(t, 20, 10, color.RGBA{R: 255, A: 255})
	const wantText = "Image file: img.png (image/png, 20x10)"

	sess.Registry.Register(&fakeImageTool{outputs: []common.ToolOutput{{
		Text: wantText,
		Images: []common.ImageRef{{
			Name: "img.png",
			Data: pngBytes,
			Mime: "image/png",
		}},
	}}})

	toolCalls := []client.ToolCall{
		{ID: "tc_1", Function: client.FunctionCall{Name: "fake_image", Arguments: "{}"}},
	}
	if err := ExecuteToolCalls(context.Background(), sess, toolCalls, nil); err != nil {
		t.Fatalf("ExecuteToolCalls: %v", err)
	}

	if len(sess.History) != 1 {
		t.Fatalf("expected 1 history entry, got %d", len(sess.History))
	}
	msg := sess.History[0]
	if msg.Role != "tool" {
		t.Errorf("role = %q, want %q", msg.Role, "tool")
	}
	if len(msg.Content.Parts) != 2 {
		t.Fatalf("expected 2 content parts, got %d: %+v", len(msg.Content.Parts), msg.Content.Parts)
	}

	textPart := msg.Content.Parts[0]
	if textPart.Type != client.ContentPartText {
		t.Errorf("part 0 type = %q, want %q", textPart.Type, client.ContentPartText)
	}
	if textPart.Text != wantText {
		t.Errorf("part 0 text = %q, want %q", textPart.Text, wantText)
	}

	refPart := msg.Content.Parts[1]
	if refPart.Type != client.ContentPartImageRef {
		t.Fatalf("part 1 type = %q, want %q", refPart.Type, client.ContentPartImageRef)
	}
	if refPart.ImageName != "img.png" {
		t.Errorf("image name = %q, want %q", refPart.ImageName, "img.png")
	}
	if refPart.ImageWidth != 20 || refPart.ImageHeight != 10 {
		t.Errorf("image dims = %dx%d, want 20x10", refPart.ImageWidth, refPart.ImageHeight)
	}
	blobRe := regexp.MustCompile(`^[0-9a-f]{64}\.png$`)
	if !blobRe.MatchString(refPart.ImageRef) {
		t.Fatalf("blob name %q does not match %s", refPart.ImageRef, blobRe)
	}

	dir, ok := sess.ImagesDir()
	if !ok {
		t.Fatal("session has no images directory")
	}
	stored, err := session.GetImage(dir, refPart.ImageRef)
	if err != nil {
		t.Fatalf("session.GetImage(%q): %v", refPart.ImageRef, err)
	}
	if !bytes.Equal(stored, pngBytes) {
		t.Errorf("stored blob (%d bytes) differs from the source PNG (%d bytes)", len(stored), len(pngBytes))
	}
}

// TestExecuteToolCalls_PlainResultShape verifies that results which carry no
// image parts keep the pre-existing plain client.TextContent message shape: a
// single role:"tool" message with no content parts whose text carries the tool
// output. Both flavours are covered — an ImageTool result with vision disabled
// (whose text also carries the --enable-images note) and a non-ImageTool result
// with vision enabled — and neither writes a blob to the images directory.
func TestExecuteToolCalls_PlainResultShape(t *testing.T) {
	pngBytes := encodeTestPNG(t, 20, 10, color.RGBA{G: 255, A: 255})
	const imageText = "Image file: img.png (image/png, 20x10)"

	tests := []struct {
		name             string
		enableImages     bool
		tool             common.Tool
		wantTextContains string
	}{
		{
			name:         "image tool, vision off",
			enableImages: false,
			tool: &fakeImageTool{outputs: []common.ToolOutput{{
				Text: imageText,
				Images: []common.ImageRef{{
					Name: "img.png",
					Data: pngBytes,
					Mime: "image/png",
				}},
			}}},
			wantTextContains: imageText,
		},
		{
			name:             "plain tool, vision on",
			enableImages:     true,
			tool:             &fakePlainTool{text: "plain result"},
			wantTextContains: "plain result",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			sess := newImageTestSession(t, tc.enableImages)
			sess.Registry.Register(tc.tool)

			toolCalls := []client.ToolCall{
				{ID: "tc_1", Function: client.FunctionCall{Name: tc.tool.Name(), Arguments: "{}"}},
			}
			if err := ExecuteToolCalls(context.Background(), sess, toolCalls, nil); err != nil {
				t.Fatalf("ExecuteToolCalls: %v", err)
			}

			if len(sess.History) != 1 {
				t.Fatalf("expected 1 history entry, got %d", len(sess.History))
			}
			msg := sess.History[0]
			if msg.Role != "tool" {
				t.Errorf("role = %q, want %q", msg.Role, "tool")
			}
			if msg.ToolCallID != "tc_1" {
				t.Errorf("tool call id = %q, want %q", msg.ToolCallID, "tc_1")
			}
			if len(msg.Content.Parts) != 0 {
				t.Errorf("expected plain-string content (no parts), got %d: %+v", len(msg.Content.Parts), msg.Content.Parts)
			}
			if !strings.Contains(msg.Content.Text, tc.wantTextContains) {
				t.Errorf("content text %q does not contain %q", msg.Content.Text, tc.wantTextContains)
			}
			if !tc.enableImages && !strings.Contains(msg.Content.Text, "--enable-images") {
				t.Errorf("content text %q does not contain --enable-images notice", msg.Content.Text)
			}

			dir, ok := sess.ImagesDir()
			if !ok {
				t.Fatal("session has no images directory")
			}
			if n := dirEntryCount(t, dir); n != 0 {
				t.Errorf("images directory %s has %d entries, want 0", dir, n)
			}
		})
	}
}

// TestExecuteToolCalls_TwoImageCallsInOneTurn verifies that two image calls in
// one turn each get their own message, in tool-call order, with distinct blobs.
func TestExecuteToolCalls_TwoImageCallsInOneTurn(t *testing.T) {
	sess := newImageTestSession(t, true)
	pngA := encodeTestPNG(t, 20, 10, color.RGBA{R: 255, A: 255})
	pngB := encodeTestPNG(t, 10, 10, color.RGBA{B: 255, A: 255})
	const textA = "Image file: a.png (image/png, 20x10)"
	const textB = "Image file: b.png (image/png, 10x10)"

	sess.Registry.Register(&fakeImageTool{outputs: []common.ToolOutput{
		{Text: textA, Images: []common.ImageRef{{Name: "a.png", Data: pngA, Mime: "image/png"}}},
		{Text: textB, Images: []common.ImageRef{{Name: "b.png", Data: pngB, Mime: "image/png"}}},
	}})

	toolCalls := []client.ToolCall{
		{ID: "tc_1", Function: client.FunctionCall{Name: "fake_image", Arguments: `{"n":1}`}},
		{ID: "tc_2", Function: client.FunctionCall{Name: "fake_image", Arguments: `{"n":2}`}},
	}
	if err := ExecuteToolCalls(context.Background(), sess, toolCalls, nil); err != nil {
		t.Fatalf("ExecuteToolCalls: %v", err)
	}

	if len(sess.History) != 2 {
		t.Fatalf("expected 2 history entries, got %d", len(sess.History))
	}
	wantIDs := []string{"tc_1", "tc_2"}
	wantNames := []string{"a.png", "b.png"}
	wantTexts := []string{textA, textB}
	refs := make([]string, 2)
	for i := 0; i < 2; i++ {
		msg := sess.History[i]
		if msg.Role != "tool" {
			t.Errorf("history[%d] role = %q, want %q", i, msg.Role, "tool")
		}
		if msg.ToolCallID != wantIDs[i] {
			t.Errorf("history[%d] tool call id = %q, want %q", i, msg.ToolCallID, wantIDs[i])
		}
		if len(msg.Content.Parts) != 2 {
			t.Fatalf("history[%d] expected 2 content parts, got %d: %+v", i, len(msg.Content.Parts), msg.Content.Parts)
		}
		if msg.Content.Parts[0].Type != client.ContentPartText || msg.Content.Parts[0].Text != wantTexts[i] {
			t.Errorf("history[%d] part 0 = %+v, want text %q", i, msg.Content.Parts[0], wantTexts[i])
		}
		refPart := msg.Content.Parts[1]
		if refPart.Type != client.ContentPartImageRef {
			t.Fatalf("history[%d] part 1 type = %q, want %q", i, refPart.Type, client.ContentPartImageRef)
		}
		if refPart.ImageName != wantNames[i] {
			t.Errorf("history[%d] image name = %q, want %q", i, refPart.ImageName, wantNames[i])
		}
		refs[i] = refPart.ImageRef
	}

	if refs[0] == refs[1] {
		t.Fatalf("both calls resolved to the same blob %q, want distinct blobs", refs[0])
	}

	dir, ok := sess.ImagesDir()
	if !ok {
		t.Fatal("session has no images directory")
	}
	if n := dirEntryCount(t, dir); n != 2 {
		t.Errorf("images directory %s has %d entries, want 2", dir, n)
	}
	for i, want := range [][]byte{pngA, pngB} {
		stored, err := session.GetImage(dir, refs[i])
		if err != nil {
			t.Fatalf("session.GetImage(%q): %v", refs[i], err)
		}
		if !bytes.Equal(stored, want) {
			t.Errorf("stored blob for call %d differs from its source PNG", i+1)
		}
	}
}
