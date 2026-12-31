package orchestrator

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"late/internal/client"
	"late/internal/common"
	"late/internal/executor"
	"late/internal/session"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

// defaultBootstrapGateTimeout bounds how long run() may wait on
// bootstrapGate before proceeding degraded, so a stuck bootstrap can't
// wedge the first request or the TUI.
const defaultBootstrapGateTimeout = 30 * time.Second

// queuedToolDeferralResult is written in place of a tool result when the user
// sent a message while that tool call was pending. executor.go always records a
// result for every tool_call, so the call must still produce one; skipping the
// runner and returning this string keeps history structurally valid (no
// orphaned tool_calls) and tells the model their message takes priority.
const queuedToolDeferralResult = "Not executed: a new message from the user arrived while this tool call was pending, and it takes priority. Address their message first, then decide whether this tool call is still needed."

// BaseOrchestrator implements common.Orchestrator and manages an agent's run loop.
type BaseOrchestrator struct {
	id          string
	sess        *session.Session
	middlewares []common.ToolMiddleware
	eventCh     chan common.Event

	mu       sync.RWMutex
	parent   common.Orchestrator
	children []common.Orchestrator

	// childSeq is a monotonic counter for minting child IDs; guarded by mu
	childSeq int

	// Running state tracker
	isRunning   bool
	pendingMsgs []client.ChatMessage
	acc         executor.StreamAccumulator
	ctx         context.Context
	cancel      context.CancelFunc

	// Stop mechanism
	stopCh chan struct{}

	// Max turns configuration
	maxTurns int

	// bootstrapGate blocks run() until startup work (MCP connect, backend
	// discovery) completes, so the root orchestrator's first request
	// advertises tools registered during bootstrap. nil (the default) means
	// no gate — subagent orchestrators never get it installed.
	bootstrapGate <-chan struct{}

	// bootstrapGateTimeout bounds the gate wait in run(): a gate that
	// does not close within it lets the run proceed degraded (with a
	// diagnostic) instead of wedging the first request or the TUI.
	bootstrapGateTimeout time.Duration

	// bootstrapGateWaitNotify, when installed, is called by run() around
	// the gate wait — true when the wait starts, false when it ends
	// (gate closed, stop requested, or timeout — all three outcomes) — so
	// the caller can show and then clear a "waiting for bootstrap"
	// indication. nil (the default) = no notification; subagent
	// orchestrators never get one installed.
	bootstrapGateWaitNotify func(isWaiting bool)

	// diagnosticsFn receives mid-session diagnostic lines when installed —
	// main wires it to the live TUI so they surface as a warning toast
	// instead of a raw fmt.Fprintf(os.Stderr, ...) that would paint text
	// over the alt-screen. Guarded by its own diagMu rather than mu — the
	// same reasoning as the plugin manager's diagMu: reportf must stay
	// callable from code that (now or later) already holds mu, and a nested
	// RLock on the same RWMutex can deadlock against a queued writer. The
	// sink is always invoked with NO lock held. nil (the default) falls
	// back to os.Stderr. Subagent orchestrators are separate
	// BaseOrchestrator instances, so each child gets the sink installed
	// too (cmd/late/main.go propagates it in the spawn runner).
	diagnosticsFn func(msg string)
	diagMu        sync.RWMutex
}

func NewBaseOrchestrator(id string, sess *session.Session, middlewares []common.ToolMiddleware, maxTurns int) *BaseOrchestrator {
	childSeq := 0
	if sess != nil {
		childSeq = sess.SubagentSeq()
	}
	return &BaseOrchestrator{
		id:                   id,
		sess:                 sess,
		middlewares:          middlewares,
		eventCh:              make(chan common.Event, 100),
		ctx:                  context.Background(),
		stopCh:               make(chan struct{}, 1),
		maxTurns:             maxTurns,
		childSeq:             childSeq,
		bootstrapGateTimeout: defaultBootstrapGateTimeout,
	}
}

func (o *BaseOrchestrator) SetMiddlewares(middlewares []common.ToolMiddleware) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.middlewares = middlewares
}

