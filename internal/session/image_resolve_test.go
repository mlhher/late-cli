package session

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"late/internal/client"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
)

// Every helper in this file is prefixed resolveTest so it cannot collide with
// helpers other test files add to package session.

// resolveTestPut stores data with PutImage and returns the blob name and MIME.
func resolveTestPut(t *testing.T, dir string, data []byte) (name, mime string) {
	t.Helper()
	name, mime, err := PutImage(dir, data)
	if err != nil {
		t.Fatalf("PutImage: %v", err)
	}
	return name, mime
}

func resolveTestText(text string) client.ContentPart {
	return client.ContentPart{Type: client.ContentPartText, Text: text}
}

func resolveTestRef(name, label string, w, h int) client.ContentPart {
	return client.ContentPart{
		Type:        client.ContentPartImageRef,
		ImageRef:    name,
		ImageName:   label,
		ImageWidth:  w,
		ImageHeight: h,
	}
}

func resolveTestCaption(label string, w, h int) string {
	return fmt.Sprintf("[image: %s (%dx%d)]", label, w, h)
}

// resolveTestPlaceholder is the model-facing text for a ref whose blob cannot
// be read. It names the display label only: the content-addressed blob name is
// a SHA-256 the model can do nothing with, so it is never part of it. A part
// with no label at all degrades to the bare marker.
func resolveTestPlaceholder(label string) string {
	if label == "" {
		return "[image unavailable]"
	}
	return fmt.Sprintf("[image unavailable: %s]", label)
}

func resolveTestUser(text string) client.ChatMessage {
	return client.ChatMessage{Role: "user", Content: client.TextContent(text)}
}

func resolveTestAssistant(toolIDs ...string) client.ChatMessage {
	calls := make([]client.ToolCall, 0, len(toolIDs))
	for i, id := range toolIDs {
		calls = append(calls, client.ToolCall{
			Index:    i,
			ID:       id,
			Type:     "function",
			Function: client.FunctionCall{Name: "read_file", Arguments: "{}"},
		})
	}
	return client.ChatMessage{Role: "assistant", Content: client.TextContent(""), ToolCalls: calls}
}

func resolveTestToolMsg(callID string, parts ...client.ContentPart) client.ChatMessage {
	return client.ChatMessage{
		Role:       "tool",
		ToolCallID: callID,
		Content:    client.MessageContent{Parts: parts},
	}
}

func resolveTestMarshal(t *testing.T, msgs []client.ChatMessage) []byte {
	t.Helper()
	b, err := json.Marshal(msgs)
	if err != nil {
		t.Fatalf("json.Marshal: %v", err)
	}
	return b
}

// resolveTestAssertNoImagePartsInToolMessages is assertion 2: a resolved tool
// message never carries an image_url or a late_image_ref part.
func resolveTestAssertNoImagePartsInToolMessages(t *testing.T, out []client.ChatMessage) {
	t.Helper()
	for i, m := range out {
		if m.Role != "tool" {
			continue
		}
		for j, p := range m.Content.Parts {
			switch p.Type {
			case client.ContentPartImageURL:
				t.Errorf("resolved message %d (role %q, tool_call_id %q) part %d is image_url; a tool message must never carry an image part", i, m.Role, m.ToolCallID, j)
			case client.ContentPartImageRef:
				t.Errorf("resolved message %d (role %q, tool_call_id %q) part %d is late_image_ref; a tool message must never carry an image part", i, m.Role, m.ToolCallID, j)
			}
		}
	}
}

// resolveTestAssertNoImageRefsAnywhere is assertion 3: no unresolved ref
// survives anywhere in the resolved output.
func resolveTestAssertNoImageRefsAnywhere(t *testing.T, out []client.ChatMessage) {
	t.Helper()
	for i, m := range out {
		for j, p := range m.Content.Parts {
			if p.Type == client.ContentPartImageRef {
				t.Errorf("resolved message %d (role %q) part %d is still a late_image_ref (ref %q)", i, m.Role, j, p.ImageRef)
			}
		}
	}
}

