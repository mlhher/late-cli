<p align="center"><img src="assets/late-icon.svg" width="64" alt="Late"></p>
<h1 align="center">Late</h1>

<p align="center">
  <a href="README.md">English</a> | <a href="README.zh-CN.md">简体中文</a> | <a href="README.ja.md">日本語</a>
</p>

<h3 align="center">250k+ tokens of work. 54k in the context window.</h3>

<p align="center">
  Standard coding agents drown in their own output until reasoning degrades.<br>
  Late strips write tools from the planner and blocks bash workarounds.<br>
  Edits are forced into disposable parallel subagents. Exploration goes there by design.<br>
  Your model stays sharp across long-horizon tasks.<br><br>
  <b>&lt;10ms Go binary · Zero dependencies · Local or Cloud · Rootless Podman</b>
</p>

<p align="center">
  <a href="https://github.com/mlhher/late-cli/releases"><img src="https://img.shields.io/github/v/release/mlhher/late-cli?style=flat&color=3fb950" alt="Release"></a>
  <a href="https://github.com/mlhher/homebrew-late"><img src="https://img.shields.io/badge/Homebrew-tap-blue.svg?style=flat" alt="Homebrew"></a>
  <a href="https://github.com/mlhher/late-cli/"><img alt="GitHub Repo stars" src="https://img.shields.io/github/stars/mlhher/late-cli?style=flat&color=8a5cf5"></a>
  <a href="https://deepwiki.com/mlhher/late-cli"><img src="https://img.shields.io/badge/DeepWiki-docs-blue.svg?style=flat" alt="DeepWiki"></a>
</p>

<div align="center">
  <img src="assets/late-subagent-handoff.png" alt="Late 23 minutes into a single autonomous turn inside late-podman: 254k worker tokens across 13+ parallel subagents while the orchestrator holds at 54k">
  <br>
  <sub><b>23m16s into one autonomous turn inside <code>late-podman</code>:</b> 254k tokens across 13+ parallel subagents<br/>while the orchestrator stays at 54k, implementing a 13-unit feature + tests inside Late's own Go codebase.</sub>
</div>

<br/>