// toolMiddlewares returns the middleware chain handed to executor.RunLoop, with
// the queue gate prepended so it is the outermost wrapper: it preempts plugin
// hooks and the TUI approval dialog too, so the user is never asked to approve a
// tool call that is about to be skipped.
//
// The gate is evaluated per call at execution time, not at decision time,
// because by then the model's tool_calls are already committed to history
// (executor.go:651-653) and cannot be un-decided. executor.go:118-122 wraps in
// reverse order, so middlewares[0] is outermost.
func (o *BaseOrchestrator) toolMiddlewares() []common.ToolMiddleware {
	gate := func(next common.ToolRunner) common.ToolRunner {
		return func(ctx context.Context, tc client.ToolCall) (string, error) {
			if o.hasQueuedMessages() {
				return queuedToolDeferralResult, nil
			}
			return next(ctx, tc)
		}
	}

	base := o.Middlewares()
	out := make([]common.ToolMiddleware, 0, len(base)+1)
	out = append(out, gate)
	out = append(out, base...)
	return out
}

// SetDiagnostics installs fn as this orchestrator's diagnostics sink: reportf
// lines are routed to fn instead of os.Stderr, so a TUI session can surface
// them as toasts without raw text painting over the alt-screen. Passing nil
// removes the sink and restores the stderr fallback. Re-calling
// SetDiagnostics replaces the previous sink — the LAST installed sink wins.
// Must be called before the first run to apply to it (or any time; reads are
// mutex-guarded, so installing mid-run is safe).
func (o *BaseOrchestrator) SetDiagnostics(fn func(msg string)) {
	o.diagMu.Lock()
	defer o.diagMu.Unlock()
	o.diagnosticsFn = fn
}

// reportf formats one diagnostic line and routes it to the installed
// diagnostics sink, or — when no sink is installed — to os.Stderr with the
// exact same format string, pinning the pre-sink behavior.
func (o *BaseOrchestrator) reportf(format string, args ...any) {
	o.diagMu.RLock()
	fn := o.diagnosticsFn
	o.diagMu.RUnlock()
	if fn != nil {
		fn(fmt.Sprintf(format, args...))
		return
	}
	fmt.Fprintf(os.Stderr, format, args...)
}

// SetBootstrapGate installs the channel run() waits on before its first
// request, so no orchestrator request goes out before bootstrap (MCP tool
// registration) finishes. The gate is one-shot: the first wait consumes
// it — run() clears the field after the wait resolves, whatever the
// outcome — so at most one request is bounded by bootstrapGateTimeout and
// later runs pass through immediately. The channel is closed exactly
// once; after close the wait is a no-op. A stop requested during the wait
// aborts the run before any request goes out, and a gate that does not
// close within bootstrapGateTimeout lets the run proceed (degraded) with a
// diagnostic. Must be called before the first Submit.
func (o *BaseOrchestrator) SetBootstrapGate(ready <-chan struct{}) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.bootstrapGate = ready
}

// SetBootstrapGateWaitNotifier installs the callback run() invokes around
// its gate wait, so a caller (the TUI status line in cmd/late/main.go)
// can show and clear a "waiting for bootstrap" indication. isWaiting=true
// marks the moment run() has started waiting on the gate; isWaiting=false
// marks that the wait has ended — gate closed, stop requested, or
// timeout — and the caller should clear any waiting indication it showed.
// Must be called before the first Submit (same contract as
// SetBootstrapGate); the zero value (no notifier) is a no-op, so
// subagent orchestrators never get one.
func (o *BaseOrchestrator) SetBootstrapGateWaitNotifier(notify func(isWaiting bool)) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.bootstrapGateWaitNotify = notify
}

func (o *BaseOrchestrator) SetContext(ctx context.Context) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.ctx = ctx
}

// resetContextIfCancelled makes a completed run context usable again without
// discarding configuration values attached to it (for example, the
// unsupervised-execution flag and TUI input provider).
func (o *BaseOrchestrator) resetContextIfCancelled() {
	if o.ctx.Err() != nil {
		o.ctx = context.WithoutCancel(o.ctx)
	}
}

func (o *BaseOrchestrator) SetMaxTurns(maxTurns int) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.maxTurns = maxTurns
}

func (o *BaseOrchestrator) MaxTokens() int {
	o.mu.RLock()
	defer o.mu.RUnlock()
	return o.sess.Client().ContextSize()
}

func (o *BaseOrchestrator) SupportsVision() bool {
	o.mu.RLock()
	defer o.mu.RUnlock()
	return o.sess.Client().SupportsVision()
}

