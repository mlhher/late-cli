package executor

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"late/internal/client"
	"late/internal/common"
	"late/internal/pathutil"
	"late/internal/session"
	"late/internal/skill"
	"late/internal/tool"
	"late/internal/trust"
)

// --- Stream Accumulator ---

// StreamAccumulator collects streaming deltas into coherent content.
// This replaces the duplicated accumulation logic in tui/state.go (GenerationState.Append)
// and agent/agent.go (manual accumulation loop).
type StreamAccumulator struct {
	Content      string
	Reasoning    string
	ToolCalls    []client.ToolCall
	Usage        client.Usage
	FinishReason string
	// Timings and Progress hold the latest speed numbers the server sent for
	// the current stream (llama.cpp); zero / nil when it sends none.
	Timings  client.Timings
	Progress *client.PromptProgress
}

// Append merges a single streaming delta into the accumulated state.
func (a *StreamAccumulator) Append(res common.StreamResult) {
	a.Content += res.Content
	a.Reasoning += res.ReasoningContent

	if res.Usage.TotalTokens > 0 {
		a.Usage = res.Usage
	}

	if res.FinishReason != "" {
		a.FinishReason = res.FinishReason
	}
	if res.Timings != (client.Timings{}) {
		a.Timings = res.Timings
	}
	if res.Progress != nil {
		a.Progress = res.Progress
	}

	for _, delta := range res.ToolCalls {
		index := delta.Index
		// Locate the slot BY ITS INDEX FIELD, not by slice position:
		// providers are not required to number tool calls from zero, and
		// fragments may interleave (e.g. 1-based numbering with deltas for
		// call 1 and call 2 alternating). Position-based lookup treated the
		// index as a slice offset, so such fragments landed as orphaned
		// entries (no ID, no name) or spliced into another call's slot.
		// Matching on the Index field merges fragments by identity; a delta
		// whose index matches no existing slot is appended as a new entry,
		// preserving the data. Lookup only ever ranges over the slice, so a
		// malformed index can never index out of range.
		slot := -1
		for i := range a.ToolCalls {
			if a.ToolCalls[i].Index == index {
				slot = i
				break
			}
		}
		if slot >= 0 {
			a.ToolCalls[slot].Function.Arguments += delta.Function.Arguments
			if delta.Function.Name != "" {
				a.ToolCalls[slot].Function.Name = delta.Function.Name
			}
			if delta.ID != "" {
				a.ToolCalls[slot].ID = delta.ID
			}
		} else {
			a.ToolCalls = append(a.ToolCalls, delta)
		}
	}
}

// Reset clears all accumulated state.
func (a *StreamAccumulator) Reset() {
	a.Content = ""
	a.Reasoning = ""
	a.ToolCalls = nil
	a.FinishReason = ""
	a.Timings = client.Timings{}
	a.Progress = nil
}

// --- Tool Execution ---

