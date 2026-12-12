package orchestrator

// Integration test for the queue gate's WIRING.
//
// TestToolMiddlewares_QueueGate (base_test.go) pins the gate's logic in
// isolation by rebuilding the middleware chain by hand. This file pins the other
// half: that the live run() path actually routes its tool calls through that
// chain. That half is the one most likely to regress silently — a call site
// passing o.middlewares instead of o.toolMiddlewares() compiles, passes every
// unit test, and simply loses the race the gate was written to win.
//
// The scenario is the bug being pinned. executor.RunLoop commits the assistant
// message plus its tool_calls (executor.go:651-653) and only then executes them
// (executor.go:672). A message typed while the model is still thinking reaches
// history at the top of the NEXT turn (onStartTurn), so without the gate it
// structurally loses to a tool call the model has already made — spawn_subagent
// would run with the user's correction unseen.
//
// The sequence is channel-synchronised, with no sleeps:
//
//	Submit("first message")  -> isRunning becomes true, run() starts, request #1
//	handler: flush a partial delta, signal thinkingStarted, then block on the
//	         release channel  -> the model is mid-thought
//	test:  <-thinkingStarted, Submit("stop and listen to me")
//	         -> Submit's busy branch parks the message in pendingMsgs
//	release                    -> request #1 finishes with a spawn_subagent call
//	RunLoop commits the assistant message, then ExecuteToolCalls runs the gate
//	         -> the queue is non-empty -> queuedToolDeferralResult, and the tool
//	            itself is never executed
//	next turn: onStartTurn injects the queued message, request #2 goes out and
//	         is answered with plain text and no tool calls, so the run ends
//
// The tool is REGISTERED (a recording probe) rather than left out of the
// registry, which is strictly stronger than the unregistered-tool variant: with
// the gate missing from the wiring the probe would actually run and its counter
// would go to 1, instead of the base runner answering "Error: tool ... not
// found". The "not found" scan is kept as a second, independent signal.

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"late/internal/client"
	"late/internal/common"
	"late/internal/session"
)

// spawnSubagentToolName is the tool the fake model asks for: the tool a real run
// would have executed before the user's message was ever seen.
const spawnSubagentToolName = "spawn_subagent"

// spawnSubagentToolCallID is the id streamed for that call, so the deferred tool
// result can be tied back to it.
const spawnSubagentToolCallID = "call_spawn_subagent"

// thinkingDeltaChunk is the partial delta streamed before the handler holds the
// stream open: proof that request #1 is being served while the user types.
const thinkingDeltaChunk = `{"id":"turn-1","choices":[{"index":0,"delta":{"content":"let me spawn a subagent"}}]}`

// spawnToolCallChunk is the model's decision to call spawn_subagent, streamed as
// one complete tool_call delta.
const spawnToolCallChunk = `{"id":"turn-1","choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"id":"call_spawn_subagent","type":"function","function":{"name":"spawn_subagent","arguments":"{\"task\":\"refactor the parser\"}"}}]}}]}`

// toolCallFinishChunk ends request #1 the way a provider does when it asks for
// tools.
const toolCallFinishChunk = `{"id":"turn-1","choices":[{"index":0,"delta":{},"finish_reason":"tool_calls"}]}`

// listeningChunk is request #2's answer: plain text with no tool calls, so
// RunLoop has nothing left to execute and the run terminates.
const listeningChunk = `{"id":"turn-2","choices":[{"index":0,"delta":{"content":"Understood, I read your message instead."},"finish_reason":"stop"}]}`

// spawnSubagentProbe is a registered tool that counts every execution. Its
// existence in the registry is what makes the assertion strong: a wiring that
// loses the gate lets the base runner reach Execute and bump the counter.
type spawnSubagentProbe struct {
	invocations *atomic.Int32
}

// Name returns the tool name the fake model calls.
func (p spawnSubagentProbe) Name() string { return spawnSubagentToolName }

// Description satisfies common.Tool.
func (p spawnSubagentProbe) Description() string {
	return "probe tool used to detect whether a deferred call was executed anyway"
}

// Parameters satisfies common.Tool.
func (p spawnSubagentProbe) Parameters() json.RawMessage {
	return json.RawMessage(`{"type":"object","properties":{},"required":[]}`)
}

// Execute records the invocation and returns a result that is nothing like
// queuedToolDeferralResult, so a failure message says which side of the gate
// produced the tool result.
func (p spawnSubagentProbe) Execute(_ context.Context, _ json.RawMessage) (string, error) {
	p.invocations.Add(1)
	return "spawn_subagent probe executed", nil
}

// RequiresConfirmation reports that the probe needs no approval.
func (p spawnSubagentProbe) RequiresConfirmation(_ json.RawMessage) bool { return false }