func (o *BaseOrchestrator) RefreshContextSize(ctx context.Context) {
	o.sess.Client().RefreshContextSize(ctx)
}

func (o *BaseOrchestrator) QueuedMessages() []string {
	o.mu.RLock()
	defer o.mu.RUnlock()
	var msgs []string
	for _, m := range o.pendingMsgs {
		text := m.Content.UIString()
		if text == "" {
			text = m.Content.String()
		}
		msgs = append(msgs, text)
	}
	return msgs
}

func (o *BaseOrchestrator) DrainQueuedMessages() []string {
	o.mu.Lock()
	defer o.mu.Unlock()
	if len(o.pendingMsgs) == 0 {
		return nil
	}
	msgs := make([]string, 0, len(o.pendingMsgs))
	for _, m := range o.pendingMsgs {
		text := m.Content.UIString()
		if text == "" {
			text = m.Content.String()
		}
		msgs = append(msgs, text)
	}
	o.pendingMsgs = nil
	return msgs
}

// hasQueuedMessages reports whether the user sent a message while this agent
// was already running. The tool middleware chain uses it to decide whether a
// pending tool call should be skipped in favour of the user's message.
func (o *BaseOrchestrator) hasQueuedMessages() bool {
	o.mu.RLock()
	defer o.mu.RUnlock()
	return len(o.pendingMsgs) > 0
}

func (o *BaseOrchestrator) ID() string { return o.id }

func (o *BaseOrchestrator) Submit(text string, images []string) error {
	msg := client.ChatMessage{Role: "user", AttachedFiles: images}

	if len(images) == 0 {
		msg.Content = client.TextContent(text)
	} else {
		parts := []client.ContentPart{
			{Type: client.ContentPartText, Text: text},
		}
		supportsVision := o.SupportsVision()
		for _, imgPath := range images {
			data, err := os.ReadFile(imgPath)
			if err != nil {
				return fmt.Errorf("failed to read file %s: %w", imgPath, err)
			}

			mimeType := http.DetectContentType(data)
			// Only attach to LLM content if it's an image AND the model supports vision
			if strings.HasPrefix(mimeType, "image/") && supportsVision {
				encoded := base64.StdEncoding.EncodeToString(data)
				parts = append(parts, client.ContentPart{
					Type: client.ContentPartImageURL,
					ImageURL: &client.ImageURL{
						URL: fmt.Sprintf("data:%s;base64,%s", mimeType, encoded),
					},
				})
			} else {
				// Treat as text if it looks like text or has a common extension.
				// If it's an image but the model doesn't support vision, just include a note.
				content := ""
				isAttachment := true
				if strings.HasPrefix(mimeType, "image/") {
					content = fmt.Sprintf("\nAttached Image: %s (Vision not supported by current model)\n", filepath.Base(imgPath))
				} else {
					content = fmt.Sprintf("\nFilename: %s\nContent: ```\n%s\n```\n", filepath.Base(imgPath), string(data))
				}

				parts = append(parts, client.ContentPart{
					Type:         client.ContentPartText,
					Text:         content,
					IsAttachment: isAttachment,
				})
			}
		}
		msg.Content = client.MessageContent{Parts: parts}
	}

	o.mu.Lock()
	if o.isRunning {
		o.pendingMsgs = append(o.pendingMsgs, msg)
		o.mu.Unlock()
		o.eventCh <- common.MessageQueuedEvent{ID: o.id, Text: text}
		return nil
	}

	o.isRunning = true
	// Clear any old cancellation state so a new run isn't instantly aborted
	o.cancel = nil
	// Reset the base context if it was already cancelled.
	o.resetContextIfCancelled()
	o.mu.Unlock()

	if err := o.sess.AddMessage(msg); err != nil {
		o.mu.Lock()
		o.isRunning = false
		o.mu.Unlock()
		return err
	}

	o.eventCh <- common.StatusEvent{ID: o.id, Status: "thinking"}
	// Start the run loop in a background goroutine
	go o.run()
	return nil
}

