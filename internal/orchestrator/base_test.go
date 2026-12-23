package orchestrator

import (
	"context"
	"encoding/json"
	"fmt"
	"late/internal/client"
	"late/internal/common"
	"late/internal/session"
	"late/internal/tool"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestBaseOrchestrator_ResetContextIfCancelledPreservesConfiguration(t *testing.T) {
	o := NewBaseOrchestrator("test-orch", nil, nil, 10)

	ctx, cancel := context.WithCancel(context.WithValue(
		context.Background(), common.SkipConfirmationKey, true,
	))
	cancel()
	o.ctx = ctx

	o.resetContextIfCancelled()

	if err := o.ctx.Err(); err != nil {
		t.Fatalf("reset context is still cancelled: %v", err)
	}
	if skip, ok := o.ctx.Value(common.SkipConfirmationKey).(bool); !ok || !skip {
		t.Fatal("reset context lost SkipConfirmationKey")
	}
}

func TestBaseOrchestrator_Rewind(t *testing.T) {
	tmpDir, err := os.MkdirTemp("", "late-orchestrator-test-*")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(tmpDir)
	originalSessionDir := session.SessionDir
	session.SessionDir = func() (string, error) { return tmpDir, nil }
	t.Cleanup(func() { session.SessionDir = originalSessionDir })

	historyPath := filepath.Join(tmpDir, "history.json")
	history := []client.ChatMessage{
		{Role: "user", Content: client.TextContent("Msg 1")},
		{Role: "assistant", Content: client.TextContent("Reply 1")},
		{Role: "user", Content: client.TextContent("Msg 2")},
		{Role: "assistant", Content: client.TextContent("Reply 2")},
	}

	c := client.NewClient(client.Config{BaseURL: "http://localhost:9931"})
	sess := session.New(c, historyPath, history, "", false)
	o := NewBaseOrchestrator("test-orch", sess, nil, 10)

	// Test invalid rewind index
	if err := o.Rewind(-1); err == nil {
		t.Error("Expected error for negative index, got nil")
	}
	if err := o.Rewind(5); err == nil {
		t.Error("Expected error for out-of-bounds index, got nil")
	}

	// Rewind to index 2 (Msg 2)
	// After rewinding to index 2, history should contain index 0 and 1: Msg 1 and Reply 1.
	if err := o.Rewind(2); err != nil {
		t.Fatalf("Failed to rewind: %v", err)
	}

	updatedHistory := o.History()
	if len(updatedHistory) != 2 {
		t.Fatalf("Expected history length 2, got %d", len(updatedHistory))
	}
	if updatedHistory[0].Content.String() != "Msg 1" {
		t.Errorf("Expected first message 'Msg 1', got %q", updatedHistory[0].Content.String())
	}
	if updatedHistory[1].Content.String() != "Reply 1" {
		t.Errorf("Expected second message 'Reply 1', got %q", updatedHistory[1].Content.String())
	}
}

func TestBaseOrchestrator_ResetStartsNewConversation(t *testing.T) {
	tmpDir := t.TempDir()
	originalSessionDir := session.SessionDir
	session.SessionDir = func() (string, error) { return tmpDir, nil }
	t.Cleanup(func() { session.SessionDir = originalSessionDir })
	originalPath := filepath.Join(tmpDir, "session-original.json")
	history := []client.ChatMessage{
		{Role: "user", Content: client.TextContent("keep me")},
		{Role: "assistant", Content: client.TextContent("preserved")},
	}

	if err := session.SaveHistory(originalPath, history); err != nil {
		t.Fatal(err)
	}

	sess := session.New(nil, originalPath, history, "", false)
	var todos []tool.Todo
	var todoMu sync.Mutex
	createTodos := tool.CreateTodosTool{Todos: &todos, Mu: &todoMu}
	listTodos := tool.ListTodosTool{Todos: &todos, Mu: &todoMu}
	sess.Registry.Register(createTodos)
	sess.Registry.Register(listTodos)
	ctx := context.WithValue(context.Background(), common.OrchestratorIDKey, common.MainAgentID)
	if _, err := createTodos.Execute(ctx, json.RawMessage(`{"todos":["old conversation task"]}`)); err != nil {
		t.Fatalf("creating todo: %v", err)
	}
	o := NewBaseOrchestrator("test-orch", sess, nil, 10)
	if err := o.Reset(); err != nil {
		t.Fatalf("Reset() error = %v", err)
	}

	preserved, err := session.LoadHistory(originalPath)
	if err != nil {
		t.Fatal(err)
	}
	if len(preserved) != 2 || preserved[0].Content.String() != "keep me" {
		t.Fatalf("original history was not preserved: %#v", preserved)
	}
	if len(o.History()) != 0 {
		t.Fatalf("new conversation history length = %d, want 0", len(o.History()))
	}
	if got := listTodos.GetTodos(); len(got) != 0 {
		t.Fatalf("new conversation retained todos: %#v", got)
	}
	if sess.HistoryPath == originalPath {
		t.Fatal("new conversation reused the original history path")
	}
	if filepath.Dir(sess.HistoryPath) != tmpDir {
		t.Fatalf("new history directory = %q, want %q", filepath.Dir(sess.HistoryPath), tmpDir)
	}
	newPath := sess.HistoryPath
	if err := sess.AddUserMessage("new chat"); err != nil {
		t.Fatalf("saving new conversation: %v", err)
	}
	newHistory, err := session.LoadHistory(newPath)
	if err != nil {
		t.Fatal(err)
	}
	if len(newHistory) != 1 || newHistory[0].Content.String() != "new chat" {
		t.Fatalf("new history was not saved separately: %#v", newHistory)
	}
	preserved, err = session.LoadHistory(originalPath)
	if err != nil {
		t.Fatal(err)
	}
	if len(preserved) != 2 {
		t.Fatalf("saving the new conversation changed original history: %#v", preserved)
	}
}

func TestBaseOrchestrator_AddChildSetsParentAndSendsEvent(t *testing.T) {
	parent := NewBaseOrchestrator("parent", nil, nil, 10)
	child := NewBaseOrchestrator("child", nil, nil, 10)

	parent.AddChild(child)

	if child.Parent() == nil || child.Parent().ID() != "parent" {
		t.Fatalf("expected child parent to be 'parent', got %v", child.Parent())
	}

	select {
	case ev := <-parent.Events():
		added, ok := ev.(common.ChildAddedEvent)
		if !ok {
			t.Fatalf("expected ChildAddedEvent, got %T", ev)
		}
		if added.ParentID != "parent" || added.Child.ID() != "child" {
			t.Fatalf("unexpected ChildAddedEvent: %#v", added)
		}
	default:
		t.Fatal("expected ChildAddedEvent on parent eventCh")
	}
}

func TestBaseOrchestrator_CancelPropagatesToChildren(t *testing.T) {
	parent := NewBaseOrchestrator("parent", nil, nil, 10)
	child1 := NewBaseOrchestrator("child1", nil, nil, 10)
	child2 := NewBaseOrchestrator("child2", nil, nil, 10)

	parent.AddChild(child1)
	parent.AddChild(child2)

	parent.Cancel()

	if !parent.IsStopRequested() {
		t.Fatal("expected parent stop to be requested")
	}
	if !child1.IsStopRequested() {
		t.Fatal("expected child1 stop to be requested")
	}
	if !child2.IsStopRequested() {
		t.Fatal("expected child2 stop to be requested")
	}
}

func TestNextChildID_FormatAndMonotonic(t *testing.T) {
	o := NewBaseOrchestrator("parent", session.New(nil, "", nil, "", false), nil, 0)

	var got []string
	for i := 0; i < 3; i++ {
		id, err := o.NextChildID("researcher")
		if err != nil {
			t.Fatalf("NextChildID() error = %v", err)
		}
		got = append(got, id)
	}
	id, err := o.NextChildID("coder")
	if err != nil {
		t.Fatalf("NextChildID() error = %v", err)
	}
	got = append(got, id)

	want := []string{
		"researcher-subagent-0",
		"researcher-subagent-1",
		"researcher-subagent-2",
		// The counter is global per parent, NOT per type.
		"coder-subagent-3",
	}

	if len(got) != len(want) {
		t.Fatalf("got %d IDs, want %d", len(got), len(want))
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("ID %d = %q, want %q", i, got[i], want[i])
		}
	}
}

