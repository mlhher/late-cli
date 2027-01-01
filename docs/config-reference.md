# config.json Reference

The reference for Late's `config.json`: every accepted key, its type, its
default, the CLI flag it mirrors, and what it does. Every key below is kept
honest against the `Config` and `ModelSetting` structs in
`internal/config/config.go` by a test (`internal/config/docs_test.go`).

For a guided setup read the [Quickstart](quickstart.md) first; this page is the
key reference.

## File location

| Platform | Path |
| --- | --- |
| macOS | `~/Library/Application Support/late/config.json` |
| Linux | `~/.config/late/config.json` (honors `XDG_CONFIG_HOME`) |
| Windows | `%APPDATA%\late\config.json` |

A missing file is not an error: on first run Late writes a default config that
enables every built-in tool. The file and its directory are permission-hardened
to `0600` / `0700` on every load. Config entries use snake_case for the
provider/tool names and kebab-case for the newer per-model and supervision
entries — both spellings are exactly as listed below.

## Precedence

For every CLI-equivalent entry the resolution is:

> **explicitly passed flag > config.json > built-in default**

A flag that was not passed never wins: Late records which flags were
explicitly passed (`flag.Visit`) and defers to the config entry otherwise.

Layered exceptions to that order:

* Provider settings — the environment overrides config when set:
  `OPENAI_BASE_URL`, `OPENAI_API_KEY`, `OPENAI_MODEL`,
  `LATE_SUBAGENT_BASE_URL`, `LATE_SUBAGENT_API_KEY`, `LATE_SUBAGENT_MODEL`.
  Within config, `late_subagent_*` wins over the legacy `subagent_*` entries,
  which win over the main `openai_*` values.
* `theme` — `--theme` flag > `LATE_THEME` env > config > bundled base theme.
* `max_async_subagents` — `--max-async-subagents` flag > `LATE_MAX_ASYNC_SUBAGENTS` env > config > default.
* The three `permission-mode` flags are mutually exclusive: pass at most one.
* Booleans are plain JSON booleans here: `true`, `false`, or absent.

## Strict parsing

Late prefers a located error over silently accepting a typo'd config:

* **Syntax errors** abort startup with the decoder's message.
* **Unknown config entries** are ignored at load (the decoder skips them), so
  a typo does not crash the run — but it also takes no effect, which is why
  this reference exists.
* **Permission problems** on the config file or its directory are surfaced at
  startup.

## Examples

### Minimal starter

```json
{
  "models": [
    {
      "id": "local",
      "url": "http://localhost:9931",
      "key": "",
      "model": "qwen3.6-35b-a3b"
    }
  ]
}
```

### Fuller example

```json
{
  "enabled_tools": {
    "read_file": true,
    "write_file": true,
    "target_edit": true,
    "bash": true
  },
  "models": [
    {
      "id": "frontier",
      "url": "https://api.deepseek.com",
      "key": "sk-your-key",
      "model": "deepseek-flash"
    },
    {
      "id": "local",
      "url": "http://localhost:9931",
      "key": "",
      "model": "qwen3.6-35b-a3b",
      "context-size-tokens": 32768
    }
  ],
  "agent_models": {
    "orchestrator": "frontier",
    "coder": "local"
  },
  "save_subagent_histories": true
}
```

## Key reference

### Models and providers

| Key | Type | Default | CLI flag | Description |
| --- | --- | --- | --- | --- |
| `models` | array | `[]` | — | Model registry for `/model` and `agent_models`; each entry is `{id, url, key, model, session_id_header_name, context-size-tokens}` (see the nested schema below). |
| `agent_models` | object | `{}` | — | Maps agent roles (`orchestrator`, `researcher`, `coder`, …) to a `models` entry `id` (or, legacy, its model name); persisted by `/model`. |
| `openai_base_url` | string | `http://localhost:9931` | — | Base URL of the main OpenAI-compatible API; `OPENAI_BASE_URL` env overrides when set. |
| `openai_api_key` | string | `""` | — | API key for the main provider; `OPENAI_API_KEY` env overrides when set. |
| `openai_model` | string | `""` | — | Main model id used when no `models`/`agent_models` routing applies; `OPENAI_MODEL` env overrides when set. |
| `context-size-tokens` | number | `0` | — | Single-model fallback for the per-entry `models[].context-size-tokens`: declares the model's context window for setups without `agent_models` routing (the orchestrator and the subagent share it). `0`/unset = unknown (auto-discovery only). |
| `late_subagent_base_url` | string | `""` (inherits main) | — | Dedicated subagent base URL; wins over the legacy `subagent_base_url`; `LATE_SUBAGENT_BASE_URL` env overrides when set. |
| `late_subagent_api_key` | string | `""` (inherits main) | — | Dedicated subagent API key; wins over the legacy `subagent_api_key`; `LATE_SUBAGENT_API_KEY` env overrides when set. |
| `late_subagent_model` | string | `""` (inherits main) | — | Dedicated subagent model; wins over the legacy `subagent_model`; `LATE_SUBAGENT_MODEL` env overrides when set. |

### Subagents