func (o *BaseOrchestrator) Execute(text string) (string, error) {
	o.mu.Lock()
	if o.isRunning {
		o.mu.Unlock()
		return "", fmt.Errorf("orchestrator is already running")
	}
	o.isRunning = true
	o.resetContextIfCancelled()
	ctx, cancel := context.WithCancel(o.ctx)
	o.cancel = cancel
	o.ctx = ctx // Set the Context for this execution
	o.mu.Unlock()

	defer cancel()

	// Inject orchestrator ID into context for tool interactions
	ctx = context.WithValue(ctx, common.OrchestratorIDKey, o.id)

	if strings.TrimSpace(text) != "" {
		if err := o.sess.AddUserMessage(text); err != nil {
			return "", err
		}
	}

	o.eventCh <- common.StatusEvent{ID: o.id, Status: "thinking"}
	defer func() {
		o.mu.Lock()
		o.isRunning = false
		o.pendingMsgs = nil
		o.mu.Unlock()
		o.eventCh <- common.StatusEvent{ID: o.id, Status: "idle"}
	}()

	// Build extra body
	var extraBody map[string]any

	onStartTurn := func() {
		if ctx.Err() != nil {
			return
		}
		o.RefreshContextSize(ctx)
		o.mu.Lock()
		msgs := o.pendingMsgs
		o.pendingMsgs = nil
		o.acc.Reset()
		o.mu.Unlock()

		for _, msg := range msgs {
			_ = o.sess.AddMessage(msg)
		}

		o.eventCh <- common.StatusEvent{ID: o.id, Status: "thinking"}
	}

	onEndTurn := func() {
		o.RefreshContextSize(ctx)
		o.mu.Lock()
		usage, timings := o.acc.Usage, o.acc.Timings
		o.acc.Reset()
		o.mu.Unlock()
		o.eventCh <- common.ContentEvent{ID: o.id, Usage: usage, Completed: true, Timings: timings}
	}

	res, err := executor.RunLoop(
		ctx,
		o.sess,
		o.maxTurns,
		extraBody,
		onStartTurn,
		onEndTurn,
		func(res common.StreamResult) {
			o.mu.Lock()
			o.acc.Append(res)
			accCopy := o.acc
			o.mu.Unlock()

			o.eventCh <- common.ContentEvent{
				ID:               o.id,
				Content:          accCopy.Content,
				ReasoningContent: accCopy.Reasoning,
				ToolCalls:        accCopy.ToolCalls,
				Usage:            accCopy.Usage,
				Timings:          accCopy.Timings,
				Progress:         accCopy.Progress,
			}
		},
		func(ev common.RetryEvent) {
			// The retry starts a fresh stream; reset the shared accumulator so
			// the failed attempt's partial deltas do not prefix the retry's
			// output in the TUI (the executor's local accumulator is already
			// per-attempt; this one is per-turn).
			o.mu.Lock()
			o.acc.Reset()
			o.mu.Unlock()

			ev.ID = o.id // Route to this agent's AppState even if ctx lost the ID
			// Non-blocking emit: a slow or stalled TUI must never delay the
			// retry backoff loop. The buffered(100) eventCh may be full if the
			// consumer lags; dropping a retry notice is acceptable, blocking
			// the agent is not.
			select {
			case o.eventCh <- ev:
			default:
			}
		},
		func() {
			// A retried attempt produced a response: emit the dedicated
			// recovery event so the UI can toast immediately instead of
			// guessing on the next turn's thinking event. Non-blocking:
			// a dropped recovery notice is acceptable, blocking the
			// agent is not.
			select {
			case o.eventCh <- common.RecoveryEvent{ID: o.id}:
			default:
			}
		},
		o.toolMiddlewares(),
	)

	if err != nil {
		// Canceled runs follow the stop path, not the error path (no error
		// box): a stop can surface here as the underlying stream error, e.g.
		// when the retry backoff sleep is interrupted by ctx.Done(). We check
		// ctx.Err() instead of IsStopRequested() because IsStopRequested()
		// consumes the one-shot stopCh token. Emitting "closed" mirrors how a
		// mid-stream cancel (nil error) is routed below.
		if errors.Is(ctx.Err(), context.Canceled) || errors.Is(err, context.Canceled) {
			o.eventCh <- common.StatusEvent{ID: o.id, Status: "closed"}
			return res, err
		}
		o.eventCh <- common.StatusEvent{ID: o.id, Status: "error", Error: err}
	} else {
		o.eventCh <- common.StatusEvent{ID: o.id, Status: "closed"}
	}
	return res, err
}