func resolveTestAssertInvariants(t *testing.T, out []client.ChatMessage) {
	t.Helper()
	resolveTestAssertNoImagePartsInToolMessages(t, out)
	resolveTestAssertNoImageRefsAnywhere(t, out)
}

func resolveTestAssertDataURL(t *testing.T, got *client.ImageURL, wantMime string, wantBlob []byte) {
	t.Helper()
	if got == nil {
		t.Fatal("image_url part carries a nil ImageURL")
	}
	prefix := "data:" + wantMime + ";base64,"
	if !strings.HasPrefix(got.URL, prefix) {
		t.Fatalf("image URL %q does not start with %q", got.URL, prefix)
	}
	decoded, err := base64.StdEncoding.DecodeString(strings.TrimPrefix(got.URL, prefix))
	if err != nil {
		t.Fatalf("image URL base64 does not decode: %v", err)
	}
	if !bytes.Equal(decoded, wantBlob) {
		t.Fatalf("image URL decodes to %d bytes that differ from the stored %d-byte blob", len(decoded), len(wantBlob))
	}
}

// resolveTestAssertCaptionThenImage checks the caption text and the data URL of
// the image part that follows it. Every call site runs
// resolveTestAssertAlternatingCaptionImages first, which already fails if the
// caption part is not text or the image part is not an image_url with a
// non-nil ImageURL.
func resolveTestAssertCaptionThenImage(t *testing.T, caption, image client.ContentPart, wantCaption, wantMime string, wantBlob []byte) {
	t.Helper()
	if caption.Text != wantCaption {
		t.Fatalf("caption = %q, want %q", caption.Text, wantCaption)
	}
	resolveTestAssertDataURL(t, image.ImageURL, wantMime, wantBlob)
}

// resolveTestAssertAlternatingCaptionImages checks the injected message shape:
// caption text, image_url, caption text, image_url, ...
func resolveTestAssertAlternatingCaptionImages(t *testing.T, msg client.ChatMessage) {
	t.Helper()
	parts := msg.Content.Parts
	if len(parts) == 0 || len(parts)%2 != 0 {
		t.Fatalf("injected message has %d parts, want a non-empty even number of caption/image pairs: %+v", len(parts), parts)
	}
	for i := 0; i < len(parts); i += 2 {
		if parts[i].Type != client.ContentPartText || !strings.HasPrefix(parts[i].Text, "[image: ") {
			t.Errorf("injected part %d = %q (type %q), want an [image: ...] caption text part", i, parts[i].Text, parts[i].Type)
		}
		if parts[i+1].Type != client.ContentPartImageURL || parts[i+1].ImageURL == nil {
			t.Errorf("injected part %d type = %q, want an image_url part with a non-nil ImageURL", i+1, parts[i+1].Type)
		}
	}
}

// resolveTestInjectedUserIndices returns the indexes of user messages carrying
// Parts. Fixtures that use it give every input user message plain text, so
// these can only be the synthesized hoist messages.
func resolveTestInjectedUserIndices(out []client.ChatMessage) []int {
	var idx []int
	for i, m := range out {
		if m.Role == "user" && len(m.Content.Parts) > 0 {
			idx = append(idx, i)
		}
	}
	return idx
}

// resolveTestToolRunEnds returns the index of the last message of each maximal
// contiguous run of role:"tool" messages.
func resolveTestToolRunEnds(out []client.ChatMessage) []int {
	var ends []int
	for i := 0; i < len(out); {
		if out[i].Role != "tool" {
			i++
			continue
		}
		for i < len(out) && out[i].Role == "tool" {
			i++
		}
		ends = append(ends, i-1)
	}
	return ends
}

func resolveTestToolByID(t *testing.T, out []client.ChatMessage, id string) client.ChatMessage {
	t.Helper()
	var found []client.ChatMessage
	for _, m := range out {
		if m.Role == "tool" && m.ToolCallID == id {
			found = append(found, m)
		}
	}
	if len(found) != 1 {
		t.Fatalf("expected exactly one tool message with tool_call_id %q, found %d", id, len(found))
	}
	return found[0]
}

