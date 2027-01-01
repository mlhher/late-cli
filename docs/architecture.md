# Architecture

[English](architecture.md) | [简体中文](architecture.zh-CN.md)

## Design Goal

Late treats **central context as the scarce resource**.

Standard coding agents accumulate codebase scans, compiler traces, file dumps, and failed diffs into a single expanding trajectory. As execution noise pollutes the context window, model reasoning degrades significantly.

Late splits planning from execution: the **Lead Orchestrator** retains only high-level plans, architectural decisions, and verified results. All intermediate execution noise is absorbed and discarded inside isolated, disposable worker contexts.

<div align="center">
  <br/>
  <img src="../assets/workflow.jpg" alt="Late Architecture: Main Orchestrator routing to ephemeral subagents with automatic context destruction">
  <br/>
</div>

---

## Core Components

### Lead Orchestrator
- **Role:** High-level system architect, planner, and verifier.
- **Capabilities:** Explores high-level project structure, writes implementation plans, tracks progress via todos, and coordinates execution.
- **Hard Constraints:**
  - Cannot directly edit files (`write_file` and `target_edit` are physically unregistered).
  - Destructive shell operations are blocked (including output redirection `>`).
  - Instructed not to perform broad direct codebase scans; delegates discovery to the Researcher.
- **Subagent Spawning:** Dispatches atomic implementation steps to specialized workers sequentially via `spawn_subagent`, or via `spawn_subagents` (which replaces `spawn_subagent` when `max_async_subagents` is above 1 and accepts one or multiple concurrent tasks).

### Researcher
- **Role:** Read-only codebase explorer and contextual investigator.
- **Capabilities:** Uses native search tools (`read_file`, `search_content`, `find_files`) and safe shell commands to trace logic, inspect dependencies, and map repository geography.
- **Context:** Operates in a fresh, isolated context per invocation.
- **Output:** Returns structured, high-signal findings directly to the orchestrator.
- **Restrictions:** Cannot edit files, orchestrate, create implementation plans, manage session todos, or spawn further agents.

### Coder
- **Role:** Focused implementation worker for atomic code modifications.
- **Capabilities:** Uses precise edit tools (`target_edit`, `write_file`) and shell execution (`bash`) to apply diffs, run builds, and execute test suites.
- **Context:** Operates in a fresh, isolated scratchpad for a single assigned task.
- **Output:** Returns concise diagnostics (exact changes made, test outcomes, or encountered ambiguities).
- **Restrictions:** Cannot orchestrate, create implementation plans, manage session todos, or spawn further agents.

---

## Execution Flow

1. **User Request:** User submits a feature request, refactor, or bugfix.
2. **Context Discovery (Optional):** For non-trivial tasks, the Orchestrator invokes `spawn_subagent` (or `spawn_subagents` when `max_async_subagents > 1`, type: `researcher`) to inspect the codebase and report constraints, relevant files, and patterns.
3. **Plan Formulation:** The Orchestrator synthesizes findings and writes a formal plan to `./implementation_plan.md` via `write_implementation_plan`.
4. **Milestone Tracking:** The Orchestrator registers atomic phases using `create_todos`.
5. **Worker Delegation:** (If approved:) The Orchestrator invokes `spawn_subagent` (type: `coder`) for an individual atomic step, or `spawn_subagents` (when `max_async_subagents > 1`) with 1 entry for a sequential step or multiple entries for concurrent execution of independent steps.
6. **Isolated Execution:** The Coder inspects designated files, applies modifications, and runs validation commands within its private context.
7. **Structured Handoff:** The Coder returns a structured summary of applied changes, test results, or blocking issues. Its ephemeral scratchpad is terminated.
8. **Verification & Advancement:** The Orchestrator evaluates the result, marks the task complete via `finish_todo`, and proceeds to the next step.

---

## Why Context Isolation Matters

- **Execution Noise Accumulation:** Full file reads, compiler diagnostics, linters, and failed patch attempts rapidly saturate context windows.
- **Cognitive Degradation:** Empirical benchmarks show long-context models suffer up to a ~45% drop in reasoning accuracy once context utilization crosses 40–50% (arXiv:2601.15300).
- **Disposable Scratchpads:** Failed attempts, test logs, and intermediate grep queries are useful only during execution. Discarding them after task completion prevents low-value execution history from tainting the model's reasoning ability.
- **Focused Central Context:** The Orchestrator's context window contains only architectural intent, milestone status, and verified outcomes.
- **Exceeding Single-Window Limits:** In local testing, models with a 64k context budget have completed 200k+ tokens of aggregate engineering work because execution was distributed across fresh, disposable contexts.

---

## Architectural Enforcement

Unlike systems where subagent delegation is merely prompt-recommended or optional, Late enforces separation at runtime:

- **Physical Tool Namespace Pruning:**
  - Write tools (`write_file`, `target_edit`) are not registered in the Orchestrator's tool registry.
  - Planning and delegation tools (`spawn_subagent`, `spawn_subagents`, `batch_spawn_subagents`, `write_implementation_plan`, `create_todos`, `list_todos`, `finish_todo`) are omitted when constructing subagent registries.