| Key | Type | Default | CLI flag | Description |
| --- | --- | --- | --- | --- |
| `save_subagent_histories` | boolean | `false` | `--save-subagent-histories` | Persist subagent conversation histories under `<sessions>/<session-id>/subagents/`. Image blobs a subagent reads are stored under `…/subagents/<childID>/images/` regardless of this key. |
| `max_async_subagents` | number | `1` | `--max-async-subagents` | Maximum number of subagents running at the same time. `LATE_MAX_ASYNC_SUBAGENTS` env overrides the config value; the CLI flag wins over both. Values ≤ 0 fall back to the default. Above 1, `spawn_subagents` replaces `spawn_subagent` (unless disabled via `enabled_tools`). |
| `auto_switch_view_on_spawn` | boolean | `false` | `--auto-switch-view-on-spawn` | Focus a newly spawned subagent's view automatically, no TAB press needed. When that subagent closes, the view returns to its parent. |

### Supervision and retries

| Key | Type | Default | CLI flag | Description |
| --- | --- | --- | --- | --- |
| `permission-mode` | string | `"ask-for-user-approval"` | `--ask-for-user-approval` / `--i-promise-i-have-backups-and-will-not-file-issues` (alias `--yolo`) | How dangerous commands are supervised: one of the two mode values, each also a CLI flag; the flags override config and are mutually exclusive. |

### Tools and output

| Key | Type | Default | CLI flag | Description |
| --- | --- | --- | --- | --- |
| `enabled_tools` | object | all built-in tools `true` | — | Per-tool switches (see the nested schema below); missing entries are filled from the defaults. |
| `enabled_external_tools` | object | `{}` | — | External binaries exposed as tools to the agent. Keys are tool names; values are a path (executable file or PATH-resolved binary) or an object `{"path": "...", "description": "..."}` (see the nested schema below). |
| `defer_mcp_tools` | string | `"auto"` | `--defer-mcp-tools` | Controls lazy MCP tool schema loading: `"auto"` defers large MCP servers (>8 tools or >8 KB schema) behind `mcp_search` and `mcp_call` while keeping small servers direct, `"always"` defers all MCP tools, `"off"` registers every MCP tool directly. Precedence: `--defer-mcp-tools` > `LATE_DEFER_MCP_TOOLS` env > config > `"auto"`. |
| `skills_dir` | string | `""` | — | Legacy entry, currently unused: skill discovery reads the platform skills directory (`~/.config/late/skills/` etc.) and project-local `.late/skills/`, not this value. |
| `theme` | string | `""` | `--theme` | Plugin theme id (`plugin:name` or bare name); precedence `--theme` > `LATE_THEME` env > this entry > bundled base; persisted by `/themes`. |
| `show-timestamps` | boolean | `false` | — | Show an `HH:MM:SS` timestamp on each transcript message (bottom-right of your prompt card, right-aligned under each reply); toggled and persisted by `/timestamps`. |
| `show-info-bar` | boolean | `true` | — | Show the single-line info bar below the status bar (model, approval mode, todo progress, running subagents, turn time); toggled and persisted by `/infobar`. Set to `false` to hide it. |
| `vte-compat` | string | `"auto"` | `--vte-compat` | Background fix for VTE terminals; `"auto"` detects them, `"on"`/`"off"` force it. Env: `LATE_VTE_COMPAT`. |
| `show-todo-pane` | boolean | unset | — | Unset: the todos side pane starts closed and opens by itself the first time todos are created. `true`: it starts open. `false`: it stays closed and never opens by itself. It stays closed on terminals narrower than 85 columns; `/todos` toggles it during a session. |

### Legacy entries

| Key | Type | Default | CLI flag | Description |
| --- | --- | --- | --- | --- |
| `subagent_base_url` | string | `""` | — | Legacy subagent base URL; superseded by `late_subagent_base_url`, which wins when both are set. |
| `subagent_api_key` | string | `""` | — | Legacy subagent API key; superseded by `late_subagent_api_key`. |
| `subagent_model` | string | `""` | — | Legacy subagent model; superseded by `late_subagent_model`. |

## Nested schemas

### `models` entries

Each element of the `models` array is an object:

* `id` (string, optional) — stable identifier referenced by `agent_models` and
  the `/model` picker; omit it to fall back to the model name.
* `url` (string, required) — OpenAI-compatible base URL.
* `key` (string, required, may be `""`) — API key; local servers need none.
* `model` (string, required) — the model name the provider serves.
* `session_id_header_name` (string, optional) — HTTP header that carries the
  conversation's session ID for providers that require per-session affinity
  (e.g. `x-opencode-session` for OpenCode Go, `x-litellm-session-id` for
  LiteLLM, `CommandCode-Session-Id` for CommandCode). The session ID is
  random, stable within one conversation, and replaced on `/new`. OpenCode
  hosts default to `x-opencode-session` when this is omitted, so existing
  OpenCode Go configs need no change; other providers send no header when it
  is empty.