// resolveTestImageURLAfterCaption finds the first image_url part directly
// following a text part equal to caption and returns its ImageURL pointer.
func resolveTestImageURLAfterCaption(out []client.ChatMessage, caption string) *client.ImageURL {
	for _, m := range out {
		for j := 0; j+1 < len(m.Content.Parts); j++ {
			if m.Content.Parts[j].Type != client.ContentPartText || m.Content.Parts[j].Text != caption {
				continue
			}
			next := m.Content.Parts[j+1]
			if next.Type == client.ContentPartImageURL {
				return next.ImageURL
			}
		}
	}
	return nil
}

func resolveTestCountPartsOfType(msgs []client.ChatMessage, want client.ContentPartType) int {
	n := 0
	for _, m := range msgs {
		for _, p := range m.Content.Parts {
			if p.Type == want {
				n++
			}
		}
	}
	return n
}

type resolveTestDirEntry struct {
	Name    string
	IsDir   bool
	Size    int64
	ModTime time.Time
}

func resolveTestSnapshotDir(t *testing.T, dir string) []resolveTestDirEntry {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("os.ReadDir(%q): %v", dir, err)
	}
	snap := make([]resolveTestDirEntry, 0, len(entries))
	for _, e := range entries {
		info, err := e.Info()
		if err != nil {
			t.Fatalf("DirEntry.Info(%q): %v", e.Name(), err)
		}
		snap = append(snap, resolveTestDirEntry{
			Name:    e.Name(),
			IsDir:   e.IsDir(),
			Size:    info.Size(),
			ModTime: info.ModTime(),
		})
	}
	return snap
}

// TestResolveImageRefs_Deterministic is assertion 1: the same history and blob
// directory must marshal byte-for-byte identically on every call.
func TestResolveImageRefs_Deterministic(t *testing.T) {
	dir := t.TempDir()
	data := testImagePNG(t, 3, 2, 1)
	name, mime := resolveTestPut(t, dir, data)

	history := []client.ChatMessage{
		resolveTestUser("hello"),
		resolveTestAssistant("call_1", "call_2"),
		resolveTestToolMsg("call_1",
			resolveTestText("first tool output"),
			resolveTestRef(name, "capture.png", 3, 2),
		),
		resolveTestToolMsg("call_2", resolveTestText("second tool output")),
		resolveTestUser("what next?"),
	}

	first := ResolveImageRefs(history, dir)
	second := ResolveImageRefs(history, dir)

	resolveTestAssertInvariants(t, first)
	resolveTestAssertInvariants(t, second)

	firstJSON := resolveTestMarshal(t, first)
	secondJSON := resolveTestMarshal(t, second)
	if !bytes.Equal(firstJSON, secondJSON) {
		t.Fatalf("ResolveImageRefs is not deterministic:\nfirst:  %s\nsecond: %s", firstJSON, secondJSON)
	}

	// The image-bearing tool result and the plain tool result share one run, so
	// exactly one user message is injected after the plain (last) tool message.
	if len(first) != len(history)+1 {
		t.Fatalf("expected %d resolved messages, got %d", len(history)+1, len(first))
	}
	if got := resolveTestToolRunEnds(first); !reflect.DeepEqual(got, []int{3}) {
		t.Fatalf("tool run ends at %v, want [3]", got)
	}
	if got := resolveTestInjectedUserIndices(first); !reflect.DeepEqual(got, []int{4}) {
		t.Fatalf("injected user messages at %v, want [4]", got)
	}
	parts := first[4].Content.Parts
	resolveTestAssertAlternatingCaptionImages(t, first[4])
	if len(parts) != 2 {
		t.Fatalf("injected message has %d parts, want 2", len(parts))
	}
	resolveTestAssertCaptionThenImage(t, parts[0], parts[1], resolveTestCaption("capture.png", 3, 2), mime, data)
}