- **Shell-Level Enforcement:**
  - Shell commands pass through an AST and policy engine. Shell output redirection (`>`) is blocked, preventing orchestrator workarounds to write files via shell scripts.
  - Search commands (`grep`, `find`, `rg`) are gated with directions to use native `.gitignore`-aware search tools.
- **Non-Recursive Leaf Workers:** Subagents cannot spawn other subagents. Orchestration hierarchy is strictly flat (Depth = 1).
- **Mandatory Delegation Pipeline:** Because the orchestrator lacks modification primitives, all codebase mutations must pass through worker delegation.

---

## Context & Cache Strategy

- **Deterministic & Cache-Stable Prefixes:** Late avoids toggling between global "Plan" and "Build" modes, preserving KV-cache prompt prefixes across interaction turns. In Late the orchestrator is always planning.
- **Disposable Compute vs. Central Context:** Late intentionally expends more aggregate inference across ephemeral workers to protect the central orchestrator's decision-making context.
- **Optimization Metric:** Late optimizes for **maximum useful work per unit of central context**, rather than minimizing raw aggregate token counts. Cheap, disposable compute is traded for high-fidelity architectural reasoning.

---

## Planning and Todos

- **Plan Initialization:** Plans are committed to disk (`implementation_plan.md`) through `write_implementation_plan` before code modifications begin.
- **Todo Lifecycle:**
  1. `create_todos`: Called by the Orchestrator immediately after the plan is saved to initialize sequential milestones in session memory.
  2. `list_todos`: Consulted by the Orchestrator to monitor overall progress across turns.
  3. `finish_todo`: Invoked by the Orchestrator as each worker successfully delivers and verifies an atomic step.
- **Subagent Protection:** Todo management is restricted to the main orchestrator agent (`id == common.MainAgentID`). Subagents are blocked from modifying session milestones.
- **Resilience Across Turns:** The todo state lives in root orchestrator memory and survives subagent termination, providing a stable backbone throughout multi-step refactors.

---

## Model Routing

- **Default Configuration:** The Lead Orchestrator and all worker subagents share the same configured model by default.
- **Hybrid / Heterogeneous Routing:** Independent models and endpoints can be assigned per agent type (e.g., routing planning to a high-capacity frontier reasoning model, while routing atomic code edits and search to fast, cost-effective models).
- **Model-Agnostic Backend:** Interacts with any standard OpenAI-compatible API endpoint (local or remote).

---

## llama.cpp Integration

- **Automatic Discovery:** Defaults to `http://localhost:9931`. When connected to `llama-server`, Late automatically queries `/props` or `/models` to configure context lengths without manual user setup.
- **Live Inference Stats:** For llama.cpp backends the request also asks for `timings_per_token` and `return_progress`, so the status bar can show prompt evaluation progress (`prompt 64% · 5.2k t/s`), the live generation speed and the time to first token (`42.3 t/s · ttft 0.8s`). Other backends still get the time to first token, plus an average speed once the call completes (from the token count the server reports). The chip is hidden on terminals narrower than 90 columns.
- **Empirical Logit Biasing:** Late implements model-dependent logit suppression inspired by EMNLP 2025 research showing 27%–51% reductions in redundant reasoning tokens without accuracy loss in the evaluated settings. It penalizes repetitive self-reflection tokens ("Wait...", "Hmm") at the sampling layer.
- **Model-Dependent Tuning:** Logit bias maps adapt based on detected model architecture and tokenizers.

---

## Stream Retry Policy

Late wraps each LLM stream call in two independent retry tiers, each with its own budget and counter:

- **Infrastructure tier:** Covers transport errors (connection refused/reset, timeouts, mid-body disconnects) and HTTP 408/429/5xx. Budgeted via `-max-stream-retries` / `LATE_MAX_STREAM_RETRIES` (default: 10; `0` or a negative value disables stream retrying). Precedence is CLI flag > environment variable > built-in default.
- **Mid-stream interruptions:** Mid-body transport failures arrive after the server has already accepted the request (HTTP 200) — HTTP/2 RST_STREAM / INTERNAL_ERROR (classic error text: `stream error: stream ID N; INTERNAL_ERROR; received from peer`), GOAWAY, connection resets, and truncated bodies — so the client wraps them in a typed `StreamInterruptedError`, which is retried from the infrastructure budget. The single exception is an SSE line exceeding the 1 MB scanner cap (`bufio.ErrTooLong`), which fails fast because retrying cannot shrink the line.
- **Bad-body tier:** Covers HTTP 400 only, with a dedicated small budget (3 attempts, `DefaultMaxBadBodyRetries`; not yet flag-configurable). Strict OpenAI-compatible gateways (e.g. z.ai/GLM) frequently fail transiently while reading the request body ("read body failed"), which a few quick retries resolve; genuinely malformed requests still terminate after this small bounded budget. A global disable (`-max-stream-retries 0` or negative) silences both tiers — including this one — so a globally disabled run never retries HTTP 400s either.
- **Backoff:** Exponential — 500 ms base doubling per attempt, capped at 30 s, with full jitter (uniform over `[0, cap]`). A server `Retry-After` header is honored as a backoff floor — the combined wait is never shorter than the server requested — capped at 5 minutes so a hostile or buggy server cannot hang an interactive session; the wait remains cancelable throughout.
- **Fail-fast errors:** Errors that retrying cannot help are never retried: TLS certificate/trust failures (untrusted authority, hostname mismatch, invalid or expired chains), non-TLS bytes on a TLS connection, unsupported URL schemes, HTTP-on-HTTPS, context cancellation, and permanent client errors (401/403/404). Unknown errors also fail fast, exactly like the pre-retry behavior.
- **Independent counters:** 400 retries never consume the infrastructure budget, and vice versa.
- **Retry status and recovery:** While an attempt is being retried, the status line reads `retry N/M after Xs backoff` — a statement of the backoff applied before the next attempt, rendered once and never updated, so it does not imply a live countdown. A dedicated `RecoveryEvent` announces recovery the moment a retried attempt succeeds — exactly once per retried turn — instead of waiting for the next turn's "thinking" status.