// CallString satisfies common.Tool.
func (p spawnSubagentProbe) CallString(_ json.RawMessage) string { return "Spawning a subagent..." }

// preemptionHarness is the fake OpenAI-compatible endpoint for the
// mid-turn-preemption scenario: request #1 streams a partial delta and then
// waits for the test, request #2 answers with plain text.
type preemptionHarness struct {
	server *httptest.Server
	// chatRequests counts POSTs to */chat/completions, so the test can pin that
	// the injected message really produced a second request.
	chatRequests *atomic.Int32
	// thinkingStarted closes once request #1's partial delta has been flushed,
	// which is the moment the model is mid-thought and the message can be queued.
	thinkingStarted chan struct{}
	// releaseStream finishes request #1. Idempotent: closing the underlying
	// channel twice would panic.
	releaseStream func()
}

// newPreemptionHarness starts the fake server and returns its handles. Both
// cleanups are registered here so a t.Fatalf before releaseStream still tears
// the test down: cleanups run LIFO, so the handler is released first and the
// server is only closed after the blocked handler can return.
func newPreemptionHarness(t *testing.T) *preemptionHarness {
	t.Helper()

	thinkingStarted := make(chan struct{})
	releaseStream := make(chan struct{})
	var releaseOnce sync.Once
	release := func() { releaseOnce.Do(func() { close(releaseStream) }) }

	chatRequests := &atomic.Int32{}
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || !strings.HasSuffix(r.URL.Path, "/chat/completions") {
			// Backend discovery probes (GET /props, GET /v1/models) stay
			// unknown, so no context-size probe perturbs the run.
			w.WriteHeader(http.StatusNotFound)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		if chatRequests.Add(1) != 1 {
			// Request #2: the injected message, answered with plain text.
			fmt.Fprint(w, "data: "+listeningChunk+"\n")
			fmt.Fprint(w, "data: [DONE]\n")
			return
		}
		// Request #1: flush a partial delta so the client sees the model thinking,
		// then hold the stream open until the test releases it. The flush is what
		// makes the partial visible before the handler returns.
		fmt.Fprint(w, "data: "+thinkingDeltaChunk+"\n")
		w.(http.Flusher).Flush()
		close(thinkingStarted) // exactly one request ever sees chatRequests == 1
		<-releaseStream
		fmt.Fprint(w, "data: "+spawnToolCallChunk+"\n")
		fmt.Fprint(w, "data: "+toolCallFinishChunk+"\n")
		fmt.Fprint(w, "data: [DONE]\n")
	}))

	t.Cleanup(ts.Close)
	t.Cleanup(release)

	return &preemptionHarness{
		server:          ts,
		chatRequests:    chatRequests,
		thinkingStarted: thinkingStarted,
		releaseStream:   release,
	}
}

// newPreemptionOrchestrator builds a BaseOrchestrator over an in-memory session
// bound to the fake server, with the probe registered. The session has no
// history path, so every history write stays off disk and no global state is
// touched. No middleware is installed: the gate comes from toolMiddlewares()
// alone, which is the wiring under test.
func newPreemptionOrchestrator(t *testing.T, baseURL string, probe *spawnSubagentProbe) *BaseOrchestrator {
	t.Helper()

	c := client.NewClient(client.Config{BaseURL: baseURL})
	sess := session.New(c, "", nil, "", false)
	sess.Registry.Register(probe)
	// Three turns is one more than the scenario needs: the deferred call, then
	// the injected message.
	return NewBaseOrchestrator("queue-preempt", sess, nil, 3)
}

// waitForRunCompletion drains the orchestrator's event channel until run() emits
// a terminal status, and returns it. Draining the channel is also what makes the
// subsequent history read race-free: every history write happens before the
// terminal event is sent.
func waitForRunCompletion(t *testing.T, orchestrator *BaseOrchestrator) string {
	t.Helper()

	// The bound exists only so a wedged run fails as a test failure instead of
	// burning the 10-minute test timeout; a healthy run reaches its terminal
	// status in microseconds. Same 30s scale as base_retry_test.go.
	timeout := time.After(30 * time.Second)
	for {
		select {
		case event := <-orchestrator.Events():
			status, ok := event.(common.StatusEvent)
			if !ok {
				continue
			}
			if status.Status == "idle" || status.Status == "closed" || status.Status == "error" {
				return status.Status
			}
		case <-timeout:
			t.Fatal("run() never reached a terminal status within 30s")
		}
	}
}

// describeHistory renders history as one "[index] role: content" line per
// message, so a failure can show the actual order rather than only its length.
func describeHistory(history []client.ChatMessage) string {
	lines := make([]string, 0, len(history))
	for index, message := range history {
		lines = append(lines, fmt.Sprintf("[%d] %s: %s", index, message.Role, message.Content.String()))
	}
	return strings.Join(lines, "\n")
}