// TestResolveImageRefs_OutputHasNoRefsOrToolImages is assertions 2 and 3 over a
// history that puts refs in both tool and non-tool messages.
func TestResolveImageRefs_OutputHasNoRefsOrToolImages(t *testing.T) {
	dir := t.TempDir()
	dataA := testImagePNG(t, 2, 3, 2)
	dataB := testImagePNG(t, 4, 2, 3)
	nameA, _ := resolveTestPut(t, dir, dataA)
	nameB, _ := resolveTestPut(t, dir, dataB)

	history := []client.ChatMessage{
		resolveTestUser("look at these"),
		{
			Role: "user",
			Content: client.MessageContent{Parts: []client.ContentPart{
				resolveTestText("inline ref"),
				resolveTestRef(nameA, "inline.png", 2, 3),
			}},
		},
		resolveTestAssistant("c1", "c2"),
		resolveTestToolMsg("c1",
			resolveTestText("tool text"),
			resolveTestRef(nameA, "tool-a.png", 2, 3),
		),
		resolveTestToolMsg("c2",
			resolveTestRef(nameB, "tool-b.png", 4, 2),
		),
		resolveTestUser("tail"),
	}

	out := ResolveImageRefs(history, dir)
	resolveTestAssertNoImagePartsInToolMessages(t, out)
	resolveTestAssertNoImageRefsAnywhere(t, out)

	// Sanity: the resolver did resolve the refs rather than dropping everything.
	if got := resolveTestCountPartsOfType(out, client.ContentPartImageURL); got != 3 {
		t.Fatalf("resolved output carries %d image_url parts, want 3 (one inline, two hoisted)", got)
	}
}

// TestResolveImageRefs_Hoisting is assertion 4: one injected user message per
// contiguous run of tool messages, immediately after the run's last message,
// with caption/image pairs in tool-call order.
func TestResolveImageRefs_Hoisting(t *testing.T) {
	dir := t.TempDir()
	dataA := testImagePNG(t, 2, 3, 4)
	dataB := testImagePNG(t, 4, 5, 5)
	dataC := testImagePNG(t, 6, 7, 6)
	nameA, mimeA := resolveTestPut(t, dir, dataA)
	nameB, mimeB := resolveTestPut(t, dir, dataB)
	nameC, mimeC := resolveTestPut(t, dir, dataC)

	history := []client.ChatMessage{
		resolveTestUser("start"),
		resolveTestAssistant("c1", "c2"),
		resolveTestToolMsg("c1",
			resolveTestText("out1"),
			resolveTestRef(nameA, "first.png", 2, 3),
		),
		resolveTestToolMsg("c2",
			resolveTestText("out2"),
			resolveTestRef(nameB, "second.png", 4, 5),
		),
		resolveTestUser("middle"),
		resolveTestAssistant("c3", "c4"),
		resolveTestToolMsg("c3",
			resolveTestText("out3"),
			resolveTestRef(nameC, "third.png", 6, 7),
		),
		// A plain tool message still belongs to the run: the queued image from
		// c3 must not be flushed before it.
		resolveTestToolMsg("c4", resolveTestText("out4")),
		resolveTestUser("end"),
	}

	out := ResolveImageRefs(history, dir)
	resolveTestAssertInvariants(t, out)

	if len(out) != len(history)+2 {
		t.Fatalf("expected %d resolved messages (%d input + 2 injected), got %d", len(history)+2, len(history), len(out))
	}

	runEnds := resolveTestToolRunEnds(out)
	if !reflect.DeepEqual(runEnds, []int{3, 8}) {
		t.Fatalf("tool runs end at %v, want [3 8]", runEnds)
	}
	injected := resolveTestInjectedUserIndices(out)
	if !reflect.DeepEqual(injected, []int{4, 9}) {
		t.Fatalf("injected user messages at %v, want [4 9]", injected)
	}

	// Exactly one injected user message per run, immediately after the run.
	for n, end := range runEnds {
		if end+1 >= len(out) {
			t.Fatalf("tool run %d ends at the last message %d; there is nowhere for its injected user message", n, end)
		}
		if injected[n] != end+1 {
			t.Fatalf("tool run %d ends at %d; injected user message is at %d, want %d", n, end, injected[n], end+1)
		}
	}

	// Run 1: two tool messages with images -> ONE user message with both images
	// in tool-call order.
	first := out[injected[0]]
	resolveTestAssertAlternatingCaptionImages(t, first)
	if len(first.Content.Parts) != 4 {
		t.Fatalf("first injected message has %d parts, want 4 (two caption/image pairs)", len(first.Content.Parts))
	}
	resolveTestAssertCaptionThenImage(t, first.Content.Parts[0], first.Content.Parts[1], resolveTestCaption("first.png", 2, 3), mimeA, dataA)
	resolveTestAssertCaptionThenImage(t, first.Content.Parts[2], first.Content.Parts[3], resolveTestCaption("second.png", 4, 5), mimeB, dataB)

	// Run 2: injected after the plain c4 tool message, carrying c3's image only.
	second := out[injected[1]]
	resolveTestAssertAlternatingCaptionImages(t, second)
	if len(second.Content.Parts) != 2 {
		t.Fatalf("second injected message has %d parts, want 2 (one caption/image pair)", len(second.Content.Parts))
	}
	resolveTestAssertCaptionThenImage(t, second.Content.Parts[0], second.Content.Parts[1], resolveTestCaption("third.png", 6, 7), mimeC, dataC)
}