func TestNextChildID_Concurrent(t *testing.T) {
	o := NewBaseOrchestrator("parent", session.New(nil, "", nil, "", false), nil, 0)

	const goroutines = 64
	const perGoroutine = 16

	var mu sync.Mutex
	ids := make([]string, 0, goroutines*perGoroutine)

	var wg sync.WaitGroup
	for g := 0; g < goroutines; g++ {
		wg.Add(1)
		go func(g int) {
			defer wg.Done()
			for i := 0; i < perGoroutine; i++ {
				id, err := o.NextChildID("researcher")
				if err != nil {
					t.Errorf("NextChildID() error = %v", err)
					return
				}
				mu.Lock()
				ids = append(ids, id)
				mu.Unlock()
			}
			// Interleave lightweight child registration to ensure concurrent
			// AddChild calls don't interfere with ID minting.
			o.AddChild(NewBaseOrchestrator(fmt.Sprintf("dummy-%d", g), nil, nil, 0))
		}(g)
	}
	wg.Wait()

	if len(ids) != goroutines*perGoroutine {
		t.Fatalf("minted %d IDs, want %d", len(ids), goroutines*perGoroutine)
	}

	seen := make(map[string]struct{}, len(ids))
	for _, id := range ids {
		if _, dup := seen[id]; dup {
			t.Fatalf("duplicate ID minted: %q", id)
		}
		seen[id] = struct{}{}
	}

	if n := len(o.Children()); n != goroutines {
		t.Errorf("Children() length = %d, want %d", n, goroutines)
	}
}

func TestNextChildIDPersistsSequenceForResume(t *testing.T) {
	tmpDir := t.TempDir()
	originalSessionDir := session.SessionDir
	session.SessionDir = func() (string, error) { return tmpDir, nil }
	t.Cleanup(func() { session.SessionDir = originalSessionDir })

	historyPath := filepath.Join(tmpDir, "session-test.json")
	sess := session.New(nil, historyPath, nil, "", false)
	sess.SetSubagentMetadata(4, nil)
	o := NewBaseOrchestrator("parent", sess, nil, 0)

	id, err := o.NextChildID("researcher")
	if err != nil {
		t.Fatalf("NextChildID() error = %v", err)
	}
	if id != "researcher-subagent-4" {
		t.Fatalf("NextChildID() = %q, want researcher-subagent-4", id)
	}

	meta, err := session.LoadSessionMeta("session-test")
	if err != nil {
		t.Fatalf("LoadSessionMeta() error = %v", err)
	}
	if meta.SubagentSeq != 5 {
		t.Fatalf("SubagentSeq = %d, want 5", meta.SubagentSeq)
	}

	resumed := session.New(nil, historyPath, nil, "", false)
	resumed.SetSubagentMetadata(meta.SubagentSeq, meta.SaveSubagentHistories)
	resumedOrchestrator := NewBaseOrchestrator("parent", resumed, nil, 0)
	resumedID, err := resumedOrchestrator.NextChildID("coder")
	if err != nil {
		t.Fatalf("resumed NextChildID() error = %v", err)
	}
	if resumedID != "coder-subagent-5" {
		t.Errorf("resumed NextChildID() = %q, want coder-subagent-5", resumedID)
	}
}

