package session

import (
	"bytes"
	"fmt"
	"late/internal/client"
	"late/internal/common"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// attachTestIsolateSessionDir points the package-level SessionDir at a fresh
// temp directory for the duration of the test, so metadata sidecars never touch
// real state. Restored in t.Cleanup.
func attachTestIsolateSessionDir(t *testing.T) {
	t.Helper()
	dir := t.TempDir()
	old := SessionDir
	SessionDir = func() (string, error) { return dir, nil }
	t.Cleanup(func() { SessionDir = old })
}

// attachTestClient builds a client whose vision support is exactly the
// EnableImages override: BaseURL points at a closed port, so no /props probe
// can ever succeed and flip support on its own.
func attachTestClient(enableImages bool) *client.Client {
	return client.NewClient(client.Config{BaseURL: "http://localhost:0", EnableImages: enableImages})
}

// attachTestSession builds a session backed by a temp history file (so it has
// image storage derived from that path) with the given client.
func attachTestSession(t *testing.T, enableImages bool) *Session {
	t.Helper()
	return New(attachTestClient(enableImages), filepath.Join(t.TempDir(), "session-x.json"), nil, "", true)
}

// TestAttachToolImages covers the per-session image budget, the vision-off and
// no-storage refusals, a ref carrying no image bytes, and that the accepted image
// carries the prepared (downscaled) dimensions rather than the source ones.
func TestAttachToolImages(t *testing.T) {
	attachTestIsolateSessionDir(t)

	t.Run("budget", func(t *testing.T) {
		sess := attachTestSession(t, true)

		// Seed just under the cap: MaxImagesPerSession-1 existing image refs.
		seed := common.MaxImagesPerSession - 1
		parts := make([]client.ContentPart, 0, seed)
		for i := 0; i < seed; i++ {
			parts = append(parts, client.ContentPart{
				Type:     client.ContentPartImageRef,
				ImageRef: fmt.Sprintf("%064d.png", i),
			})
		}
		sess.History = append(sess.History, client.ChatMessage{
			Role:    "tool",
			Content: client.MessageContent{Parts: parts},
		})

		text, accepted := sess.AttachToolImages("text", []common.ImageRef{{
			Name: "first.png",
			Data: testImagePNG(t, 20, 10, 1),
			Mime: "image/png",
		}})
		if len(accepted) != 1 {
			t.Fatalf("accepted %d images, want exactly 1", len(accepted))
		}
		if accepted[0].Name != "first.png" {
			t.Errorf("accepted image name = %q, want %q", accepted[0].Name, "first.png")
		}
		if text != "text" {
			t.Errorf("text = %q, want unmodified %q (no notes expected)", text, "text")
		}

		// Record the accepted image so history now holds the full budget.
		if err := sess.AppendToolResultWithImages("tc_1", text, accepted); err != nil {
			t.Fatalf("AppendToolResultWithImages: %v", err)
		}
		if got := countImageParts(sess.History); got != common.MaxImagesPerSession {
			t.Fatalf("history holds %d image parts, want %d", got, common.MaxImagesPerSession)
		}

		// Any further image must be refused, with a single note naming the
		// limit and /new even when several refs arrive in one call.
		text2, accepted2 := sess.AttachToolImages("text2", []common.ImageRef{
			{Name: "a.png", Data: testImagePNG(t, 20, 10, 2), Mime: "image/png"},
			{Name: "b.png", Data: testImagePNG(t, 10, 10, 3), Mime: "image/png"},
		})
		if len(accepted2) != 0 {
			t.Fatalf("accepted %d images past the budget, want 0", len(accepted2))
		}
		if !strings.Contains(text2, "/new") {
			t.Errorf("refusal note %q does not mention /new", text2)
		}
		if !strings.Contains(text2, fmt.Sprintf("%d", common.MaxImagesPerSession)) {
			t.Errorf("refusal note %q does not name the limit %d", text2, common.MaxImagesPerSession)
		}
		if n := strings.Count(text2, "[image not attached"); n != 1 {
			t.Errorf("refusal note appears %d times, want exactly 1: %q", n, text2)
		}
	})

	t.Run("vision off", func(t *testing.T) {
		sess := attachTestSession(t, false)
		if sess.SupportsVision() {
			t.Fatal("fixture client reports vision support, want none")
		}
		_, accepted := sess.AttachToolImages("text", []common.ImageRef{{
			Name: "a.png",
			Data: testImagePNG(t, 20, 10, 4),
			Mime: "image/png",
		}})
		if len(accepted) != 0 {
			t.Fatalf("accepted %d images with vision off, want 0", len(accepted))
		}
	})

	t.Run("no image storage", func(t *testing.T) {
		// In-memory session: no history path and no pinned image dir.
		sess := New(attachTestClient(true), "", nil, "", true)
		text, accepted := sess.AttachToolImages("text", []common.ImageRef{
			{Name: "a.png", Data: testImagePNG(t, 20, 10, 5), Mime: "image/png"},
			{Name: "b.png", Data: testImagePNG(t, 10, 10, 6), Mime: "image/png"},
		})
		if len(accepted) != 0 {
			t.Fatalf("accepted %d images with no image storage, want 0", len(accepted))
		}
		if !strings.Contains(text, "no image storage") {
			t.Errorf("note %q does not mention no image storage", text)
		}
		if n := strings.Count(text, "no image storage"); n != 2 {
			t.Errorf("note appears %d times, want one per ref (2): %q", n, text)
		}
	})

	t.Run("no image bytes", func(t *testing.T) {
		sess := attachTestSession(t, true)
		text, accepted := sess.AttachToolImages("text", []common.ImageRef{{
			Name: "empty.png",
		}})
		if len(accepted) != 0 {
			t.Fatalf("accepted %d images from a ref with no bytes, want 0", len(accepted))
		}
		if !strings.Contains(text, "empty.png") {
			t.Errorf("note %q does not name the refused label %q", text, "empty.png")
		}
		if !strings.Contains(text, "the tool returned no image bytes") {
			t.Errorf("note %q does not report that the tool returned no image bytes", text)
		}
		if n := strings.Count(text, "[image not attached"); n != 1 {
			t.Errorf("note appears %d times, want exactly 1: %q", n, text)
		}
		// The refusal must leave no blob behind.
		dir, ok := sess.ImagesDir()
		if !ok {
			t.Fatal("session has no images directory")
		}
		if entries, err := os.ReadDir(dir); err == nil && len(entries) != 0 {
			t.Errorf("images dir holds %d blobs after a refusal, want 0", len(entries))
		}
	})

	t.Run("prepared dims not source dims", func(t *testing.T) {
		sess := attachTestSession(t, true)
		// The expensive 2000x1000 PNG is the package-wide fixture, encoded
		// once, so this case costs nothing extra to encode.
		src := bigTestPNG()
		_, accepted := sess.AttachToolImages("text", []common.ImageRef{{
			Name: "big.png",
			Data: src,
			Mime: "image/png",
		}})
		if len(accepted) != 1 {
			t.Fatalf("accepted %d images, want exactly 1", len(accepted))
		}
		if accepted[0].Width != 1568 || accepted[0].Height != 784 {
			t.Errorf("pending dims = %dx%d, want prepared 1568x784 (not source 2000x1000)",
				accepted[0].Width, accepted[0].Height)
		}
		if bytes.Equal(accepted[0].Data, src) {
			t.Error("prepared image data is byte-identical to the oversized source")
		}
	})
}

// TestAppendToolResultWithImages verifies the appended message shape and that
// every referenced blob landed on disk under the session's images directory.
func TestAppendToolResultWithImages(t *testing.T) {
	attachTestIsolateSessionDir(t)
	sess := attachTestSession(t, true)

	text, accepted := sess.AttachToolImages("tool text", []common.ImageRef{
		{Name: "a.png", Data: testImagePNG(t, 20, 10, 7), Mime: "image/png"},
		{Name: "b.png", Data: testImagePNG(t, 10, 10, 8), Mime: "image/png"},
	})
	if len(accepted) != 2 {
		t.Fatalf("accepted %d images, want 2", len(accepted))
	}

	before := len(sess.History)
	if err := sess.AppendToolResultWithImages("tc_1", text, accepted); err != nil {
		t.Fatalf("AppendToolResultWithImages: %v", err)
	}
	if len(sess.History) != before+1 {
		t.Fatalf("history grew by %d messages, want exactly 1", len(sess.History)-before)
	}

	msg := sess.History[len(sess.History)-1]
	if msg.Role != "tool" {
		t.Errorf("role = %q, want %q", msg.Role, "tool")
	}
	if msg.ToolCallID != "tc_1" {
		t.Errorf("tool call id = %q, want %q", msg.ToolCallID, "tc_1")
	}
	if len(msg.Content.Parts) != 1+len(accepted) {
		t.Fatalf("message has %d parts, want %d: %+v", len(msg.Content.Parts), 1+len(accepted), msg.Content.Parts)
	}
	if msg.Content.Parts[0].Type != client.ContentPartText {
		t.Errorf("part 0 type = %q, want %q", msg.Content.Parts[0].Type, client.ContentPartText)
	}
	if msg.Content.Parts[0].Text != text {
		t.Errorf("part 0 text = %q, want %q", msg.Content.Parts[0].Text, text)
	}

	dir, ok := sess.ImagesDir()
	if !ok {
		t.Fatal("session has no images directory")
	}
	for i, want := range accepted {
		part := msg.Content.Parts[i+1]
		if part.Type != client.ContentPartImageRef {
			t.Fatalf("part %d type = %q, want %q", i+1, part.Type, client.ContentPartImageRef)
		}
		if part.ImageName != want.Name {
			t.Errorf("part %d image name = %q, want %q", i+1, part.ImageName, want.Name)
		}
		if part.ImageWidth != want.Width || part.ImageHeight != want.Height {
			t.Errorf("part %d image dims = %dx%d, want %dx%d", i+1, part.ImageWidth, part.ImageHeight, want.Width, want.Height)
		}
		stored, err := GetImage(dir, part.ImageRef)
		if err != nil {
			t.Fatalf("GetImage(%q): %v", part.ImageRef, err)
		}
		if !bytes.Equal(stored, want.Data) {
			t.Errorf("stored blob %q differs from the prepared image data", part.ImageRef)
		}
	}
}

// TestAppendToolResultWithImagesEmptyText verifies that a tool result carrying
// only an image (an MCP ImageContent-only result has no text) still yields a
// non-empty text part: {"role":"tool","content":""} is rejected by strict
// OpenAI-compatible endpoints.
func TestAppendToolResultWithImagesEmptyText(t *testing.T) {
	attachTestIsolateSessionDir(t)
	sess := attachTestSession(t, true)

	text, accepted := sess.AttachToolImages("", []common.ImageRef{{
		Name: "shot.png",
		Data: testImagePNG(t, 20, 10, 9),
		Mime: "image/png",
	}})
	if text != "" {
		t.Fatalf("text = %q, want empty (no refusals expected)", text)
	}
	if len(accepted) != 1 {
		t.Fatalf("accepted %d images, want 1", len(accepted))
	}

	if err := sess.AppendToolResultWithImages("tc_1", text, accepted); err != nil {
		t.Fatalf("AppendToolResultWithImages: %v", err)
	}
	msg := sess.History[len(sess.History)-1]
	if len(msg.Content.Parts) != 2 {
		t.Fatalf("message has %d parts, want 2 (text + one ref): %+v", len(msg.Content.Parts), msg.Content.Parts)
	}
	if msg.Content.Parts[0].Type != client.ContentPartText {
		t.Fatalf("part 0 type = %q, want %q", msg.Content.Parts[0].Type, client.ContentPartText)
	}
	if strings.TrimSpace(msg.Content.Parts[0].Text) == "" {
		t.Fatal(`part 0 text is empty; an image-only tool result leaves an empty role:"tool" message`)
	}
	if !strings.Contains(msg.Content.Parts[0].Text, "image attached") {
		t.Errorf("part 0 text = %q, want it to contain %q", msg.Content.Parts[0].Text, "image attached")
	}
	if msg.Content.Parts[1].Type != client.ContentPartImageRef {
		t.Errorf("part 1 type = %q, want %q", msg.Content.Parts[1].Type, client.ContentPartImageRef)
	}
	if msg.Content.Parts[1].ImageName != "shot.png" {
		t.Errorf("part 1 image name = %q, want %q", msg.Content.Parts[1].ImageName, "shot.png")
	}
}

// TestSessionImagesDir verifies the pinned-override precedence, the in-memory
// no-storage case, and that StartNewConversation clears the pin.
func TestSessionImagesDir(t *testing.T) {
	attachTestIsolateSessionDir(t)

	t.Run("pinned override wins", func(t *testing.T) {
		sess := New(attachTestClient(true), "", nil, "", true)
		sess.SetImageDir("/tmp/pinned-images")
		dir, ok := sess.ImagesDir()
		if !ok {
			t.Fatal("ImagesDir() reported no storage with a pinned dir, want ok=true")
		}
		if dir != "/tmp/pinned-images" {
			t.Errorf("ImagesDir() = %q, want %q", dir, "/tmp/pinned-images")
		}
	})

	t.Run("in-memory session has none", func(t *testing.T) {
		sess := New(attachTestClient(true), "", nil, "", true)
		if dir, ok := sess.ImagesDir(); ok || dir != "" {
			t.Errorf("ImagesDir() = (%q, %v), want (\"\", false)", dir, ok)
		}
	})

	t.Run("StartNewConversation clears the pin", func(t *testing.T) {
		sess := New(attachTestClient(true), filepath.Join(t.TempDir(), "session-x.json"), nil, "", true)
		sess.SetImageDir("/tmp/pinned-images")
		if dir, ok := sess.ImagesDir(); !ok || dir != "/tmp/pinned-images" {
			t.Fatalf("before reset ImagesDir() = (%q, %v), want (%q, true)", dir, ok, "/tmp/pinned-images")
		}
		if err := sess.StartNewConversation(); err != nil {
			t.Fatalf("StartNewConversation: %v", err)
		}
		dir, ok := sess.ImagesDir()
		if !ok {
			t.Fatal("ImagesDir() reported no storage after reset, want derived dir")
		}
		if dir == "/tmp/pinned-images" {
			t.Errorf("ImagesDir() still returns the pinned dir %q after StartNewConversation", dir)
		}
		want, err := imagesDirForHistoryPath(sess.HistoryPath)
		if err != nil {
			t.Fatalf("imagesDirForHistoryPath(%q): %v", sess.HistoryPath, err)
		}
		if dir != want {
			t.Errorf("ImagesDir() = %q, want derived %q", dir, want)
		}
	})
}

// TestSessionSupportsVisionNilClient verifies SupportsVision is nil-safe.
func TestSessionSupportsVisionNilClient(t *testing.T) {
	if New(nil, "", nil, "", false).SupportsVision() {
		t.Error("SupportsVision() = true for a session with no client, want false")
	}
}