// TestResolveImageRefs_MissingBlobPlaceholder is assertion 5: a deleted blob
// resolves to a text placeholder, never an error and never an image part.
func TestResolveImageRefs_MissingBlobPlaceholder(t *testing.T) {
	dir := t.TempDir()
	data := testImagePNG(t, 5, 3, 7)
	name, _ := resolveTestPut(t, dir, data)
	if err := os.Remove(filepath.Join(dir, name)); err != nil {
		t.Fatalf("os.Remove(%q): %v", name, err)
	}

	history := []client.ChatMessage{
		resolveTestUser("start"),
		resolveTestAssistant("c1"),
		resolveTestToolMsg("c1",
			resolveTestText("tool output"),
			resolveTestRef(name, "gone.png", 5, 3),
		),
		resolveTestUser("next"),
	}

	out := ResolveImageRefs(history, dir)
	resolveTestAssertInvariants(t, out)

	if n := resolveTestCountPartsOfType(out, client.ContentPartImageURL); n != 0 {
		t.Errorf("missing blob produced %d image_url parts, want 0", n)
	}

	injected := resolveTestInjectedUserIndices(out)
	if len(injected) != 1 {
		t.Fatalf("expected 1 injected user message, got %v", injected)
	}
	parts := out[injected[0]].Content.Parts
	if len(parts) != 2 {
		t.Fatalf("injected message has %d parts, want caption + unavailable placeholder: %+v", len(parts), parts)
	}
	if parts[0].Type != client.ContentPartText || parts[0].Text != resolveTestCaption("gone.png", 5, 3) {
		t.Errorf("caption = %q (type %q), want %q", parts[0].Text, parts[0].Type, resolveTestCaption("gone.png", 5, 3))
	}
	if parts[1].Type != client.ContentPartText {
		t.Fatalf("missing-blob part type = %q, want a text placeholder", parts[1].Type)
	}
	if want := resolveTestPlaceholder("gone.png"); parts[1].Text != want {
		t.Errorf("placeholder = %q, want %q", parts[1].Text, want)
	}
	// The placeholder must show the label the user knows and must not leak the
	// content-addressed blob name into the request.
	if strings.Contains(parts[1].Text, name) {
		t.Errorf("placeholder %q leaks the blob name %q into the request", parts[1].Text, name)
	}

	t.Run("non-tool message ref", func(t *testing.T) {
		history := []client.ChatMessage{
			{
				Role: "user",
				Content: client.MessageContent{Parts: []client.ContentPart{
					resolveTestText("inline ref"),
					resolveTestRef(name, "gone.png", 5, 3),
				}},
			},
		}
		out := ResolveImageRefs(history, dir)
		resolveTestAssertInvariants(t, out)
		if len(out) != 1 {
			t.Fatalf("expected 1 resolved message, got %d", len(out))
		}
		text := out[0].Content.String()
		if want := resolveTestPlaceholder("gone.png"); !strings.Contains(text, want) {
			t.Errorf("resolved content %q lacks the unavailable placeholder %q", text, want)
		}
		if strings.Contains(text, name) {
			t.Errorf("resolved content %q leaks the blob name %q into the request", text, name)
		}
	})

	// Corrupt history: a ref part with neither a display name nor a blob name
	// has no label to show, so both the caption and the placeholder degrade
	// instead of rendering "[image: ]" or "[image unavailable: ]".
	t.Run("part with neither name nor ref", func(t *testing.T) {
		history := []client.ChatMessage{
			resolveTestAssistant("c1"),
			resolveTestToolMsg("c1",
				resolveTestText("tool output"),
				client.ContentPart{Type: client.ContentPartImageRef},
			),
			resolveTestUser("next"),
		}

		out := ResolveImageRefs(history, dir)
		resolveTestAssertInvariants(t, out)

		if n := resolveTestCountPartsOfType(out, client.ContentPartImageURL); n != 0 {
			t.Errorf("nameless ref produced %d image_url parts, want 0", n)
		}
		injected := resolveTestInjectedUserIndices(out)
		if len(injected) != 1 {
			t.Fatalf("expected 1 injected user message, got %v", injected)
		}
		parts := out[injected[0]].Content.Parts
		if len(parts) != 2 {
			t.Fatalf("injected message has %d parts, want caption + unavailable placeholder: %+v", len(parts), parts)
		}
		if parts[0].Type != client.ContentPartText || parts[0].Text != "[image: image]" {
			t.Errorf("caption = %q (type %q), want %q", parts[0].Text, parts[0].Type, "[image: image]")
		}
		if parts[1].Type != client.ContentPartText || parts[1].Text != resolveTestPlaceholder("") {
			t.Errorf("placeholder = %q (type %q), want %q", parts[1].Text, parts[1].Type, resolveTestPlaceholder(""))
		}
	})
}

