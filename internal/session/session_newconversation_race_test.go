package session

import (
	"sync"
	"testing"
)

// TestSessionStartNewConversationDoesNotInterleaveWithImageAppend pins the
// invariant that StartNewConversation and AppendToolResultWithImages exclude
// each other on imgMu. The TUI's /new reaches StartNewConversation (via
// BaseOrchestrator.Reset) while a run goroutine may be mid-append; if the two
// interleave, StartNewConversation replaces HistoryPath (and clears imageDir)
// between the image blob write and the history append, so the ref is recorded
// in the new history while its blob stays behind in the old images directory.
// Every later request then renders "[image unavailable: ...]" with no error
// anywhere. Under -race this test fails if that lock is ever dropped again:
// the two goroutines touch History, HistoryPath, imageDir and requestSessionID
// concurrently. The appended tool result must also never report an error,
// whichever conversation it lands in.
func TestSessionStartNewConversationDoesNotInterleaveWithImageAppend(t *testing.T) {
	// StartNewConversation resolves the new history directory through the
	// package-level SessionDir, so isolate it (restored in t.Cleanup).
	attachTestIsolateSessionDir(t)

	sess := attachTestSession(t, true)

	// Prepare one blob up front and reuse it for every append: PutImage is
	// content addressed, so the whole stress run writes a single blob per
	// images directory instead of one per iteration.
	src := testImagePNG(t, 8, 8, 10)
	blob, _, w, h, err := PrepareImage(src)
	if err != nil {
		t.Fatalf("PrepareImage: %v", err)
	}
	pending := []PendingImage{{Name: "a.png", Data: blob, Width: w, Height: h}}

	const iterations = 200

	var wg sync.WaitGroup
	wg.Add(2)

	// The run goroutine: append a tool result carrying one image, repeatedly.
	go func() {
		defer wg.Done()
		for i := 0; i < iterations; i++ {
			if err := sess.AppendToolResultWithImages("tc_1", "text", pending); err != nil {
				t.Errorf("AppendToolResultWithImages (iteration %d) returned error: %v", i, err)
				return
			}
		}
	}()

	// The TUI's /new: reset the conversation while the appends are running.
	go func() {
		defer wg.Done()
		for i := 0; i < iterations; i++ {
			if err := sess.StartNewConversation(); err != nil {
				t.Errorf("StartNewConversation (iteration %d) returned error: %v", i, err)
				return
			}
		}
	}()

	wg.Wait()
}