func TestBaseOrchestrator_Execute_EmptyTextDoesNotAddMessage(t *testing.T) {
	// Execute's run loop commits via AddAssistantMessageWithTools →
	// saveAndNotify → UpdateSessionMetadata, which writes the .meta.json
	// sidecar into the global sessions dir. Redirect it so nothing leaves
	// the temp dir.
	tmpDir := t.TempDir()
	originalSessionDir := session.SessionDir
	session.SessionDir = func() (string, error) { return tmpDir, nil }
	t.Cleanup(func() { session.SessionDir = originalSessionDir })

	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("data: [DONE]\n\n"))
	}))
	defer ts.Close()

	historyPath := filepath.Join(tmpDir, "session.json")
	initial := []client.ChatMessage{
		{Role: "user", Content: client.TextContent("initial goal")},
	}
	c := client.NewClient(client.Config{BaseURL: ts.URL})
	sess := session.New(c, historyPath, initial, "", false)
	o := NewBaseOrchestrator("test", sess, nil, 1)

	_, _ = o.Execute("")

	userMsgCount := 0
	for _, msg := range o.History() {
		if msg.Role == "user" {
			userMsgCount++
			if msg.Content.String() != "initial goal" {
				t.Fatalf("unexpected user message in history: %#v", msg)
			}
		}
	}
	if userMsgCount != 1 {
		t.Fatalf("expected exactly 1 user message, got %d", userMsgCount)
	}
}

func TestBaseOrchestrator_DrainQueuedMessages(t *testing.T) {
	tmpDir := t.TempDir()
	historyPath := filepath.Join(tmpDir, "session.json")
	c := client.NewClient(client.Config{BaseURL: "http://localhost:0"})
	sess := session.New(c, historyPath, nil, "", false)
	o := NewBaseOrchestrator("test", sess, nil, 1)

	// Simulate orchestrator is currently running
	o.isRunning = true

	// Submit queued messages
	if err := o.Submit("queued 1", nil); err != nil {
		t.Fatalf("Submit error: %v", err)
	}
	if err := o.Submit("queued 2", nil); err != nil {
		t.Fatalf("Submit error: %v", err)
	}

	queued := o.QueuedMessages()
	if len(queued) != 2 || queued[0] != "queued 1" || queued[1] != "queued 2" {
		t.Fatalf("QueuedMessages() = %v, want [queued 1, queued 2]", queued)
	}

	drained := o.DrainQueuedMessages()
	if len(drained) != 2 || drained[0] != "queued 1" || drained[1] != "queued 2" {
		t.Fatalf("DrainQueuedMessages() = %v, want [queued 1, queued 2]", drained)
	}

	// After draining, QueuedMessages should be empty
	if len(o.QueuedMessages()) != 0 {
		t.Fatalf("QueuedMessages() after drain = %v, want empty", o.QueuedMessages())
	}

	// Subsequent drain returns nil
	if o.DrainQueuedMessages() != nil {
		t.Fatalf("DrainQueuedMessages() second call want nil")
	}
}

func TestBaseOrchestrator_CancelClearsQueuedMessages(t *testing.T) {
	tmpDir := t.TempDir()
	historyPath := filepath.Join(tmpDir, "session.json")
	c := client.NewClient(client.Config{BaseURL: "http://localhost:0"})
	sess := session.New(c, historyPath, nil, "", false)
	o := NewBaseOrchestrator("test", sess, nil, 1)

	o.isRunning = true
	_ = o.Submit("queued prompt", nil)

	if len(o.QueuedMessages()) != 1 {
		t.Fatalf("expected 1 queued message")
	}

	o.Cancel()

	if len(o.QueuedMessages()) != 0 {
		t.Fatalf("Cancel() did not clear queued messages: %v", o.QueuedMessages())
	}
}