// TestResolveImageRefs_EmptyDirTreatsEveryBlobAsMissing is assertion 8.
func TestResolveImageRefs_EmptyDirTreatsEveryBlobAsMissing(t *testing.T) {
	dir := t.TempDir()
	data := testImagePNG(t, 4, 6, 8)
	name, _ := resolveTestPut(t, dir, data)

	history := []client.ChatMessage{
		resolveTestAssistant("c1"),
		resolveTestToolMsg("c1",
			resolveTestText("tool output"),
			resolveTestRef(name, "shot.png", 4, 6),
		),
		resolveTestUser("next"),
	}

	out := ResolveImageRefs(history, "")
	resolveTestAssertInvariants(t, out)

	if n := resolveTestCountPartsOfType(out, client.ContentPartImageURL); n != 0 {
		t.Errorf("empty dir produced %d image_url parts, want 0 (every blob is missing)", n)
	}

	injected := resolveTestInjectedUserIndices(out)
	if len(injected) != 1 {
		t.Fatalf("expected 1 injected user message, got %v", injected)
	}
	parts := out[injected[0]].Content.Parts
	if len(parts) != 2 {
		t.Fatalf("injected message has %d parts, want caption + unavailable placeholder: %+v", len(parts), parts)
	}
	if parts[0].Type != client.ContentPartText || parts[0].Text != resolveTestCaption("shot.png", 4, 6) {
		t.Errorf("caption = %q (type %q), want %q", parts[0].Text, parts[0].Type, resolveTestCaption("shot.png", 4, 6))
	}
	if parts[1].Type != client.ContentPartText || parts[1].Text != resolveTestPlaceholder("shot.png") {
		t.Errorf("empty-dir placeholder = %q (type %q), want %q", parts[1].Text, parts[1].Type, resolveTestPlaceholder("shot.png"))
	}
	if strings.Contains(parts[1].Text, name) {
		t.Errorf("empty-dir placeholder %q leaks the blob name %q into the request", parts[1].Text, name)
	}
}