func (o *BaseOrchestrator) run() {
	// The gate wait lives in this worker goroutine, never on the Submit
	// caller's thread: an interactive submit during bootstrap must not
	// block the TUI. run() waits on the gate before its first request, so
	// no request goes out before bootstrap finishes. The gate is
	// one-shot: this first wait consumes it (the field is cleared below,
	// for every outcome), so later runs — and the --prompt path, whose
	// gate is already closed — pass through immediately.
	o.mu.RLock()
	gate := o.bootstrapGate
	gateTimeout := o.bootstrapGateTimeout
	notify := o.bootstrapGateWaitNotify
	o.mu.RUnlock()
	if gate != nil {
		// A message is now waiting on the gate: let the caller show it.
		if notify != nil {
			notify(true)
		}
		stopSignaled := false
		timedOut := false
		select {
		case <-gate:
		case <-o.stopCh:
			stopSignaled = true
		case <-time.After(gateTimeout):
			timedOut = true
		}
		// One-shot gate: whichever outcome won, the wait is consumed now —
		// later runs must pass through instead of re-paying the timeout.
		o.mu.Lock()
		o.bootstrapGate = nil
		o.mu.Unlock()
		// The wait has ended (gate closed, stop, or timeout): clear any
		// waiting indication the caller showed, before the stop/timeout
		// branches so the clear lands ahead of the timeout diagnostic.
		if notify != nil {
			notify(false)
		}
		if !stopSignaled && o.IsStopRequested() {
			// A stop landed in the same instant the gate closed (or the
			// timeout fired): consume the token here and abort.
			stopSignaled = true
		}
		if stopSignaled {
			// Stop pressed while waiting on the gate: abort before any LLM
			// request goes out. We consumed the one-shot stopCh token, so
			// emit the same signals the end-of-run IsStopRequested() check
			// would emit (the "idle" that resolves the TUI out of its
			// stopping state, plus the StopRequestedEvent that marks the
			// stop as honored).
			o.eventCh <- common.StatusEvent{ID: o.id, Status: "idle"}
			o.eventCh <- common.StopRequestedEvent{ID: o.id}
			o.mu.Lock()
			o.isRunning = false
			o.pendingMsgs = nil
			o.mu.Unlock()
			return
		}
		if timedOut {
			// Bootstrap did not finish in time: proceed degraded so the
			// first request and the TUI are not wedged.
			o.reportf("bootstrap did not finish within %s; proceeding without waiting for it\n", gateTimeout)
		}
	}

	o.mu.Lock()
	o.resetContextIfCancelled()
	ctx, cancel := context.WithCancel(o.ctx)
	o.cancel = cancel
	o.ctx = ctx // Set the context so Execute/RunLoop can share the cancelable context safely
	o.mu.Unlock()

	defer cancel() // Ensure we don't leak the context when run() finishes
	defer func() {
		o.mu.Lock()
		o.isRunning = false
		o.pendingMsgs = nil
		o.mu.Unlock()
	}()

	// Inject orchestrator ID into context for tool interactions
	ctx = context.WithValue(ctx, common.OrchestratorIDKey, o.id)

	for {
		if ctx.Err() != nil {
			o.eventCh <- common.StatusEvent{ID: o.id, Status: "idle"}
			break
		}

		onStartTurn := func() {
			if ctx.Err() != nil {
				return
			}
			o.RefreshContextSize(ctx)
			o.mu.Lock()
			msgs := o.pendingMsgs
			o.pendingMsgs = nil
			o.acc.Reset()
			o.mu.Unlock()

			for _, msg := range msgs {
				_ = o.sess.AddMessage(msg)
			}

			o.eventCh <- common.StatusEvent{ID: o.id, Status: "thinking"}
		}

		onEndTurn := func() {
			o.RefreshContextSize(ctx)
			o.mu.Lock()
			usage, timings := o.acc.Usage, o.acc.Timings
			o.acc.Reset()
			o.mu.Unlock()
			o.eventCh <- common.ContentEvent{ID: o.id, Usage: usage, Completed: true, Timings: timings}
		}

		// Build extra body
		var extraBody map[string]any

		_, err := executor.RunLoop(
			ctx,
			o.sess,
			o.maxTurns,
			extraBody,
			onStartTurn,
			onEndTurn,
			func(res common.StreamResult) {
				o.mu.Lock()
				o.acc.Append(res)
				accCopy := o.acc // Copy for event
				o.mu.Unlock()

				o.eventCh <- common.ContentEvent{
					ID:               o.id,
					Content:          accCopy.Content,
					ReasoningContent: accCopy.Reasoning,
					ToolCalls:        accCopy.ToolCalls,
					Usage:            accCopy.Usage,
					Timings:          accCopy.Timings,
					Progress:         accCopy.Progress,
				}
			},
			func(ev common.RetryEvent) {
				// The retry starts a fresh stream; reset the shared accumulator
				// so the failed attempt's partial deltas do not prefix the
				// retry's output in the TUI (the executor's local accumulator
				// is already per-attempt; this one is per-turn).
				o.mu.Lock()
				o.acc.Reset()
				o.mu.Unlock()

				ev.ID = o.id // Route to this agent's AppState even if ctx lost the ID
				// Non-blocking emit: a slow or stalled TUI must never delay the
				// retry backoff loop. The buffered(100) eventCh may be full if
				// the consumer lags; dropping a retry notice is acceptable,
				// blocking the agent is not.
				select {
				case o.eventCh <- ev:
				default:
				}
			},
			func() {
				// A retried attempt produced a response: emit the dedicated
				// recovery event so the UI can toast immediately instead of
				// guessing on the next turn's thinking event. Non-blocking:
				// a dropped recovery notice is acceptable, blocking the
				// agent is not.
				select {
				case o.eventCh <- common.RecoveryEvent{ID: o.id}:
				default:
				}
			},
			o.toolMiddlewares(),
		)

		// Reset accumulator after finished or ready for next turn
		o.mu.Lock()
		o.acc.Reset()
		hasPending := len(o.pendingMsgs) > 0
		if !hasPending {
			o.isRunning = false
		}
		o.mu.Unlock()

		if err != nil {
			// Canceled runs follow the stop path, not the error path (no error
			// box): a stop can surface here as the underlying stream error,
			// e.g. when the retry backoff sleep is interrupted by ctx.Done().
			// We check ctx.Err() instead of IsStopRequested() because
			// IsStopRequested() consumes the one-shot stopCh token that the
			// StopRequestedEvent emission at the end of run() depends on.
			// Emitting "idle" mirrors how a mid-stream cancel (nil error) is
			// routed, so the TUI resolves out of its "Stopping..." state; if
			// the stopCh token landed, the StopRequestedEvent below still
			// turns it into "Stopped".
			if errors.Is(ctx.Err(), context.Canceled) || errors.Is(err, context.Canceled) {
				o.eventCh <- common.StatusEvent{ID: o.id, Status: "idle"}
				break
			}
			// If the error is about unsupported image input, roll back the
			// user message so it doesn't poison the context for future
			// requests — but only when the message on top of history actually
			// carries an image we can remove.
			//
			// Images no longer live only in user messages: a tool result can
			// carry one too (a late_image_ref part), and the resolver hoists it
			// into the request. When the provider rejects such an image, the
			// message on top of history is usually that role:"tool" message, so
			// a tool-sourced image cannot be removed here: the pop is skipped
			// and the rollback no longer fires, which means the session needs
			// /rewind or /new to get rid of the image. Popping unconditionally
			// would be worse than doing nothing — with a user message on top it
			// would delete the user's prompt while leaving the offending image
			// in place, so every retry would fail identically.
			//
			// The status sentinel carries that distinction: image_unsupported
			// means the offending message was just popped (TUI: "Model does not
			// support images"), image_unsupported_in_history means the image
			// sits in a message this rollback cannot remove, so the TUI can
			// point the user at /rewind or /new instead of leaving the session
			// silently bricked.
			errStr := err.Error()
			if strings.Contains(errStr, "image input is not supported") ||
				strings.Contains(errStr, "image_input") ||
				strings.Contains(errStr, "does not support image") {
				// The sentinel is decided BEFORE the pop: image_unsupported
				// asserts that the offending message was removed, so it must
				// only be picked when the pop below will actually happen.
				statusErr := imageUnsupportedError(o.sess.History)
				if lastMessageCarriesImage(o.sess.History) {
					// PopLastUserMessage persists the truncation, unlike a
					// bare slice shrink of the in-memory history: without the
					// write the rejected message stayed on disk, so a restart,
					// --continue or /new brought it back and the very next
					// request failed with the identical error.
					//
					// A persistence failure is reported through the diagnostics
					// sink instead of being swallowed: the in-memory history is
					// already truncated, so the sentinel still has to stay
					// image_unsupported (the pop did happen), but the user is
					// told that the rollback may not survive a restart.
					if _, saveErr := o.sess.PopLastUserMessage(); saveErr != nil {
						o.reportf("image rollback: removed the rejected message from memory, but saving the rollback to disk failed: %v\n", saveErr)
					}
				}
				o.eventCh <- common.StatusEvent{ID: o.id, Status: "error", Error: statusErr}
			} else if errors.Is(err, client.ErrContextExceeded) {
				// Context exhaustion is NOT a rejected request body even
				// though providers usually deliver it as a 400: the
				// conversation, not the message, is what overflowed, and
				// the executor's context guard has already run (or could
				// not run) its compaction rounds before this terminal
				// error surfaced. The plain-400 rollback below would
				// delete the user's message — input that is still valid,
				// only too large for the window — and would replace the
				// typed guidance with the rollback wording, so the typed
				// error flows through untouched and the TUI renders the
				// context-limit card.
				o.eventCh <- common.StatusEvent{ID: o.id, Status: "error", Error: err}
			} else if isBadRequestStatusError(err) {
				// The API rejected the request body even after the executor's bad-body
				// retries. Roll the turn back so the session returns to its pre-submit
				// state: the user can edit and resend instead of every retry rebuilding
				// the same rejected request. Persisted via PopLastUserMessage like the
				// image rollback above, so the rollback survives a restart.
				var se *client.StatusError
				if errors.As(err, &se) {
					rolled, saveErr := o.sess.PopLastUserMessage()
					msg := fmt.Sprintf("API rejected the request (400) after retries: %s — ", se.Body)
					switch {
					case rolled && saveErr == nil:
						msg += "your last message was rolled back; edit it and resend"
					case rolled:
						msg += "your last message was rolled back in memory, but saving the rollback to disk failed"
					default:
						msg += "nothing was rolled back (the turn had no unanswered user message); use /rewind if history needs repair"
					}
					o.eventCh <- common.StatusEvent{ID: o.id, Status: "error", Error: errors.New(msg)}
				}
			} else {
				o.eventCh <- common.StatusEvent{ID: o.id, Status: "error", Error: err}
			}
			break
		}

		if !hasPending {
			o.eventCh <- common.StatusEvent{ID: o.id, Status: "idle"}
			break
		}
	}

	// Check if stop was requested and send StopRequestedEvent
	if o.IsStopRequested() {
		o.eventCh <- common.StopRequestedEvent{ID: o.id}
	}
}