// ExecuteToolCalls runs a slice of tool calls against the session.
// It uses the provided middlewares to wrap the base tool execution.
// Results are added to the session history.
func ExecuteToolCalls(ctx context.Context, sess *session.Session, toolCalls []client.ToolCall, middlewares []common.ToolMiddleware) error {
	// pendingImages carries the images the call currently running returned out of
	// band. Tool calls execute strictly sequentially, so one variable is exact; a
	// map keyed by tool-call ID would lose images when an ID is empty or repeats.
	var pendingImages []common.ImageRef

	// Base execution logic
	baseRunner := func(ctx context.Context, tc client.ToolCall) (string, error) {
		t := sess.Registry.Get(tc.Function.Name)
		if t == nil {
			return fmt.Sprintf("Error: tool '%s' not found", tc.Function.Name), nil
		}
		if it, ok := t.(common.ImageTool); ok {
			out, err := it.ExecuteWithImages(ctx, json.RawMessage(tc.Function.Arguments))
			if err != nil {
				return "", err
			}
			pendingImages = out.Images
			return out.Text, nil
		}
		return sess.ExecuteTool(ctx, tc)
	}

	// Wrap with middlewares (in reverse order so first middleware is outermost)
	runner := baseRunner
	for i := len(middlewares) - 1; i >= 0; i-- {
		runner = middlewares[i](common.ToolRunner(runner))
	}

	for _, tc := range toolCalls {
		// Images belong to the call that produced them: reset before every
		// call, including the fail-closed bash path below which never runs
		// the runner.
		pendingImages = nil

		// Fail-closed: if no confirmation middleware is provided, do not
		// execute shell commands (they must be explicitly approved by a
		// middleware such as the TUI confirm middleware).
		if len(middlewares) == 0 {
			if t := sess.Registry.Get(tc.Function.Name); t != nil {
				if _, ok := t.(*tool.ShellTool); ok {
					result := "shell command requires explicit approval before execution"
					if err := sess.AddToolResultMessage(tc.ID, result); err != nil {
						return err
					}
					continue
				}
			}
		}

		result, err := runner(ctx, tc)
		if err != nil {
			// Images are staged by the base runner before any middleware sees
			// the text, so a vetoed result has to drop them here.
			pendingImages = nil
			result = fmt.Sprintf("Error executing tool %s: %v", tc.Function.Name, err)
		}
		// The tool text plus any refusal notes become the message content; the
		// accepted images are stored and referenced in that same message (blobs
		// written before the refs land in history).
		text, accepted := sess.AttachToolImages(result, pendingImages)
		if len(accepted) == 0 {
			if err := sess.AddToolResultMessage(tc.ID, text); err != nil {
				return err
			}
			continue
		}
		if err := sess.AppendToolResultWithImages(tc.ID, text, accepted); err != nil {
			return err
		}
	}
	return nil
}

// --- Tool Registration ---

// RegisterTools registers the common tool set and available skills on a
// session's registry with no capabilities probed: every tool describes itself
// as if the model had none.
func RegisterTools(reg *tool.Registry, enabledTools map[string]bool, role ...string) {
	RegisterToolsWithCaps(reg, enabledTools, common.Capabilities{}, role...)
}

// RegisterToolsWithCaps is RegisterTools for a session whose model capabilities
// are known. caps is read when a tool is asked to describe itself, not here, so
// a client swap is honoured.
func RegisterToolsWithCaps(reg *tool.Registry, enabledTools map[string]bool, caps common.Capabilities, role ...string) {
	RegisterBuiltinTools(reg, enabledTools, caps, role...)
	RegisterSkillTools(reg)
}

// RegisterBuiltinTools registers the enabled built-in tools on reg, telling each
// one what the model it will serve can accept.
func RegisterBuiltinTools(reg *tool.Registry, enabledTools map[string]bool, caps common.Capabilities, role ...string) {
	if enabledTools == nil {
		enabledTools = make(map[string]bool)
	}

	roleName := ""
	if len(role) > 0 {
		roleName = strings.TrimSpace(role[0])
	}

	if enabledTools["read_file"] {
		reg.Register(tool.NewReadFileToolWithCaps(caps))
	}
	if enabledTools["search_content"] || enabledTools["search_tool"] {
		reg.Register(&tool.SearchContentTool{})
	}
	if enabledTools["find_files"] || enabledTools["search_tool"] {
		reg.Register(&tool.FindFilesTool{})
	}
	if enabledTools["bash"] {
		reg.Register(&tool.ShellTool{
			HasWriteTools: enabledTools["write_file"] || enabledTools["target_edit"],
			Role:          roleName,
		})
	}
	if enabledTools["write_implementation_plan"] {
		reg.Register(tool.WriteImplementationPlanTool{})
	}
	if enabledTools["write_file"] {
		reg.Register(tool.WriteFileTool{})
	}
	if enabledTools["target_edit"] {
		reg.Register(tool.NewTargetEditTool())
	}

	// Register Todo planning tools (orchestrator-only, not inherited by subagents)
	if enabledTools["create_todos"] || enabledTools["list_todos"] || enabledTools["finish_todo"] {
		var todos []tool.Todo
		var mu sync.Mutex
		if enabledTools["create_todos"] {
			reg.Register(tool.CreateTodosTool{Todos: &todos, Mu: &mu})
		}
		if enabledTools["list_todos"] {
			reg.Register(tool.ListTodosTool{Todos: &todos, Mu: &mu})
		}
		if enabledTools["finish_todo"] {
			reg.Register(tool.FinishTodoTool{Todos: &todos, Mu: &mu})
		}
	}
}