When retries are exhausted, two guarantees keep the session usable:

- **History sanitization:** Per request, histories interrupted mid-tool-run are repaired — dangling assistant `tool_calls` receive synthesized tool results. Only the outgoing request copy is repaired; the saved history is untouched.
- **Terminal 400 rollback:** If the API still rejects the request body after bad-body retries, the last user message is rolled back, with the rollback persisted in all cases — including when the rollback empties the history (the stale history file is removed from disk; the `.meta.json` sidecar is kept so `--continue` scoping still finds the session) — returning the session to its pre-submit state instead of leaving it blocked.

---

## Loop Detection

`executor.RunLoop` guards against a model repeating itself. After each turn that issues tool calls, it computes a signature: a SHA-256 over every call's tool name, canonicalized arguments (JSON re-marshaled, so key order and whitespace do not matter) and its result. Folding the result in means the same command with different output counts as progress.

A small window of the last `2 × N` signatures (`N` = `-loop-threshold` / `LATE_LOOP_THRESHOLD`, default 5) is checked for period-1 (`A,A,…`) or period-2 (`A,B,A,B,…`) repetition over the last `N` or `2N` turns. On the first detection a one-time `[Loop detected …]` user message is appended to the history; if the very next turn repeats again, `RunLoop` returns `ErrRepeatedToolCalls`, which surfaces as a normal error status in the TUI. Any deviation resets the detector.

During a response, Late checks reasoning and visible text separately. It skips tool arguments because files may contain repetitive data. Each 4 KiB block is compared with the preceding 8 KiB. If at least 124 of 128 fragments match in each of three consecutive blocks, Late cancels the request and returns `ErrRepeatingStream` without retrying or saving the partial turn. Detection starts at 20 KiB per field and may miss cycles longer than 8 KiB. Positive thresholds affect only the tool-call turn count. Zero and negative values disable both checks.

---

## Persistence

- **Root Session History:** Orchestrator conversation history is persisted to disk under `<sessionsDir>/<sessionID>.json` alongside a `.meta.json` sidecar for state resumption. The sidecar records the project directory where the session was started (`working_dir`), which `--continue-project` uses to scope resume to the current project — the git repository root of the working directory, falling back to the working directory itself outside a repository — with a same-file identity check so symlinked paths still match.
- **Optional Subagent Histories:** Active subagent contexts are ephemeral in memory during execution. When enabled, subagent transcripts are persisted to `<sessionsDir>/<sessionID>/subagents/<childID>.json` for auditing and debugging. Images a subagent reads are still written to `…/subagents/<childID>/images/` even when histories are disabled.
- **Image Blobs:** Images the agent reads with `read_file`, or receives from an MCP tool, are downscaled to a 1568 px long edge and stored content-addressed under `<sessionsDir>/<sessionID>/images/<sha256>.<ext>` (`…/subagents/<childID>/images/` for subagents), capped at 100 images per session. History keeps only a `late_image_ref` part; `image_url` parts are materialised at request assembly, so the prompt prefix stays stable across turns. Blobs are removed with the session folder and swept when a rewind drops their last reference.
- **Ephemeral Context vs. Disk Audit:** Workers do not leak their raw context into the orchestrator; debugging and post-mortem analysis rely on on-disk transcripts rather than an overloaded central KV cache.

---

## Design Tradeoffs

- **Higher Aggregate Inference:** Multi-agent decomposition consumes more total tokens than single-context execution due to separate system prompts, context loading, and handoffs.
- **Wall-Clock Overhead:** Multi-stage research, delegation, and verification can materially increase wall-clock time compared with direct execution. Late intentionally trades additional time and inference for stronger isolation and sustained decision quality on complex tasks.
- **Handoff Compression:** Summarizing worker execution carries a risk of omitting fine-grained details if a worker returns an incomplete report.
- **Target Workloads:** The architecture is specifically optimized for complex, multi-file, or long-horizon tasks. For trivial single-line changes, the orchestration overhead is unnecessary.