// lastMessageCarriesImage reports whether the message on top of history is a
// user message whose parts include an inline image. It is the guard for the
// unsupported-image rollback: the pop is only safe when the message it would
// remove is the very message carrying the image the provider rejected.
//
// A tool-sourced image (a role:"tool" message with a late_image_ref part) can
// never satisfy this predicate, so the rollback does not fire for it and the
// session needs /rewind or /new instead. That is deliberate: popping the last
// user message in that case would delete the user's prompt while leaving the
// offending image in history, so every retry would fail identically. Because
// nothing is popped there, imageUnsupportedError reports that case as
// image_unsupported_in_history so the TUI can say so.
func lastMessageCarriesImage(history []client.ChatMessage) bool {
	if len(history) == 0 {
		return false
	}
	last := history[len(history)-1]
	if last.Role != "user" {
		return false
	}
	for _, p := range last.Content.Parts {
		if p.Type == client.ContentPartImageURL {
			return true
		}
	}
	return false
}

// imageUnsupportedError picks the status error for a rejected image request.
// image_unsupported means the offending message was just popped (a user message
// that carried the image); image_unsupported_in_history means the image lives in
// a message this rollback cannot remove (a tool result), so the session needs
// /rewind or /new — the TUI renders a different hint for it.
//
// It must be called BEFORE the rollback pops anything: image_unsupported
// asserts that the rejected message is gone, so it is only truthful when the
// pop is about to happen (lastMessageCarriesImage is true). Deciding after the
// pop would mislabel a no-op rollback as a successful one and the user would
// never be told to /rewind or /new.
func imageUnsupportedError(history []client.ChatMessage) error {
	if lastMessageCarriesImage(history) {
		return errors.New("image_unsupported")
	}
	return errors.New("image_unsupported_in_history")
}