// TestQueuedMessagePreemptsPendingToolCall drives the run path end to end: a
// message submitted while the model is mid-stream preempts the tool call that is
// already committed to history. The call's result must be
// queuedToolDeferralResult, the tool must never execute, and the user's message
// must land in history after that result, before the next request goes out.
func TestQueuedMessagePreemptsPendingToolCall(t *testing.T) {
	probe := &spawnSubagentProbe{invocations: &atomic.Int32{}}
	harness := newPreemptionHarness(t)
	orchestrator := newPreemptionOrchestrator(t, harness.server.URL, probe)

	if err := orchestrator.Submit("first message", nil); err != nil {
		t.Fatalf("Submit(%q) error = %v, want nil", "first message", err)
	}

	select {
	case <-harness.thinkingStarted:
	case <-time.After(30 * time.Second):
		t.Fatal("the fake server never received and streamed request #1 within 30s")
	}

	if err := orchestrator.Submit("stop and listen to me", nil); err != nil {
		t.Fatalf("Submit(%q) error = %v, want nil", "stop and listen to me", err)
	}
	// The run is still inside request #1, so Submit took its busy branch. The
	// message must be pending right now, not already committed: it is what the
	// gate is about to read.
	if queued := orchestrator.QueuedMessages(); len(queued) != 1 || queued[0] != "stop and listen to me" {
		t.Fatalf("QueuedMessages() = %v, want [stop and listen to me]", queued)
	}

	harness.releaseStream()

	if status := waitForRunCompletion(t, orchestrator); status != "idle" {
		t.Fatalf("run() ended with status %q, want %q", status, "idle")
	}
	if got := harness.chatRequests.Load(); got != 2 {
		t.Fatalf("fake server received %d chat requests, want 2: the injected message must drive a second request", got)
	}

	history := orchestrator.History()
	wantLength := 5
	if len(history) != wantLength {
		t.Fatalf("history has %d messages, want %d: the %s call must be deferred, not run.\n%s\nwant: [0] user first message, [1] assistant with the call, [2] its deferred result, [3] user stop and listen to me, [4] the plain-text reply",
			len(history), wantLength, spawnSubagentToolName, describeHistory(history))
	}

	assistant := history[1]
	if assistant.Role != "assistant" || len(assistant.ToolCalls) != 1 {
		t.Fatalf("history[1] = role %q with %d tool_calls, want assistant with 1:\n%s",
			assistant.Role, len(assistant.ToolCalls), describeHistory(history))
	}
	if got := assistant.ToolCalls[0].Function.Name; got != spawnSubagentToolName {
		t.Fatalf("committed tool call = %q, want %q", got, spawnSubagentToolName)
	}
	if got := assistant.ToolCalls[0].ID; got != spawnSubagentToolCallID {
		t.Fatalf("committed tool call id = %q, want %q", got, spawnSubagentToolCallID)
	}

	toolResult := history[2]
	if toolResult.Role != "tool" {
		t.Fatalf("history[2] = role %q, want %q: a deferred call must still produce a result:\n%s",
			toolResult.Role, "tool", describeHistory(history))
	}
	if got := toolResult.ToolCallID; got != spawnSubagentToolCallID {
		t.Fatalf("history[2] tool_call_id = %q, want %q", got, spawnSubagentToolCallID)
	}
	if got := toolResult.Content.String(); got != queuedToolDeferralResult {
		t.Fatalf("history[2] content = %q, want the deferral result %q:\n%s",
			got, queuedToolDeferralResult, describeHistory(history))
	}

	queuedMessage := history[3]
	if queuedMessage.Role != "user" || queuedMessage.Content.String() != "stop and listen to me" {
		t.Fatalf("history[3] = role %q content %q, want user %q, injected after the deferred result:\n%s",
			queuedMessage.Role, queuedMessage.Content.String(), "stop and listen to me", describeHistory(history))
	}

	final := history[4]
	if final.Role != "assistant" || len(final.ToolCalls) != 0 {
		t.Fatalf("history[4] = role %q with %d tool_calls, want the plain-text reply that ends the run",
			final.Role, len(final.ToolCalls))
	}

	if got := probe.invocations.Load(); got != 0 {
		t.Fatalf("%s executed %d time(s), want 0: the queued message must preempt the pending tool call",
			spawnSubagentToolName, got)
	}
	for _, message := range history {
		if strings.Contains(message.Content.String(), "not found") {
			t.Fatalf("history carries a missing-tool result, so the call was executed by the base runner instead of deferred:\n%s",
				describeHistory(history))
		}
	}
}