// RegisterSkillTools discovers and registers skill activation and reference tools on reg.
func RegisterSkillTools(reg *tool.Registry) {
	// The project-level `.late/skills` directory is only scanned when
	// project-local loading is enabled (see trust.ProjectLocalDisabled):
	// a project's skills contribute instructions straight into the model's
	// context and register their `scripts/` as executable tools, so an
	// untrusted folder must not have its skills discovered at all —
	// "cloning a repo" and "executing it" have to stay different things.
	// The user-level (global) skills directory is the user's own state and
	// is always scanned; when the folder IS trusted the behaviour is
	// unchanged, project skills included.
	skillDirs := []string{}
	if userSkillsDir, err := pathutil.LateSkillsDir(); err == nil {
		skillDirs = append(skillDirs, userSkillsDir)
	}
	if !trust.ProjectLocalDisabled() {
		skillDirs = append(skillDirs, pathutil.LateProjectSkillsDir())
	}

	skills, err := skill.DiscoverSkills(skillDirs)
	if err == nil && len(skills) > 0 {
		skillMap := make(map[string]*skill.Skill)
		for _, s := range skills {
			name := s.ID
			if name == "" {
				name = s.Metadata.Name
			}
			skillMap[name] = s
		}
		reg.Register(tool.ActivateSkillTool{
			Skills: skillMap,
			Reg:    reg,
		})
		reg.Register(tool.SkillReadReferenceTool{
			Skills: skillMap,
		})
	}
}

func RegisterExternalTools(reg *tool.Registry, enabledExternalTools map[string]common.ExternalTool) {
	if reg == nil || len(enabledExternalTools) == 0 {
		return
	}

	keys := make([]string, 0, len(enabledExternalTools))
	for name := range enabledExternalTools {
		keys = append(keys, name)
	}
	sort.Strings(keys)

	for _, name := range keys {
		externalTool := enabledExternalTools[name]
		path := externalTool.Path
		if strings.TrimSpace(name) == "" || strings.TrimSpace(path) == "" {
			continue
		}
		// OpenAI-compatible endpoints reject tool names
		// outside [A-Za-z0-9_-] and names over 64 characters, so
		// the raw config key is registered under its sanitized form.
		sanitized := common.SanitizeToolName(name)
		if sanitized == "" {
			continue
		}
		// First wins: never overwrite a tool that already owns the
		// name (built-in, earlier external tool, or another config
		// key that sanitizes to the same name).
		if reg.Get(sanitized) != nil {
			continue
		}
		// Pin a project-relative path to an absolute path once, at
		// registration: the late process never chdirs after startup, so
		// the current working directory is the project directory.
		// Resolving here (not at exec time) keeps a later per-call cwd
		// from redirecting exec to a different binary than the one
		// configured. Entries whose path fails to resolve are skipped,
		// and bare single-segment names (e.g. "gofmt") are left
		// as-is to keep resolving via PATH at exec time.
		if !filepath.IsAbs(path) && strings.ContainsRune(path, os.PathSeparator) {
			abs, err := filepath.Abs(path)
			if err != nil {
				continue
			}
			path = abs
		}
		reg.Register(tool.NewExternalBinaryTool(sanitized, path, externalTool.Description))
	}
}

// --- Consume Stream ---

// ConsumeStream drains a stream channel pair into a StreamAccumulator.
// It calls onChunk (if non-nil) for each delta, enabling real-time UI updates.
// On error, the accumulator contains the partial response, including the triggering delta.
func ConsumeStream(
	ctx context.Context,
	outCh <-chan common.StreamResult,
	errCh <-chan error,
	onChunk func(common.StreamResult),
) (*StreamAccumulator, error) {
	acc := &StreamAccumulator{}
	var reasoning, content streamRepetition
	detectLoops := loopThresholdFromContext(ctx) > 0

	for res := range outCh {
		acc.Append(res)
		if detectLoops && reasoning.repeating(acc.Reasoning) {
			return acc, fmt.Errorf("repeating reasoning: %w", ErrRepeatingStream)
		}
		if detectLoops && content.repeating(acc.Content) {
			return acc, fmt.Errorf("repeating content: %w", ErrRepeatingStream)
		}
		if onChunk != nil {
			onChunk(res)
		}

		// Check for context cancellation (stop request)
		select {
		case <-ctx.Done():
			// Context cancelled - stop streaming but return accumulated data
			return acc, nil
		default:
			// Continue streaming
		}
	}

	// Check for stream error
	select {
	case err, ok := <-errCh:
		if ok && err != nil {
			return acc, fmt.Errorf("stream error: %w", err)
		}
	default:
	}

	return acc, nil
}