// isBadRequestStatusError reports whether err carries an HTTP 400 from the
// LLM API, even through the executor's "stream error: ..." wrapping.
func isBadRequestStatusError(err error) bool {
	var se *client.StatusError
	return errors.As(err, &se) && se.StatusCode == http.StatusBadRequest
}

func (o *BaseOrchestrator) Events() <-chan common.Event {
	return o.eventCh
}

func (o *BaseOrchestrator) Cancel() {
	o.mu.Lock()
	defer o.mu.Unlock()

	o.pendingMsgs = nil

	if o.cancel != nil {
		o.cancel()
	}

	children := make([]common.Orchestrator, len(o.children))
	copy(children, o.children)

	for _, child := range children {
		child.Cancel()
	}

	select {
	case o.stopCh <- struct{}{}:
		// Signal sent
	default:
		// Already signaled, ignore
	}
}

func (o *BaseOrchestrator) IsStopRequested() bool {
	select {
	case <-o.stopCh:
		return true
	default:
		return false
	}
}

func (o *BaseOrchestrator) History() []client.ChatMessage {
	return o.sess.History
}

func (o *BaseOrchestrator) Session() *session.Session {
	return o.sess
}

func (o *BaseOrchestrator) SystemPrompt() string {
	return o.sess.SystemPrompt()
}

