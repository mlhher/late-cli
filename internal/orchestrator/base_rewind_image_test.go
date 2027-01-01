package orchestrator

import (
	"late/internal/client"
	"late/internal/session"
	"os"
	"path/filepath"
	"testing"
)

// redirectSessionDir points the shared sessions directory at dir for the
// duration of the test and restores the previous value in t.Cleanup, so the
// .meta.json sidecar Rewind writes never leaves the temp dir.
func redirectSessionDir(t *testing.T, dir string) {
	t.Helper()
	original := session.SessionDir
	session.SessionDir = func() (string, error) { return dir, nil }
	t.Cleanup(func() { session.SessionDir = original })
}

// imageRefMessage builds a role:"tool" message in the shape the session writes
// when a tool returns an image: a leading text part ("Image file: <caption>")
// followed by the late image ref part pointing at the stored blob.
func imageRefMessage(caption, blobName, imageName string) client.ChatMessage {
	return client.ChatMessage{
		Role: "tool",
		Content: client.MessageContent{
			Parts: []client.ContentPart{
				{Type: client.ContentPartText, Text: "Image file: " + caption},
				{
					Type:        client.ContentPartImageRef,
					ImageRef:    blobName,
					ImageName:   imageName,
					ImageWidth:  10,
					ImageHeight: 10,
				},
			},
		},
	}
}

// TestRewind_PrunesOrphanedImageBlobs pins the image sweep on Rewind: the blob
// of the message that stays in history keeps its file, and the blob of the
// message truncated away is deleted.
func TestRewind_PrunesOrphanedImageBlobs(t *testing.T) {
	dir := t.TempDir()
	redirectSessionDir(t, dir)

	historyPath := filepath.Join(dir, "session-test.json")
	c := client.NewClient(client.Config{BaseURL: "http://localhost:9931"})
	sess := session.New(c, historyPath, nil, "", false)

	imgDir, ok := sess.ImagesDir()
	if !ok {
		t.Fatalf("ImagesDir() unusable for history path %q", historyPath)
	}

	nameA, _, err := session.PutImage(imgDir, []byte("first image bytes"))
	if err != nil {
		t.Fatalf("PutImage(a) error = %v", err)
	}
	nameB, _, err := session.PutImage(imgDir, []byte("second image bytes"))
	if err != nil {
		t.Fatalf("PutImage(b) error = %v", err)
	}

	history := []client.ChatMessage{
		imageRefMessage("a", nameA, "a.jpg"),
		imageRefMessage("b", nameB, "b.jpg"),
	}
	if err := session.SaveHistory(historyPath, history); err != nil {
		t.Fatalf("SaveHistory() error = %v", err)
	}
	sess.History = history

	orch := NewBaseOrchestrator("test-orch", sess, nil, 10)
	if err := orch.Rewind(1); err != nil {
		t.Fatalf("Rewind(1) error = %v", err)
	}

	if len(sess.History) != 1 {
		t.Fatalf("len(sess.History) = %d, want 1", len(sess.History))
	}
	if _, err := os.Stat(filepath.Join(imgDir, nameA)); err != nil {
		t.Errorf("blob A was pruned but its message is still in history: %v", err)
	}
	if _, err := os.Stat(filepath.Join(imgDir, nameB)); !os.IsNotExist(err) {
		t.Errorf("blob B still exists after the rewind truncated its only reference (stat err = %v)", err)
	}
}

// TestRewind_NoImagesDirIsANoop pins the best-effort contract: a session whose
// images directory was never created rewinds exactly as before, with no error
// from the image sweep.
func TestRewind_NoImagesDirIsANoop(t *testing.T) {
	dir := t.TempDir()
	redirectSessionDir(t, dir)

	historyPath := filepath.Join(dir, "session-noimg.json")
	history := []client.ChatMessage{
		{Role: "user", Content: client.TextContent("Msg 1")},
		{Role: "assistant", Content: client.TextContent("Reply 1")},
		{Role: "user", Content: client.TextContent("Msg 2")},
	}
	if err := session.SaveHistory(historyPath, history); err != nil {
		t.Fatalf("SaveHistory() error = %v", err)
	}

	c := client.NewClient(client.Config{BaseURL: "http://localhost:9931"})
	sess := session.New(c, historyPath, history, "", false)
	imgDir, ok := sess.ImagesDir()
	if !ok {
		t.Fatalf("ImagesDir() unusable for history path %q", historyPath)
	}
	if _, err := os.Stat(imgDir); !os.IsNotExist(err) {
		t.Fatalf("images directory %q exists before the rewind (stat err = %v), cannot pin the no-op path", imgDir, err)
	}

	orch := NewBaseOrchestrator("test-orch", sess, nil, 10)
	if err := orch.Rewind(1); err != nil {
		t.Fatalf("Rewind(1) error = %v, want nil for a session with no images directory", err)
	}

	if _, err := os.Stat(imgDir); !os.IsNotExist(err) {
		t.Errorf("rewind created the images directory %q (stat err = %v)", imgDir, err)
	}
}