> **[Outperforming Claude Code and Codex for Local LLM Workflows](https://agentnativedev.medium.com/outperforming-claude-code-and-codex-for-local-llm-workflows-5de0e2b1add5)** — Agent Native<br>
> *"The same model feels smarter with Late."* — Reddit<br>
> *"You solved local AI coding for me."* — Reddit<br>
> *"Late-CLI is mindblowing... it's a true hidden gem."* — GitHub Discussions<br>
> **Built with Late:** Late is primarily developed inside Late itself.

## 10-Second Quickstart

One statically compiled Go binary. Zero dependencies. No Python venvs, no Node.js.

```bash
# Linux / macOS (Homebrew)
brew tap mlhher/late && brew install late
```

```bash
# Universal fallback (Linux / macOS / Windows WSL)
curl -sfL https://raw.githubusercontent.com/mlhher/late-cli/main/install.sh | bash
```

```bash
# Launch interactively in any project (auto-connects to llama-server on :9931)
cd your-project && late
```

*Manual Binaries: [Linux, macOS, native Windows](https://github.com/mlhher/late-cli/releases)*

📖 [**Read the Quickstart Guide**](./docs/quickstart.md) for persistent settings, autonomous Podman runs, MCP & Skills, Git worktrees, and keybindings.

---

## Why Standard Agents Degrade (And How Late Stops It)

**The Problem:** Standard coding agents dump codebase scans, compiler traces, file reads, and failed diffs into one growing trajectory. As execution noise saturates the KV cache, model reasoning collapses—not because your model is weak, but because the harness poisoned its context.

> **1. The 40% Collapse:** Long-context LLMs suffer up to a **~45% collapse in reasoning accuracy** once context utilization crosses 40–50%, even when all tokens are technically relevant ([Weiwei Wang et al., arXiv 2026: Intelligence Degradation in Long-Context LLMs](https://arxiv.org/abs/2601.15300)).
>
> **2. The Overthinking Tax:** Reasoning models waste **27%–51% of their trajectory** on redundant self-reflection loops ("Wait...", "Hmm") without accuracy gains ([Chenlong Wang et al., EMNLP 2025: Wait, We Don't Need to "Wait"! Removing Thinking Tokens Improves Reasoning Efficiency](https://arxiv.org/abs/2506.08343)).

<br/>

**The Late Solution:** Late treats **central context as the scarce resource**:

1. **Hard-Enforced Tool Pruning (Not a Prompt Suggestion):** The Orchestrator literally has no file-writing tools and repo-mutating bash redirects are AST-blocked. Subagents have no orchestration tools and cannot recursively spawn agents.
2. **Disposable Worker Contexts:** Every edit and most codebase analysis execute in a fresh ephemeral Researcher or Coder scratchpad. Once done, greps, compiler logs, and failed diffs are wiped—only structured, high-signal diagnostics return to the Orchestrator.
3. **Parallel Subagents:** Independent plan steps run concurrently across isolated workers (`--max-async-subagents`), returning all results to the Orchestrator in a single turn without breaking its KV-cache prefix. Scale locally (`llama-server --parallel`) or in the cloud (e.g., [DeepSeek-Flash](https://api-docs.deepseek.com/quick_start/pricing)).
4. **Hybrid Model Routing (`/model`):** Put a frontier reasoning model in the tiny-context Orchestrator seat and offload bulk execution tokens to cheap API or local workers—or run 100% locally on a single GPU.
5. **Real-Time Logit Biasing (EMNLP 2025):** On `llama.cpp`/`llama-server`, Late suppresses redundant filler thinking tokens ("Wait...", "Hmm") on the fly, reclaiming wasted CoT compute without sacrificing accuracy (varies by model).

See the [Feature Matrix](#the-feature-matrix), [FAQ](#faq), and [Architecture Deep Dive](./docs/architecture.md).

```mermaid
flowchart TD
    U["User Prompt"] --> O["Lead Orchestrator (Plans & Verifies Only · No Write Tools)"]
    O -->|"Scoped research task"| R["Researcher Subagents (Fresh Context · 1..N parallel)"]
    O -->|"Scoped edit task"| C["Coder Subagents (Fresh Context · 1..N parallel)"]
    R --> W["Scratchpad Wiped (Greps, Logs, Diffs Discarded)"]
    C --> W
    R -->|"Structured diagnostics only"| O
    C -->|"Structured diagnostics only"| O
```

**A model with a 64k context budget is no longer limited to a 64k task.** The cumulative job can scale into hundreds of thousands of tokens while the orchestrator stays inside its sharp zone, making the same model feel smarter.

---

## The Feature Matrix

| | Late | Monolithic / Optional-Subagent Agents |
| :--- | :--- | :--- |
| **Orchestrator can edit files?** | **Physically blocked (AST + tool pruned)** | Allowed (central context degrades) |
| **Workflow** | **Always-planning orchestrator** | Manual Plan / Build mode toggles |
| **Workers** | **Mandatory for edits, default for research (wiped)** | Optional delegation; noise leaks into main context |
| **KV-Cache** | **Deterministic, cache-stable prefix** | Cache-busting mode switches & prompt churn |
| **Model Routing** | **Hybrid (`/model`: frontier brain + cheap/local workers)** | Main model burns frontier tokens on execution noise |
| **Logit Biasing** | **Native EMNLP 2025 CoT suppression** | None (full overthinking tax every turn) |
| **Startup Time** | **<10ms native Go (zero deps)** | 1s–3s+ (Node.js / Python runtimes) |
| **System Prompt** | **~1,000 tokens** | 300–10,000+ tokens |
| **Overnight Autonomy** | **Built-in rootless Podman (`late-podman`)** | No equivalent workflow |
| **Local LLM Setup** | **Zero config (auto-connects to `llama-server` on `:9931`)** | Manual provider/endpoint config |
| **Telemetry** | **None** | Often enabled by default |

<p align="center"><b>If Late makes your model feel smarter, <a href="https://github.com/mlhher/late-cli">give it a ⭐ on GitHub</a>.</b></p>

---

## Model Connectivity

Late is model-agnostic—run 100% locally, in the cloud, or split orchestrator and worker models on the fly.

**Local Models (Zero Config):**
Start `llama-server` on port `:9931` with any GGUF and launch `late`.

**Cloud Providers (DeepSeek, Claude, GPT, Kimi, GLM, OpenRouter):**

```bash
export OPENAI_BASE_URL="your-api-url"
export OPENAI_API_KEY="your-api-key"
export OPENAI_MODEL="model-name"
```

Press `/model` inside the TUI to switch models live, or see [Advanced Model Configuration](./docs/quickstart.md#advanced-model-configuration-models-and-agent_models) to persist hybrid orchestrator/worker routing in `config.json`.

---

## Additional Features

* **Overnight Autopilot (`late-podman`):** Run Late unattended in an isolated, rootless container with devcontainer support and `--yolo` mode for large-scale refactors without risking your host machine.
* **Universal Plugin System:** Extend Late in any language with custom slash commands, MCP servers, themes, and lifecycle hooks (`onSessionStart`, `onMessageSend`, `onToolCall`, `onToolResult`) via `late plugin install <package>`. Subagents inherit active plugins automatically.
* **Developer Ergonomics:** `/compose` (draft multi-line prompts in `$EDITOR`), `/rewind` (visual history scrubber & turn branching), `/rewind-compose` (rewind to an earlier prompt and rewrite it in `$EDITOR`), `/infobar` & `/timestamps` (persistent toggles), and `late --prompt "..."` (scriptable sessions).
* **Exact-Match Diffs & Sentinel Guards:** Strict `search`/`replace` editing with automatic self-healing on mismatch (edits fail loud, never silent corruption) plus pre-emptive loop detection and corrective nudges.
* **Auditable Subagent Transcripts:** Opt-in on-disk transcripts and metadata for every worker run. Full transparency for debugging overnight jobs without poisoning the orchestrator's active context.
* **Native Tooling & Ecosystem:** Embedded offline `cl100k` BPE tokenizer, `.gitignore`/`.llmignore`-aware codebase search, zero-overhead **MCP** & **Agent Skills**, and **Git Worktrees** for parallel branch sessions.

---

## FAQ

<details>
<summary><b>Don't other coding agents already have subagents?</b></summary>

Many modern tools offer subagents as an optional side-path that the primary agent can ignore whenever convenient. Late **architecturally enforces** isolation:

* **Forced Plan-First Decomposition:** Tasks are broken into atomic, verifiable steps before code is touched.
* **Actionable Diagnostic Reporting:** Subagents return structured, high-signal reports rather than raw logs, keeping the Orchestrator focused strictly on planning and verification.
* **Physical Tool Registry Pruning:** The Orchestrator has no file-writing tools and cannot bypass delegation, while subagents have no orchestration tools and cannot spawn recursive agents.

</details>

<details>
<summary><b>Why not let the main agent edit files directly when it's simpler?</b></summary>

Because optional delegation is not an architectural boundary. The moment a primary agent can read files, run builds, edit diffs, and retry patches in its main trajectory, execution noise accumulates and reasoning degrades toward partial fixes. Late makes direct edits impossible—every codebase mutation flows through a disposable worker so the central planner stays clean until all objectives close.

</details>

<details>
<summary><b>Can't this workflow just be rebuilt with plugins on another agent?</b></summary>

No. Third-party plugins sit on top of an orchestration loop that was not designed around hard isolation. You cannot replicate physical tool namespace pruning, AST-blocked shell output redirection, and flat non-recursive worker separation (`Depth = 1`) with prompts or extension hooks inside a monolithic harness.

</details>

<details>
<summary><b>Can small or quantized local models actually ship complex, real-world tasks?</b></summary>

Yes—this is what Late was built for.

Repeated local testing with **35B-A3B models at 3-bit quantization** running via `llama-server` shows a consistent pattern: Late can spend far more aggregate worker compute than the orchestrator ever retains. In one representative run, agents collectively burned **200,000+ tokens** while the orchestrator stayed below **64k tokens**, autonomously resolving an interwoven 6-file merge conflict with cross-file refactors, duplicated logic, and subtle regressions—compiling cleanly and passing all tests inside a disposable `late-podman` container where the same model repeatedly failed in monolithic harnesses.

By turning context capacity into disposable worker compute, smaller local models can complete tasks far beyond a single-trajectory limit.

</details>

<details>
<summary><b>Doesn't this create a "telephone game" where context gets lost between agents?</b></summary>

In practice, the opposite happens. Subagents are instructed to return concise, structured reports covering exact changes, test outcomes, plan deviations, and challenged assumptions.

In testing, models like `Qwen3.6-35B-A3B` and its finetunes hand back enough signal for the orchestrator to pivot immediately on failures without inheriting thousands of lines of greps, git commands, lint errors, and build logs. The model didn't change—the architecture protecting its decision context did.

</details>

<details>
<summary><b>How do I stop Late from asking for tool approval?</b></summary>

Run `late --yolo` (alias of `--i-promise-i-have-backups-and-will-not-file-issues`), or set `"permission-mode"` in `config.json`. Unsupervised mode is unsupported; see [Tool Approval Mode](docs/quickstart.md#tool-approval-mode-permission-mode). For full autonomy in an isolated container, see [Run Fully Autonomously with Podman](docs/quickstart.md#run-fully-autonomously-with-podman).

</details>

<br>
<p align="center"><b>Questions answered? <a href="https://github.com/mlhher/late-cli">Give Late a ⭐ on GitHub</a> to help others find it.</b></p>

---

## License

Built to create engineering leverage, not to supply free infrastructure for AI startups.

* **Free for Builders:** Use Late freely to write code for any project, including commercial ones. Your generated output is yours.
* **Commercial Infrastructure:** You may not monetize Late itself. Wrapping the orchestration engine into a paid service requires a commercial agreement. *(Converts to GPLv2 on Feb 21, 2030).*