func (o *BaseOrchestrator) ToolDefinitions() []client.ToolDefinition {
	return o.sess.GetToolDefinitions()
}

func (o *BaseOrchestrator) Context() context.Context {
	o.mu.RLock()
	defer o.mu.RUnlock()
	return o.ctx
}

func (o *BaseOrchestrator) Middlewares() []common.ToolMiddleware {
	o.mu.RLock()
	defer o.mu.RUnlock()
	return o.middlewares
}

func (o *BaseOrchestrator) Registry() *common.ToolRegistry {
	return o.sess.Registry
}

func (o *BaseOrchestrator) Children() []common.Orchestrator {
	o.mu.RLock()
	defer o.mu.RUnlock()
	out := make([]common.Orchestrator, len(o.children))
	copy(out, o.children)
	return out
}

func (o *BaseOrchestrator) Parent() common.Orchestrator {
	return o.parent
}

func (o *BaseOrchestrator) Reset() error {
	o.mu.Lock()
	defer o.mu.Unlock()
	if err := o.sess.StartNewConversation(); err != nil {
		return err
	}
	for _, registeredTool := range o.sess.Registry.All() {
		if resetter, ok := registeredTool.(common.ConversationResetter); ok {
			resetter.ResetConversationState()
		}
	}
	return nil
}

func (o *BaseOrchestrator) Rewind(index int) error {
	o.mu.Lock()
	defer o.mu.Unlock()
	if index < 0 || index >= len(o.sess.History) {
		return fmt.Errorf("invalid history index")
	}
	o.sess.History = o.sess.History[:index]
	if o.sess.HistoryPath != "" {
		if err := session.SaveHistory(o.sess.HistoryPath, o.sess.History); err != nil {
			return err
		}
		// Rewind writes through SaveHistory directly and never reaches the
		// session's own save path, so the image sweep has to be called here or a
		// rewind past an image would orphan its blob. Best-effort and a no-op when
		// the session has no images directory.
		o.sess.PruneImages()
		return o.sess.UpdateSessionMetadata()
	}
	return nil
}

// NextChildID atomically reserves and mints the next child ID under o.mu. The
// counter is shared across agent types (e.g., `researcher-subagent-0`, then
// `coder-subagent-1`), matching the legacy `len(children)` numbering scheme.
func (o *BaseOrchestrator) NextChildID(agentType string) (string, error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	id := fmt.Sprintf("%s-subagent-%d", agentType, o.childSeq)
	if err := o.sess.UpdateSubagentSeq(o.childSeq + 1); err != nil {
		return "", fmt.Errorf("failed to reserve child ID: %w", err)
	}
	o.childSeq++
	return id, nil
}

func (o *BaseOrchestrator) AddChild(child common.Orchestrator) {
	o.mu.Lock()
	o.children = append(o.children, child)
	if bChild, ok := child.(*BaseOrchestrator); ok {
		bChild.parent = o
	}
	o.mu.Unlock()

	o.eventCh <- common.ChildAddedEvent{
		ParentID: o.id,
		Child:    child,
	}
}