// TestResolveImageRefs_InputNotMutatedNoAliasing is assertion 6.
func TestResolveImageRefs_InputNotMutatedNoAliasing(t *testing.T) {
	dir := t.TempDir()
	data := testImagePNG(t, 5, 4, 9)
	name, mime := resolveTestPut(t, dir, data)

	const existingURL = "data:image/png;base64,QUJD"
	existing := &client.ImageURL{URL: existingURL}

	history := []client.ChatMessage{
		resolveTestUser("start"),
		resolveTestAssistant("c1"),
		resolveTestToolMsg("c1",
			resolveTestText("tool output"),
			resolveTestRef(name, "shot.png", 5, 4),
		),
		{
			Role: "user",
			Content: client.MessageContent{Parts: []client.ContentPart{
				{Type: client.ContentPartImageURL, ImageURL: existing},
			}},
		},
	}

	before := resolveTestMarshal(t, history)

	out := ResolveImageRefs(history, dir)
	resolveTestAssertInvariants(t, out)

	afterCall := resolveTestMarshal(t, history)
	if !bytes.Equal(before, afterCall) {
		t.Fatalf("ResolveImageRefs mutated its input history:\nbefore: %s\nafter:  %s", before, afterCall)
	}

	// The hoisted image must be a freshly allocated *client.ImageURL, never a
	// pointer that exists anywhere in the input history. (The untouched trailing
	// user message still shares its own pointer with the input by design.)
	resolvedURL := resolveTestImageURLAfterCaption(out, resolveTestCaption("shot.png", 5, 4))
	if resolvedURL == nil {
		t.Fatal("no resolved image_url part found after the tool image caption")
	}
	if resolvedURL == existing {
		t.Fatal("hoisted image_url aliases the input's pre-existing *client.ImageURL pointer")
	}
	for i, m := range history {
		for j, p := range m.Content.Parts {
			if p.ImageURL != nil && p.ImageURL == resolvedURL {
				t.Fatalf("hoisted image_url aliases input message %d part %d *client.ImageURL", i, j)
			}
		}
	}

	resolveTestAssertDataURL(t, resolvedURL, mime, data)

	// Mutating the output must not reach the input.
	resolvedURL.URL = "data:image/png;base64,bXV0YXRlZA=="
	if existing.URL != existingURL {
		t.Errorf("mutating the output changed the input's pre-existing ImageURL.URL: got %q, want %q", existing.URL, existingURL)
	}
	afterMutation := resolveTestMarshal(t, history)
	if !bytes.Equal(before, afterMutation) {
		t.Fatalf("mutating the output changed the input history:\nbefore: %s\nafter:  %s", before, afterMutation)
	}
}