func TestBaseOrchestrator_CancelDuringRunDoesNotCommitQueuedMessages(t *testing.T) {
	// The "turn 1" submit runs a full turn: AddUserMessage + the run-loop's
	// AddAssistantMessageWithTools both persist via saveAndNotify →
	// UpdateSessionMetadata, writing the .meta.json sidecar into the global
	// sessions dir. Redirect it so nothing leaves the temp dir.
	tmpDir := t.TempDir()
	originalSessionDir := session.SessionDir
	session.SessionDir = func() (string, error) { return tmpDir, nil }
	t.Cleanup(func() { session.SessionDir = originalSessionDir })

	// Setup a server that holds the connection until cancelled
	holdCh := make(chan struct{})
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		w.(http.Flusher).Flush()
		<-holdCh
	}))
	defer ts.Close()
	defer close(holdCh)

	historyPath := filepath.Join(tmpDir, "session.json")
	c := client.NewClient(client.Config{BaseURL: ts.URL})
	sess := session.New(c, historyPath, nil, "", false)
	o := NewBaseOrchestrator("test", sess, nil, 5)

	// Start initial turn
	if err := o.Submit("turn 1", nil); err != nil {
		t.Fatalf("Submit turn 1 failed: %v", err)
	}

	// Wait briefly so run() starts
	time.Sleep(50 * time.Millisecond)

	// Queue turn 2
	if err := o.Submit("turn 2", nil); err != nil {
		t.Fatalf("Submit turn 2 failed: %v", err)
	}

	// Drain queued messages (simulating user pressing ctrl+g)
	drained := o.DrainQueuedMessages()
	if len(drained) != 1 || drained[0] != "turn 2" {
		t.Fatalf("drained = %v, want [turn 2]", drained)
	}

	// Cancel orchestrator
	o.Cancel()

	// Wait for run() to finish
	deadline := time.Now().Add(2 * time.Second)
	for {
		o.mu.RLock()
		running := o.isRunning
		o.mu.RUnlock()
		if !running || time.Now().After(deadline) {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}

	o.mu.RLock()
	running := o.isRunning
	o.mu.RUnlock()
	if running {
		t.Fatalf("orchestrator is still running after Cancel()")
	}

	// Verify that "turn 2" was NEVER committed to session history
	for _, m := range o.History() {
		if m.Content.String() == "turn 2" {
			t.Fatalf("turn 2 was committed to session history despite cancellation")
		}
	}
}

// TestSetBootstrapGateClosedChannelIsNoOp pins the --prompt path contract:
// the gate channel is closed before the first run, so the worker-goroutine
// wait must return immediately instead of blocking or panicking.
func TestSetBootstrapGateClosedChannelIsNoOp(t *testing.T) {
	o := NewBaseOrchestrator("gate-test", nil, nil, 0)
	ready := make(chan struct{})
	close(ready)

	o.SetBootstrapGate(ready)

	select {
	case <-o.bootstrapGate:
		// already closed: the worker's <-gate returns immediately
	default:
		t.Fatal("gate channel was closed, but receiving from it blocked")
	}
}