// --- Full Run Loop (Blocking) ---

// RunLoop handles the core, blocking event loop for autonomous agents.
// It forces the sequence: inference stream -> verifiable accumulation -> history commit -> safe tool execution.
// If the deterministic tool extraction yields zero calls, the loop securely collapses and returns execution control.
// onRetry fires per failed stream attempt that will be retried; onRecover
// fires exactly once per turn whose retries ended in a successful stream
// (i.e. the retry actually produced a response).

func RunLoop(
	ctx context.Context,
	sess *session.Session,
	maxTurns int,
	extraBody map[string]any,
	onStartTurn func(),
	onEndTurn func(),
	onStreamChunk func(common.StreamResult),
	onRetry func(event common.RetryEvent),
	onRecover func(),
	middlewares []common.ToolMiddleware,
) (string, error) {
	var lastContent string

	// Retry budgets for failing LLM stream calls, resolved once per run.
	// Two independent tiers: infrastructure failures (transport errors,
	// 408/429/5xx) draw from the classic maxRetries budget, while HTTP 400
	// bad-body rejections draw from the much smaller, dedicated badBodyBudget.
	maxRetries := maxStreamRetriesFromContext(ctx)
	badBodyBudget := maxBadBodyRetriesFromContext(ctx)
	incompleteReasoningBudget := DefaultMaxEmptyResponseRetries

	// A global disable (--max-stream-retries=0 / negative, or the ctx key)
	// must silence BOTH tiers: the bad-body tier has its own default
	// budget, which would otherwise keep retrying HTTP 400s despite the
	// advertised "retries disabled" contract. An explicit bad-body budget
	// still applies whenever the global budget is positive.
	if maxRetries <= 0 {
		badBodyBudget = 0
		incompleteReasoningBudget = 0
	}

	// Predictive compaction runs at most once per RunLoop invocation: see
	// the pre-attempt heuristic inside the turn loop below.
	predictiveCompactionDone := false
	// predictedHistoryTokens caches the turn's token estimate across the
	// attempt loop (retries see frozen history): 0 means "not computed yet
	// for this turn". Recomputed at the start of each turn — history grows
	// between turns (assistant reply + tool results), so a stale estimate
	// would only ever under-trigger, and one blocking BPE pass per turn is
	// the intended cost.
	predictedHistoryTokens := 0

	// Detects the model repeating identical tool calls with identical results.
	loops := newLoopDetector(loopThresholdFromContext(ctx))

	for i := 0; maxTurns <= 0 || i < maxTurns; i++ {
		if ctx.Err() != nil {
			return "", ctx.Err()
		}
		if onStartTurn != nil {
			onStartTurn()
		}
		predictedHistoryTokens = 0

		// Inner attempt loop around the stream call only: retries never
		// consume a turn (the turn counter above is untouched). Each attempt
		// starts a fresh stream and ConsumeStream builds a fresh accumulator;
		// a failed attempt commits nothing to history. Failures tier into two
		// independent retry budgets: infrastructure failures (transport
		// errors, 408/429/5xx) share the classic maxRetries budget, while
		// HTTP 400 body-parse rejections get their own small dedicated
		// badBodyBudget, because strict OpenAI-compatible gateways often fail
		// transiently while reading the request body. The two budgets use
		// independent counters, so 400 retries never consume infrastructure
		// retry budget and vice versa.
		var acc *StreamAccumulator
		var err error
		infraAttempts, badBodyAttempts, incompleteReasoningAttempts := 0, 0, 0
		// contextRounds counts compaction+retry rounds taken for
		// context-exhaustion failures in THIS turn's attempt loop — the
		// deterministic-failure recovery path (see below), independent of
		// the retry tiers. Capped at maxContextCompactionRounds: two
		// compactions that still leave the request over the limit mean the
		// window is gone; a third compaction would not change that.
		contextRounds := 0
		var recoveryFired bool
		for {
			// Pre-attempt guard (retries only): if the context died while we
			// were waiting in a previous backoff (both select cases below can
			// be ready and the timer may win), do not call StartStream with a
			// dead ctx. Handle it as a cancel, not a new attempt.
			if infraAttempts+badBodyAttempts+incompleteReasoningAttempts > 0 && ctx.Err() != nil {
				return "", err
			}

			// Predictive safeguard (Phase B5): when the model's context
			// window is KNOWN (llama.cpp discovery, or an explicit
			// models[].context-size-tokens) and the estimated request —
			// history (which already includes the incoming user message;
			// Submit appends it before the run starts) + system prompt +
			// tool definitions — crosses 95% of the window, run the
			// installed context compactor once BEFORE burning a doomed
			// request on a provider that would truncate or reject. Capped
			// at one predictive compaction per RunLoop invocation: after
			// one pass the request proceeds even if still over (the
			// provider may truncate as it always did; this is best-effort,
			// not a hard gate). Gated on ctxSize > 0 AND a compactor being
			// installed — with an unknown window there is nothing to
			// predict against, and without a compactor the reactive
			// failure path is the only behavior.
			if !predictiveCompactionDone {
				if ctxSize := sess.Client().ContextSize(); ctxSize > 0 && getContextCompactor() != nil {
					// The estimate is cached across the attempt loop: a failed
					// attempt commits nothing, so history is byte-identical on
					// every retry of this turn — re-tokenizing the whole
					// conversation (blocking BPE) per attempt would be pure
					// waste on a 550k-token history. The cache is invalidated
					// by history growth (tool results land between turns), so
					// each turn re-estimates against current history once.
					if predictedHistoryTokens == 0 {
						predictedHistoryTokens = common.CalculateHistoryTokens(sess.History, sess.SystemPrompt(), sess.GetToolDefinitions())
					}
					if predictedHistoryTokens > ctxSize*95/100 {
						predictiveCompactionDone = true
						runContextCompaction(ctx)
					}
				}
			}

			var onConnect func()
			if (infraAttempts+badBodyAttempts+incompleteReasoningAttempts) > 0 && onRecover != nil {
				onConnect = func() {
					if !recoveryFired {
						recoveryFired = true
						onRecover()
					}
				}
			}

			// A loop can be detected while the server is still sending data.
			streamCtx, cancel := context.WithCancel(ctx)
			streamCh, errCh := sess.StartStream(streamCtx, extraBody, onConnect)
			acc, err = ConsumeStream(streamCtx, streamCh, errCh, onStreamChunk)
			cancel()
			if err == nil && acc.FinishReason == "length" {
				// A stream can "succeed" while still being a context
				// exhaustion verdict: providers that truncate instead of
				// rejecting end the stream with finish_reason=length and a
				// usage total at (or near) the window. Classify it exactly
				// like an HTTP-level context rejection so the same
				// compaction+retry safeguard applies; the output-truncation
				// continuation below only handles the remaining case (a
				// max_tokens cap on a non-full context).
				ctxSize := sess.Client().ContextSize()
				if ctxSize > 0 && acc.Usage.TotalTokens > 0 &&
					float64(acc.Usage.TotalTokens) >= float64(ctxSize)*0.95 {
					err = &client.ContextExceededError{Reason: "finish_reason=length"}
				}
			}
			if err == nil && ctx.Err() == nil && acc.FinishReason != "length" &&
				strings.TrimSpace(acc.Content) == "" && len(acc.ToolCalls) == 0 &&
				strings.TrimSpace(acc.Reasoning) != "" {
				err = common.ErrIncompleteReasoningResponse
			}
			if err == nil {
				break
			}

			// Context-exhaustion safeguard (Phase B4): the request is
			// deterministic-failing — the conversation does not fit the
			// model's window, so the retry tiers must not burn budgets on
			// it (classifyStreamError maps the sentinel to retryClassNone).
			// Recovery instead compacts history and retries the request
			// through this same attempt machinery: the failed attempt
			// committed nothing (ConsumeStream errors return before any
			// history write, and a finish_reason=length exhaustion never
			// reached the commit below), so history is intact and the
			// retry is a clean re-request over the shrunken conversation.
			// Only a run that ACTUALLY freed something earns the retry —
			// a shadow report or a failed walk cannot shrink the request.
			// No backoff: nothing about the failure is transient.
			if isContextExceeded(err) && contextRounds < maxContextCompactionRounds {
				contextRounds++
				outcome := runContextCompaction(ctx)
				// A run that freed something rewrote history: the cached
				// per-turn estimate is stale (too high), so drop it — the
				// next predictive check re-estimates against the shrunken
				// conversation instead of re-triggering a redundant pass.
				predictedHistoryTokens = 0
				if outcome.freedSomething() {
					if onRetry != nil {
						// Surface the round so the TUI can show the
						// compaction outcome while the retry streams (the
						// verb branch keys off the sentinel in the error).
						onRetry(common.RetryEvent{
							ID:          common.GetOrchestratorID(ctx),
							Attempt:     contextRounds,
							MaxAttempts: maxContextCompactionRounds,
							Delay:       0,
							Err:         fmt.Errorf("%w (%s)", err, normalizeContextGuidance(outcome.summary())),
						})
					}
					continue
				}
				// Unrecoverable: no compactor, compaction unavailable, the
				// run failed, or it freed nothing. Surface the typed error
				// with the guidance and the observed outcome — retry tiers
				// intentionally untouched.
				return "", contextExceededGuidance(err, outcome)
			}

			// Terminal per tier: budget exhausted for this failure's class or
			// a non-retryable failure. Propagates byte-identically to the
			// pre-retry behavior.
			//
			// Server-requested Retry-After: both retry tiers can carry a
			// *client.StatusError (429/408/5xx in the infra tier, 400 in the
			// bad-body tier), so the error chain is inspected once here and
			// the requested delay — 0 when absent or invalid — is combined
			// with the local jittered backoff below. effectiveRetryDelay
			// guarantees the wait is never shorter than the server asked
			// (capped at retryAfterCeiling) and the existing timer select
			// keeps it cancelable.
			var retryAfter time.Duration
			var se *client.StatusError
			if errors.As(err, &se) {
				retryAfter = se.RetryAfter
			}
			var delay time.Duration
			switch classifyStreamError(err) {
			case retryClassNone:
				// Non-retryable failure, same as before.
				return "", err
			case retryClassInfra:
				if infraAttempts >= maxRetries {
					return "", err
				}
				infraAttempts++
				delay = effectiveRetryDelay(streamRetryDelay(infraAttempts), retryAfter)
				if onRetry != nil {
					onRetry(common.RetryEvent{
						ID:          common.GetOrchestratorID(ctx),
						Attempt:     infraAttempts,
						MaxAttempts: maxRetries,
						// Effective delay: max(local jittered backoff,
						// server-requested Retry-After, capped).
						Delay: delay,
						Err:   err,
					})
				}
			case retryClassBadBody:
				if badBodyAttempts >= badBodyBudget {
					return "", err
				}
				badBodyAttempts++
				delay = effectiveRetryDelay(streamRetryDelay(badBodyAttempts), retryAfter)
				if onRetry != nil {
					onRetry(common.RetryEvent{
						ID:          common.GetOrchestratorID(ctx),
						Attempt:     badBodyAttempts,
						MaxAttempts: badBodyBudget,
						// Effective delay, same combination as the infra tier.
						Delay: delay,
						Err:   err,
					})
				}
			case retryClassIncompleteReasoning:
				if incompleteReasoningAttempts >= incompleteReasoningBudget {
					return "", err
				}
				incompleteReasoningAttempts++
				delay = effectiveRetryDelay(streamRetryDelay(incompleteReasoningAttempts), retryAfter)
				if onRetry != nil {
					onRetry(common.RetryEvent{
						ID:          common.GetOrchestratorID(ctx),
						Attempt:     incompleteReasoningAttempts,
						MaxAttempts: incompleteReasoningBudget,
						Delay:       delay,
						Err:         err,
					})
				}
			}

			timer := time.NewTimer(delay)
			select {
			case <-timer.C:
				// Backoff elapsed: loop around for a fresh StartStream and a
				// fresh accumulator via ConsumeStream.
			case <-ctx.Done():
				timer.Stop()
				// CANCEL SEMANTICS: a stop during the backoff sleep must land
				// on the same path as a mid-stream cancel (TUI "Stopped", no
				// error box). Returning the underlying stream error is safe
				// because BaseOrchestrator's error branch checks ctx.Err()
				// and routes canceled runs to the stop path instead of
				// emitting StatusEvent{error}.
				return "", err
			}
		}

		// The attempt loop above exits only via break-on-success or an early
		// return, so reaching here means an attempt finally produced a
		// response. If at least one retry happened in this turn, signal
		// recovery exactly once: the turn-start callback fired before the
		// retries, so no thinking event will announce it.
		if (infraAttempts+badBodyAttempts+incompleteReasoningAttempts) > 0 && onRecover != nil && !recoveryFired {
			// Signal recovery if not already fired upon connect (e.g. mock session).
			onRecover()
		}

		if acc.FinishReason == "length" {
			// Deterministic context exhaustion was already classified inside
			// the attempt loop (the safeguard ran the compactor and retried,
			// or the run ended with its guidance). Reaching the commit path
			// with a length finish means the context is NOT full: the
			// provider cut the OUTPUT at a max_tokens cap. The pre-existing
			// continuation behavior applies — save the partial response and
			// ask the model to continue more concisely.
			if err := sess.AddAssistantMessageWithTools(acc.Content, acc.Reasoning, nil); err != nil {
				return "", fmt.Errorf("failed to save history: %w", err)
			}
			if err := sess.AddUserMessage(common.TruncatedNoticePrefix + " due to length limit. Please continue, but be more concise.]"); err != nil {
				return "", fmt.Errorf("failed to save history: %w", err)
			}
			continue
		}

		// If stopped, the last tool call might be partially streamed and thus invalid JSON.
		// We shouldn't save corrupted tool calls to the session history.
		if ctx.Err() != nil {
			var validCalls []client.ToolCall
			for _, tc := range acc.ToolCalls {
				// A simple check: if the arguments are valid JSON, keeping it is probably safe.
				// Otherwise, it was cut off mid-stream.
				if json.Valid([]byte(tc.Function.Arguments)) {
					validCalls = append(validCalls, tc)
				}
			}
			acc.ToolCalls = validCalls
		}

		if err := sess.AddAssistantMessageWithTools(acc.Content, acc.Reasoning, acc.ToolCalls); err != nil {
			return "", fmt.Errorf("failed to save history: %w", err)
		}

		if onEndTurn != nil {
			onEndTurn()
		}

		if len(acc.ToolCalls) == 0 {
			return acc.Content, nil
		}

		lastContent = acc.Content

		// If a stop was requested, break the loop before executing tools
		select {
		case <-ctx.Done():
			return lastContent + "\n\n(Stopped by user)", nil
		default:
		}

		if err := ExecuteToolCalls(ctx, sess, acc.ToolCalls, middlewares); err != nil {
			return "", err
		}

		if loops.enabled() && ctx.Err() == nil {
			switch loops.record(turnSignature(acc.ToolCalls, lastToolResults(sess, len(acc.ToolCalls)))) {
			case loopNudge:
				if err := sess.AddUserMessage(loopNudgeMessage); err != nil {
					return "", fmt.Errorf("failed to save history: %w", err)
				}
			case loopStop:
				return "", ErrRepeatedToolCalls
			}
		}

		// Also check after tool execution in case user requested stop during a long tool
		select {
		case <-ctx.Done():
			return lastContent + "\n\n(Stopped by user)", nil
		default:
		}
	}

	return lastContent + "\n\n(Terminated due to max turns limit)", nil
}

// lastToolResults returns the contents of the last n tool-result messages in
// history, oldest first.
func lastToolResults(sess *session.Session, n int) []string {
	out := make([]string, 0, n)
	for i := len(sess.History) - 1; i >= 0 && len(out) < n; i-- {
		if sess.History[i].Role == "tool" {
			out = append(out, sess.History[i].Content.String())
		}
	}
	for l, r := 0, len(out)-1; l < r; l, r = l+1, r-1 {
		out[l], out[r] = out[r], out[l]
	}
	return out
}