// TestResolveImageRefs_Collapse is assertion 7: a tool message that held text
// plus refs collapses back to its text; one that held only refs survives as an
// empty-content tool message so its tool_call_id stays answered.
func TestResolveImageRefs_Collapse(t *testing.T) {
	dir := t.TempDir()
	data1 := testImagePNG(t, 2, 2, 10)
	data2 := testImagePNG(t, 3, 3, 11)
	name1, mime1 := resolveTestPut(t, dir, data1)
	name2, mime2 := resolveTestPut(t, dir, data2)

	history := []client.ChatMessage{
		resolveTestAssistant("c1", "c2"),
		resolveTestToolMsg("c1",
			resolveTestText("kept text"),
			resolveTestRef(name1, "one.png", 2, 2),
		),
		resolveTestToolMsg("c2",
			resolveTestRef(name2, "two.png", 3, 3),
		),
		resolveTestUser("done"),
	}

	out := ResolveImageRefs(history, dir)
	resolveTestAssertInvariants(t, out)

	c1 := resolveTestToolByID(t, out, "c1")
	if len(c1.Content.Parts) != 0 {
		t.Errorf("tool message with text+ref kept %d parts, want 0", len(c1.Content.Parts))
	}
	if c1.Content.Text != "kept text" {
		t.Errorf("tool message with text+ref Text = %q, want %q", c1.Content.Text, "kept text")
	}

	c2 := resolveTestToolByID(t, out, "c2")
	if len(c2.Content.Parts) != 0 {
		t.Errorf("tool message with only a ref kept %d parts, want 0", len(c2.Content.Parts))
	}
	if c2.Content.Text != "" {
		t.Errorf("tool message with only a ref Text = %q, want empty", c2.Content.Text)
	}

	// Both tool messages survive, still collapsed into one hoisted user message.
	if len(out) != len(history)+1 {
		t.Fatalf("expected %d resolved messages, got %d", len(history)+1, len(out))
	}
	injected := resolveTestInjectedUserIndices(out)
	if len(injected) != 1 {
		t.Fatalf("expected 1 injected user message, got %v", injected)
	}
	resolveTestAssertAlternatingCaptionImages(t, out[injected[0]])
	parts := out[injected[0]].Content.Parts
	if len(parts) != 4 {
		t.Fatalf("injected message has %d parts, want 4", len(parts))
	}
	resolveTestAssertCaptionThenImage(t, parts[0], parts[1], resolveTestCaption("one.png", 2, 2), mime1, data1)
	resolveTestAssertCaptionThenImage(t, parts[2], parts[3], resolveTestCaption("two.png", 3, 3), mime2, data2)
}

// TestResolveImageRefs_BlobDirPurity asserts the resolver never writes,
// renames or deletes anything in the blob directory.
func TestResolveImageRefs_BlobDirPurity(t *testing.T) {
	dir := t.TempDir()
	dataA := testImagePNG(t, 2, 4, 12)
	dataB := testImagePNG(t, 6, 2, 13)
	dataGone := testImagePNG(t, 3, 3, 14)
	nameA, _ := resolveTestPut(t, dir, dataA)
	nameB, _ := resolveTestPut(t, dir, dataB)
	nameGone, _ := resolveTestPut(t, dir, dataGone)
	if err := os.Remove(filepath.Join(dir, nameGone)); err != nil {
		t.Fatalf("os.Remove(%q): %v", nameGone, err)
	}

	before := resolveTestSnapshotDir(t, dir)
	if len(before) != 2 {
		t.Fatalf("setup: blob dir holds %d entries, want 2: %+v", len(before), before)
	}

	history := []client.ChatMessage{
		resolveTestUser("start"),
		resolveTestAssistant("c1", "c2", "c3"),
		resolveTestToolMsg("c1",
			resolveTestText("out1"),
			resolveTestRef(nameA, "a.png", 2, 4),
		),
		resolveTestToolMsg("c2",
			resolveTestText("out2"),
			resolveTestRef(nameGone, "gone.png", 3, 3),
		),
		resolveTestToolMsg("c3",
			resolveTestRef(nameB, "b.png", 6, 2),
		),
		resolveTestUser("end"),
	}

	// ResolveImageRefs is pure, so a single call suffices.
	resolveTestAssertInvariants(t, ResolveImageRefs(history, dir))
	// An empty dir must resolve the same history without touching the real one.
	resolveTestAssertInvariants(t, ResolveImageRefs(history, ""))

	after := resolveTestSnapshotDir(t, dir)
	if !reflect.DeepEqual(before, after) {
		t.Errorf("ResolveImageRefs changed the blob directory:\nbefore: %+v\nafter:  %+v", before, after)
	}

	// Blob bytes are untouched too.
	for _, tc := range []struct {
		name string
		want []byte
	}{
		{nameA, dataA},
		{nameB, dataB},
	} {
		got, err := os.ReadFile(filepath.Join(dir, tc.name))
		if err != nil {
			t.Errorf("reading blob %q after resolves: %v", tc.name, err)
			continue
		}
		if !bytes.Equal(got, tc.want) {
			t.Errorf("blob %q content changed: got %d bytes, want %d", tc.name, len(got), len(tc.want))
		}
	}
}