// TestSubmitGatedWithholdsRequestUntilGateCloses drives the gate end to
// end: while the gate is open, run() must not let a request out, and once
// the gate closes the withheld run must proceed and complete.
func TestSubmitGatedWithholdsRequestUntilGateCloses(t *testing.T) {
	tmpDir := t.TempDir()
	originalSessionDir := session.SessionDir
	session.SessionDir = func() (string, error) { return tmpDir, nil }
	t.Cleanup(func() { session.SessionDir = originalSessionDir })

	// Only the LLM request itself is counted: a turn also issues auxiliary
	// /props and /v1/models GETs that are not the request the gate holds.
	var requests atomic.Int32
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/chat/completions") {
			requests.Add(1)
		}
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("data: [DONE]\n\n"))
	}))
	defer ts.Close()

	historyPath := filepath.Join(tmpDir, "session.json")
	c := client.NewClient(client.Config{BaseURL: ts.URL})
	sess := session.New(c, historyPath, nil, "", false)
	o := NewBaseOrchestrator("gate-withhold", sess, nil, 1)

	ready := make(chan struct{})
	o.SetBootstrapGate(ready)

	if err := o.Submit("hello", nil); err != nil {
		t.Fatalf("Submit failed: %v", err)
	}
	time.Sleep(50 * time.Millisecond)
	if got := requests.Load(); got != 0 {
		t.Fatalf("expected 0 LLM requests while the gate is open, got %d", got)
	}

	close(ready)

	deadline := time.Now().Add(2 * time.Second)
	for {
		o.mu.RLock()
		running := o.isRunning
		o.mu.RUnlock()
		if !running || time.Now().After(deadline) {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	o.mu.RLock()
	running := o.isRunning
	o.mu.RUnlock()
	if running {
		t.Fatalf("orchestrator is still running after the gate closed")
	}
	if got := requests.Load(); got != 1 {
		t.Fatalf("expected exactly 1 LLM request after the gate closed, got %d", got)
	}
}

// TestSubmitGatedCancelDuringGateAbortsBeforeRequest pins the stop-during-
// bootstrap contract: a Cancel() while run() is waiting on the gate aborts
// the run before any request goes out, and the stop is still honored
// (StopRequestedEvent) instead of being silently dropped.
func TestSubmitGatedCancelDuringGateAbortsBeforeRequest(t *testing.T) {
	tmpDir := t.TempDir()
	originalSessionDir := session.SessionDir
	session.SessionDir = func() (string, error) { return tmpDir, nil }
	t.Cleanup(func() { session.SessionDir = originalSessionDir })

	// Only the LLM request itself is counted: a turn also issues auxiliary
	// /props and /v1/models GETs that are not the request the gate holds.
	var requests atomic.Int32
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/chat/completions") {
			requests.Add(1)
		}
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("data: [DONE]\n\n"))
	}))
	defer ts.Close()

	historyPath := filepath.Join(tmpDir, "session.json")
	c := client.NewClient(client.Config{BaseURL: ts.URL})
	sess := session.New(c, historyPath, nil, "", false)
	o := NewBaseOrchestrator("gate-abort", sess, nil, 1)

	var notifyMu sync.Mutex
	notified := []bool{}
	o.SetBootstrapGateWaitNotifier(func(isWaiting bool) {
		notifyMu.Lock()
		notified = append(notified, isWaiting)
		notifyMu.Unlock()
	})

	ready := make(chan struct{})
	o.SetBootstrapGate(ready)

	if err := o.Submit("hello", nil); err != nil {
		t.Fatalf("Submit failed: %v", err)
	}
	time.Sleep(50 * time.Millisecond)
	if got := requests.Load(); got != 0 {
		t.Fatalf("expected 0 LLM requests while the gate is open, got %d", got)
	}

	o.Cancel()

	deadline := time.Now().Add(2 * time.Second)
	for {
		o.mu.RLock()
		running := o.isRunning
		o.mu.RUnlock()
		if !running || time.Now().After(deadline) {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	o.mu.RLock()
	running := o.isRunning
	o.mu.RUnlock()
	if running {
		t.Fatalf("orchestrator is still running after Cancel()")
	}
	if got := requests.Load(); got != 0 {
		t.Fatalf("expected 0 LLM requests after a stop during the gate wait, got %d", got)
	}

	stopRequested := false
drain:
	for {
		select {
		case ev := <-o.Events():
			if _, ok := ev.(common.StopRequestedEvent); ok {
				stopRequested = true
			}
		default:
			break drain
		}
	}
	if !stopRequested {
		t.Fatal("expected a StopRequestedEvent after a stop during the gate wait")
	}

	notifyMu.Lock()
	gotNotified := append([]bool{}, notified...)
	notifyMu.Unlock()
	if len(gotNotified) != 2 || gotNotified[0] != true || gotNotified[1] != false {
		t.Fatalf("gate-wait notifier fired %v, want exactly [true false] on the stop path", gotNotified)
	}
}

// TestSubmitGatedProceedsOnTimeoutWithoutWedging pins the degraded path: a
// gate that never closes must not wedge the first request or the TUI —
// run() proceeds on the bootstrapGateTimeout, degraded, with a diagnostic.
func TestSubmitGatedProceedsOnTimeoutWithoutWedging(t *testing.T) {
	tmpDir := t.TempDir()
	originalSessionDir := session.SessionDir
	session.SessionDir = func() (string, error) { return tmpDir, nil }
	t.Cleanup(func() { session.SessionDir = originalSessionDir })

	// Only the LLM request itself is counted: a turn also issues auxiliary
	// /props and /v1/models GETs that are not the request the gate holds.
	var requests atomic.Int32
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/chat/completions") {
			requests.Add(1)
		}
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("data: [DONE]\n\n"))
	}))
	defer ts.Close()

	historyPath := filepath.Join(tmpDir, "session.json")
	c := client.NewClient(client.Config{BaseURL: ts.URL})
	sess := session.New(c, historyPath, nil, "", false)
	o := NewBaseOrchestrator("gate-timeout", sess, nil, 1)
	o.bootstrapGateTimeout = 50 * time.Millisecond

	ready := make(chan struct{}) // never closed
	o.SetBootstrapGate(ready)

	if err := o.Submit("hello", nil); err != nil {
		t.Fatalf("Submit failed: %v", err)
	}

	deadline := time.Now().Add(2 * time.Second)
	for {
		o.mu.RLock()
		running := o.isRunning
		o.mu.RUnlock()
		if !running || time.Now().After(deadline) {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	o.mu.RLock()
	running := o.isRunning
	o.mu.RUnlock()
	if running {
		t.Fatalf("run wedged on the never-closing gate")
	}
	if got := requests.Load(); got != 1 {
		t.Fatalf("expected exactly 1 LLM request after the gate timeout, got %d", got)
	}
}

// TestSubmitGatedTimeoutClearsGateForSubsequentRuns pins the one-shot
// contract: a gate that times out on the first wait is consumed (the
// field is cleared), so a later submit passes through immediately instead
// of paying the full timeout again.
func TestSubmitGatedTimeoutClearsGateForSubsequentRuns(t *testing.T) {
	tmpDir := t.TempDir()
	originalSessionDir := session.SessionDir
	session.SessionDir = func() (string, error) { return tmpDir, nil }
	t.Cleanup(func() { session.SessionDir = originalSessionDir })

	// Only the LLM request itself is counted: a turn also issues auxiliary
	// /props and /v1/models GETs that are not the request the gate holds.
	var requests atomic.Int32
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/chat/completions") {
			requests.Add(1)
		}
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("data: [DONE]\n\n"))
	}))
	defer ts.Close()

	historyPath := filepath.Join(tmpDir, "session.json")
	c := client.NewClient(client.Config{BaseURL: ts.URL})
	sess := session.New(c, historyPath, nil, "", false)
	o := NewBaseOrchestrator("gate-one-shot", sess, nil, 1)
	o.bootstrapGateTimeout = 100 * time.Millisecond

	ready := make(chan struct{}) // never closed
	o.SetBootstrapGate(ready)

	if err := o.Submit("first", nil); err != nil {
		t.Fatalf("first Submit failed: %v", err)
	}
	deadline := time.Now().Add(2 * time.Second)
	for {
		o.mu.RLock()
		running := o.isRunning
		o.mu.RUnlock()
		if !running || time.Now().After(deadline) {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	o.mu.RLock()
	running := o.isRunning
	gateCleared := o.bootstrapGate == nil
	o.mu.RUnlock()
	if running {
		t.Fatalf("first run still running after the gate timeout")
	}
	if !gateCleared {
		t.Fatal("timed-out gate was not consumed: bootstrapGate is still set")
	}

	// Simulate the 30s default scale: with the gate still installed the
	// second run would block 10s on the open gate; the one-shot clear must
	// let it through immediately.
	o.bootstrapGateTimeout = 10 * time.Second
	if err := o.Submit("second", nil); err != nil {
		t.Fatalf("second Submit failed: %v", err)
	}
	deadline = time.Now().Add(1 * time.Second)
	for {
		o.mu.RLock()
		running = o.isRunning
		o.mu.RUnlock()
		if !running || time.Now().After(deadline) {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	o.mu.RLock()
	running = o.isRunning
	o.mu.RUnlock()
	if running {
		t.Fatalf("second run wedged on a gate that was already consumed")
	}
	if got := requests.Load(); got != 2 {
		t.Fatalf("expected exactly 2 LLM requests, got %d", got)
	}
}

// TestBootstrapGateWaitNotifierFiresOnStartAndTimeoutEnd pins the
// gate-wait notification on the timeout outcome: the notifier fires true
// when run() starts waiting and false when the wait times out, and the
// timeout diagnostic still lands after the clear.
func TestBootstrapGateWaitNotifierFiresOnStartAndTimeoutEnd(t *testing.T) {
	tmpDir := t.TempDir()
	originalSessionDir := session.SessionDir
	session.SessionDir = func() (string, error) { return tmpDir, nil }
	t.Cleanup(func() { session.SessionDir = originalSessionDir })

	// Only the LLM request itself is counted: a turn also issues auxiliary
	// /props and /v1/models GETs that are not the request the gate holds.
	var requests atomic.Int32
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/chat/completions") {
			requests.Add(1)
		}
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("data: [DONE]\n\n"))
	}))
	defer ts.Close()

	historyPath := filepath.Join(tmpDir, "session.json")
	c := client.NewClient(client.Config{BaseURL: ts.URL})
	sess := session.New(c, historyPath, nil, "", false)
	o := NewBaseOrchestrator("gate-notify-timeout", sess, nil, 1)
	o.bootstrapGateTimeout = 50 * time.Millisecond

	var notifyMu sync.Mutex
	notified := []bool{}
	o.SetBootstrapGateWaitNotifier(func(isWaiting bool) {
		notifyMu.Lock()
		notified = append(notified, isWaiting)
		notifyMu.Unlock()
	})

	var diagMu sync.Mutex
	var diags []string
	o.SetDiagnostics(func(msg string) {
		diagMu.Lock()
		diags = append(diags, msg)
		diagMu.Unlock()
	})

	ready := make(chan struct{}) // never closed
	o.SetBootstrapGate(ready)

	if err := o.Submit("hello", nil); err != nil {
		t.Fatalf("Submit failed: %v", err)
	}

	deadline := time.Now().Add(2 * time.Second)
	for {
		o.mu.RLock()
		running := o.isRunning
		o.mu.RUnlock()
		if !running || time.Now().After(deadline) {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	o.mu.RLock()
	running := o.isRunning
	o.mu.RUnlock()
	if running {
		t.Fatalf("run wedged on the never-closing gate")
	}

	notifyMu.Lock()
	gotNotified := append([]bool{}, notified...)
	notifyMu.Unlock()
	if len(gotNotified) != 2 || gotNotified[0] != true || gotNotified[1] != false {
		t.Fatalf("gate-wait notifier fired %v, want exactly [true false]", gotNotified)
	}

	diagMu.Lock()
	gotDiags := append([]string{}, diags...)
	diagMu.Unlock()
	timedOutReported := false
	for _, line := range gotDiags {
		if strings.Contains(line, "bootstrap did not finish") {
			timedOutReported = true
		}
	}
	if !timedOutReported {
		t.Fatalf("expected the gate-timeout diagnostic, got %q", gotDiags)
	}

	if got := requests.Load(); got != 1 {
		t.Fatalf("expected exactly 1 LLM request, got %d", got)
	}
}

// TestBootstrapGateWaitNotifierFiresOnStartWhenGateCloses pins the
// gate-close outcome: the notifier fires true when the wait starts and
// false when the gate closes, and no timeout diagnostic is reported.
func TestBootstrapGateWaitNotifierFiresOnStartWhenGateCloses(t *testing.T) {
	tmpDir := t.TempDir()
	originalSessionDir := session.SessionDir
	session.SessionDir = func() (string, error) { return tmpDir, nil }
	t.Cleanup(func() { session.SessionDir = originalSessionDir })

	// Only the LLM request itself is counted: a turn also issues auxiliary
	// /props and /v1/models GETs that are not the request the gate holds.
	var requests atomic.Int32
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/chat/completions") {
			requests.Add(1)
		}
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("data: [DONE]\n\n"))
	}))
	defer ts.Close()

	historyPath := filepath.Join(tmpDir, "session.json")
	c := client.NewClient(client.Config{BaseURL: ts.URL})
	sess := session.New(c, historyPath, nil, "", false)
	o := NewBaseOrchestrator("gate-notify-close", sess, nil, 1)
	o.bootstrapGateTimeout = 5 * time.Second // must NOT fire: the gate closes first

	var notifyMu sync.Mutex
	notified := []bool{}
	o.SetBootstrapGateWaitNotifier(func(isWaiting bool) {
		notifyMu.Lock()
		notified = append(notified, isWaiting)
		notifyMu.Unlock()
	})

	var diagMu sync.Mutex
	var diags []string
	o.SetDiagnostics(func(msg string) {
		diagMu.Lock()
		diags = append(diags, msg)
		diagMu.Unlock()
	})

	ready := make(chan struct{})
	o.SetBootstrapGate(ready)

	if err := o.Submit("hello", nil); err != nil {
		t.Fatalf("Submit failed: %v", err)
	}
	time.Sleep(50 * time.Millisecond)
	close(ready)

	deadline := time.Now().Add(2 * time.Second)
	for {
		o.mu.RLock()
		running := o.isRunning
		o.mu.RUnlock()
		if !running || time.Now().After(deadline) {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	o.mu.RLock()
	running := o.isRunning
	o.mu.RUnlock()
	if running {
		t.Fatalf("run wedged after the gate closed")
	}

	notifyMu.Lock()
	gotNotified := append([]bool{}, notified...)
	notifyMu.Unlock()
	if len(gotNotified) != 2 || gotNotified[0] != true || gotNotified[1] != false {
		t.Fatalf("gate-wait notifier fired %v, want exactly [true false]", gotNotified)
	}

	diagMu.Lock()
	gotDiags := append([]string{}, diags...)
	diagMu.Unlock()
	for _, line := range gotDiags {
		if strings.Contains(line, "bootstrap did not finish") {
			t.Fatalf("gate closed before the timeout, but a timeout diagnostic was reported: %q", gotDiags)
		}
	}

	if got := requests.Load(); got != 1 {
		t.Fatalf("expected exactly 1 LLM request, got %d", got)
	}
}

// sentinelToolResult is what the recording middleware installed by the queue-gate
// tests returns. It is deliberately unlike queuedToolDeferralResult so a test can
// tell which side of the gate produced the result.
const sentinelToolResult = "sentinel middleware executed the tool call"

// newPendingToolCall is the dummy tool call pushed through the middleware chain.
// The gate never inspects the call, so the fields only need to be shaped like a
// real function call.
func newPendingToolCall() client.ToolCall {
	return client.ToolCall{
		Index:    0,
		ID:       "call_queue_gate_probe",
		Type:     "function",
		Function: client.FunctionCall{Name: "read_file", Arguments: "{}"},
	}
}

// newQueueGateOrchestrator returns an orchestrator whose only inner middleware is
// a sentinel that counts every invocation and returns sentinelToolResult. The
// count is what a test reads to see whether the queue gate let the call through.
// The session is nil on purpose: toolMiddlewares, hasQueuedMessages, Submit's busy
// branch and DrainQueuedMessages never touch it.
func newQueueGateOrchestrator(t *testing.T) (*BaseOrchestrator, *atomic.Int32) {
	t.Helper()

	sentinelInvocations := &atomic.Int32{}
	// The sentinel never calls next: it is the innermost wrapper, so reaching it
	// means the whole chain ran.
	sentinel := func(_ common.ToolRunner) common.ToolRunner {
		return func(_ context.Context, _ client.ToolCall) (string, error) {
			sentinelInvocations.Add(1)
			return sentinelToolResult, nil
		}
	}

	return NewBaseOrchestrator("queue-gate", nil, []common.ToolMiddleware{sentinel}, 1), sentinelInvocations
}

// queueMessageWhileRunning simulates the user sending a message mid-run: isRunning
// is set under mu first so Submit takes its busy branch, which appends to
// pendingMsgs and emits MessageQueuedEvent on the buffered eventCh without
// dereferencing the session.
func queueMessageWhileRunning(t *testing.T, orchestrator *BaseOrchestrator, text string) {
	t.Helper()

	orchestrator.mu.Lock()
	orchestrator.isRunning = true
	orchestrator.mu.Unlock()

	if err := orchestrator.Submit(text, nil); err != nil {
		t.Fatalf("Submit(%q) error = %v, want nil", text, err)
	}
}

// runPendingToolCall wraps the orchestrator's middleware chain the way
// executor.ExecuteToolCalls does — in reverse order, so the first middleware is
// outermost — and runs a dummy tool call through it.
func runPendingToolCall(orchestrator *BaseOrchestrator) (string, error) {
	baseRunner := common.ToolRunner(func(_ context.Context, tc client.ToolCall) (string, error) {
		return "executed " + tc.Function.Name, nil
	})

	middlewares := orchestrator.toolMiddlewares()
	runner := baseRunner
	for index := len(middlewares) - 1; index >= 0; index-- {
		runner = middlewares[index](runner)
	}
	return runner(context.Background(), newPendingToolCall())
}

// requireGateDeferral runs a tool call and requires the gate's deferral result,
// with no error and the sentinel unreached.
func requireGateDeferral(t *testing.T, orchestrator *BaseOrchestrator, sentinelInvocations *atomic.Int32) {
	t.Helper()

	result, err := runPendingToolCall(orchestrator)
	if err != nil {
		t.Fatalf("tool call error = %v, want nil", err)
	}
	if result != queuedToolDeferralResult {
		t.Fatalf("tool call result = %q, want the deferral result %q", result, queuedToolDeferralResult)
	}
	if got := sentinelInvocations.Load(); got != 0 {
		t.Fatalf("sentinel invocations = %d, want 0: a queued message must preempt the tool call", got)
	}
}

// TestToolMiddlewares_QueueGate pins the queue gate toolMiddlewares() prepends: a
// message queued while a tool call is pending replaces that call's result with
// queuedToolDeferralResult and never reaches the inner middlewares, and draining
// the queue lets calls through again.
func TestToolMiddlewares_QueueGate(t *testing.T) {
	t.Run("empty queue passes the call through", func(t *testing.T) {
		orchestrator, sentinelInvocations := newQueueGateOrchestrator(t)

		result, err := runPendingToolCall(orchestrator)

		if err != nil {
			t.Fatalf("tool call error = %v, want nil", err)
		}
		if got := sentinelInvocations.Load(); got != 1 {
			t.Fatalf("sentinel invocations = %d, want 1: the gate must not defer on an empty queue", got)
		}
		if result != sentinelToolResult {
			t.Fatalf("tool call result = %q, want the sentinel result %q, not the deferral result %q",
				result, sentinelToolResult, queuedToolDeferralResult)
		}
	})

	t.Run("queued message defers the call", func(t *testing.T) {
		orchestrator, sentinelInvocations := newQueueGateOrchestrator(t)
		queueMessageWhileRunning(t, orchestrator, "stop and listen to me")

		requireGateDeferral(t, orchestrator, sentinelInvocations)
	})

	t.Run("gate is outermost in the chain", func(t *testing.T) {
		orchestrator, sentinelInvocations := newQueueGateOrchestrator(t)
		queueMessageWhileRunning(t, orchestrator, "stop and listen to me")

		// The chain is the installed chain plus the gate as one extra link.
		chain := orchestrator.toolMiddlewares()
		if len(chain) != len(orchestrator.Middlewares())+1 {
			t.Fatalf("len(toolMiddlewares()) = %d, want len(Middlewares())+1 = %d",
				len(chain), len(orchestrator.Middlewares())+1)
		}

		// The ordering pin. The sentinel is the only installed middleware, so a
		// gate appended after it (or no gate at all) would run the sentinel first
		// and this assertion would fail; only an outermost gate defers.
		requireGateDeferral(t, orchestrator, sentinelInvocations)
	})

	t.Run("draining the queue stops the gate deferring", func(t *testing.T) {
		orchestrator, sentinelInvocations := newQueueGateOrchestrator(t)
		queueMessageWhileRunning(t, orchestrator, "stop and listen to me")

		requireGateDeferral(t, orchestrator, sentinelInvocations)

		drained := orchestrator.DrainQueuedMessages()
		if len(drained) != 1 || drained[0] != "stop and listen to me" {
			t.Fatalf("DrainQueuedMessages() = %v, want [stop and listen to me]", drained)
		}

		result, err := runPendingToolCall(orchestrator)
		if err != nil {
			t.Fatalf("tool call error after drain = %v, want nil", err)
		}
		if got := sentinelInvocations.Load(); got != 1 {
			t.Fatalf("sentinel invocations after drain = %d, want 1: the gate must not block forever", got)
		}
		if result != sentinelToolResult {
			t.Fatalf("tool call result after drain = %q, want the sentinel result %q", result, sentinelToolResult)
		}
	})
}

// newCancelTestOrchestrator answers every request with "hi" and counts them.
// Its event channel is unbuffered, so the test observes each state change at
// the moment it is announced.
func newCancelTestOrchestrator(t *testing.T) (*BaseOrchestrator, *atomic.Int32) {
	t.Helper()
	dir := t.TempDir()
	originalSessionDir := session.SessionDir
	session.SessionDir = func() (string, error) { return dir, nil }
	t.Cleanup(func() { session.SessionDir = originalSessionDir })
	var requests atomic.Int32
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost {
			requests.Add(1)
		}
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte("data: {\"id\":\"c\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"hi\"},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n"))
	}))
	t.Cleanup(ts.Close)
	c := client.NewClient(client.Config{BaseURL: ts.URL})
	o := NewBaseOrchestrator("test", session.New(c, filepath.Join(dir, "s.json"), nil, "", false), nil, 1)
	o.eventCh = make(chan common.Event)
	return o, &requests
}