* `context-size-tokens` (number, optional, default `0` = unknown) — declares
  the model's context window in tokens for backends that never advertise it.
  llama.cpp is auto-discovered (the `/props` and `/v1/models` probes read
  `n_ctx`); generic OpenAI-compatible providers and truncating local gateways
  return nothing, which leaves the context size unknown and the predictive
  compaction heuristic dark. Set this to the model's real window (e.g.
  `32768`) and late behaves as if the backend had advertised it: the
  declared value OVERRIDES discovery (a probe result never clobbers it) and
  also back-fills when discovery finds nothing. Values `<= 0` are ignored.

### `agent_models` values

Keys are agent roles (`orchestrator`, `researcher`, `coder`); values reference
a `models` entry by its `id` (preferred — providers exposing the same model
name stay distinguishable) or, for configs created before ids existed, by the
model name.

### `enabled_tools` entries

Keys are tool names, values booleans. Defaults (all `true`): `read_file`,
`write_file`, `target_edit`, `spawn_subagent`, `spawn_subagents` (legacy alias `batch_spawn_subagents` also disables it when `false`), `bash`, `search_content`,
`find_files`, `create_todos`, `list_todos`, `finish_todo`. Missing entries are
merged from the defaults on load.

### `enabled_external_tools` entries

Keys are tool names (sanitized to `[A-Za-z0-9_-]` at registration). Each value is one of two forms:

* `"gofmt"` (string) — the executable path, or a bare name resolved via `PATH`.
* `{"path": "./scripts/lint", "description": "Runs the project linter."}` (object) — `path` (string) as in the string form; `description` (string, optional) is shown to the model instead of the auto-generated `Execute the external binary ...` line, so the model knows what the tool does and which arguments it takes.

## Internal fields

The `Config` struct also carries fields with the `json:"-"` tag (e.g.
runtime state): they are never serialized and are **not** config.json keys —
using them as one is a no-op here, and a fatal unknown-key error under the
fork's strict parser.

## Project trust gate

This section is not a config.json reference: the trust gate is not a
`config.json` key. It is documented here because it changes what Late loads
at startup and lives in its own file in the same config directory.

### The problem

When Late is opened in a folder that contains a `.late` directory, that
directory holds project-local extensions — plugins, skills, subagents, MCP
servers, and approval allowlists. Loading them can execute arbitrary code
from that repository. Historically this happened automatically and without warning:
opening an untrusted checkout was enough to run whatever it shipped.

### The gate

On first opening a folder whose `.late` directory contains something
actionable (`plugins/`, `skills/`, `subagents/`, `mcp_config.json`,
`allowed_commands.json`, or `allowed_tools.json`), Late now shows a
full-screen security prompt **before** loading anything, offering:

* **Load and trust** — loads the project extensions and remembers the folder
  so it is never asked about again.
* **Safe mode** — ignores every `.late` source for this run: no project
  plugins, no project skills, no project subagents, no project MCP servers,
  no project-local approval allowlists. No project code is evaluated,
  injected, or applied.
* **Quit** — exits Late without loading anything.

Safe mode is the default selection. While safe mode is active the status bar
shows a `SAFE MODE` indicator for the whole session. Safe mode is
deliberately **not** remembered, so a safe-mode folder asks again next time;
use `--safe-mode` for repeatable or scripted use.

Trust is per folder. The one `.late` source read from outside the current
folder is the git repo root's `.late/subagents/`, so a repository's shared
subagents also work from its subfolders: those definitions load only when the
repo root itself is a trusted folder. Otherwise they are skipped with a
warning naming the root; open Late there once and trust it.

### The trust store file

Choosing "Load and trust" records the folder in
`trusted_folders.json` inside the config directory. The directory resolves
exactly as `config.json`'s does (the implementation reuses the same
resolution):

| Platform | Config directory |
| --- | --- |
| macOS | `~/Library/Application Support/late` |
| Linux | `~/.config/late` (honors `XDG_CONFIG_HOME`) |
| Windows | `%APPDATA%\late` |

The file looks like this:

```json
{
  "version": 1,
  "entries": [
    { "path": "/home/u/code/proj", "added_at": "2025-01-01T12:00:00Z" }
  ]
}
```

Notes:

* Paths are stored as canonical absolute paths with symlinks resolved, so
  aliased paths (for example `/tmp` resolving to `/private/tmp` on macOS) map
  to the same trusted folder.
* The file is written atomically with `0600` permissions, and its directory
  is `0700`.
* Trust is scoped to the directory Late was launched from, not to a git
  repository root, because all project-local lookups are working-directory
  relative.

### How to revoke

There is no in-app revocation yet. To stop trusting a folder, remove its
entry from `trusted_folders.json` (or delete the file).

### Flags

* `--safe-mode` — ignore every project-local `.late` source and never prompt.
  Mutually exclusive with `--trust-folder`.
* `--trust-folder` — mark the current folder as trusted, load `.late`
  normally, never prompt. Mutually exclusive with `--safe-mode`.

Non-interactive behaviour: when stdin is not a terminal and the folder is
untrusted, Late does not prompt; it defaults to safe mode and prints a
notice. This is a deliberate fail-closed default for CI and scripts.

### Caveat: `late-podman`

The `late-podman` shell launcher reads `.late/podman-image` and
`.late/devcontainer*.json` outside of the Go process, so this gate does not
cover it.