func TestBaseOrchestrator_ExecuteKeepsEarlierCancellation(t *testing.T) {
	o, requests := newCancelTestOrchestrator(t)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	o.SetContext(ctx)
	done := make(chan error, 1)
	go func() {
		_, err := o.Execute("goal")
		done <- err
	}()
	var statuses []string
	for {
		select {
		case ev := <-o.Events():
			if s, ok := ev.(common.StatusEvent); ok {
				statuses = append(statuses, s.Status)
			}
			continue
		case err := <-done:
			if err == nil || requests.Load() != 0 {
				t.Fatalf("err = %v after %d model requests, want an error and none", err, requests.Load())
			}
		case <-time.After(5 * time.Second):
			t.Fatal("Execute did not return")
		}
		break
	}
	if got := strings.Join(statuses, ","); got != "thinking,closed,idle" {
		t.Fatalf("statuses = %s", got)
	}
}

// A client may submit again as soon as it sees "idle".
func TestBaseOrchestrator_SubmitRightAfterCancelledRun(t *testing.T) {
	for _, gated := range []bool{false, true} {
		t.Run(fmt.Sprintf("bootstrap gate %t", gated), func(t *testing.T) {
			o, _ := newCancelTestOrchestrator(t)
			if gated {
				o.SetBootstrapGate(make(chan struct{}))
			}
			waitFor := func(status string) {
				t.Helper()
				timeout := time.After(5 * time.Second)
				for {
					select {
					case ev := <-o.Events():
						if s, ok := ev.(common.StatusEvent); ok && s.Status == status {
							return
						}
					case <-timeout:
						t.Fatalf("no %q event: the prompt was dropped", status)
					}
				}
			}
			submit := func(text string) {
				go func() {
					if err := o.Submit(text, nil); err != nil {
						t.Error(err)
					}
				}()
			}
			submit("one")
			// Submit is blocked announcing "thinking", so the run has not started.
			for running := false; !running; time.Sleep(time.Millisecond) {
				o.mu.RLock()
				running = o.isRunning
				o.mu.RUnlock()
			}
			o.Cancel()
			waitFor("idle")
			submit("two")
			waitFor("idle")
			history := o.History()
			if last := history[len(history)-1]; last.Role != "assistant" {
				t.Fatalf("second prompt was not answered: %+v", history)
			}
		})
	}
}
