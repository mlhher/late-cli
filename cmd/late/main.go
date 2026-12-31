package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"late/internal/agent"
	"late/internal/common"
	"late/internal/executor"
	"late/internal/git"
	"late/internal/orchestrator"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"late/internal/assets"
	"late/internal/client"
	appconfig "late/internal/config"
	"late/internal/mcp"
	"late/internal/pathutil"
	"late/internal/plugin"
	"late/internal/session"
	"late/internal/subagent"
	"late/internal/tool"
	"late/internal/trust"
	"late/internal/tui"

	"encoding/json"

	tea "charm.land/bubbletea/v2"
	"charm.land/glamour/v2"
	"golang.org/x/term"
)

// askForUserApprovalUsage is the -h description of -ask-for-user-approval.
//
// This string must contain no back-quoted word: flag.PrintDefaults renders
// the first back-quoted word as the flag's value name, which would advertise
// this boolean flag as taking an argument.
const askForUserApprovalUsage = "Require explicit user approval before running potentially dangerous commands (default; overrides config.json permission-mode)."

// pluginInlineTool adapts a plugin.InlineTool (defined in internal/plugin/tools.go)
// into a common.Tool so the CLI's session registry can dispatch invocations to
// plugin-declared runners. It exists because upstream repurposed
// tool.ScriptTool for skill dispatch only; for arbitrary plugin-defined tools,
// we wrap them here.
//
// The wrapper synthesizes a client.ToolCall from the executor's (args
// json.RawMessage) payload by stitching in the registered name — args is
// strictly the JSON parameters (e.g. {"path": "/foo"}) the model emitted;
// the function name is provided by the registry at dispatch time, so we
// surface the wrapped name rather than re-parse it from args.
type pluginInlineTool struct {
	name        string
	description string
	parameters  json.RawMessage
	runner      func(ctx context.Context, call client.ToolCall) (string, error)
}

func (p pluginInlineTool) Name() string                { return p.name }
func (p pluginInlineTool) ToolSource() string          { return "plugin" }
func (p pluginInlineTool) Description() string         { return p.description }
func (p pluginInlineTool) Parameters() json.RawMessage { return p.parameters }

// RequiresConfirmation always returns true: an inline tool runs an
// arbitrary plugin script, so it must go through the normal user
// confirmation flow like skill scripts (tool.ScriptTool) and MCP tools
// (tool adapter). The plugin docs promise exactly this — plugin-example.md:
// "user confirmation still prompts the user".
func (p pluginInlineTool) RequiresConfirmation(args json.RawMessage) bool {
	return true
}
func (p pluginInlineTool) Execute(ctx context.Context, args json.RawMessage) (string, error) {
	return p.runner(ctx, client.ToolCall{
		Type:     "function",
		Function: client.FunctionCall{Name: p.name, Arguments: string(args)},
	})
}
func (p pluginInlineTool) CallString(args json.RawMessage) string {
	return fmt.Sprintf("Calling plugin tool %q...", p.name)
}

func main() {
	// Parse flags
	helpReq := flag.Bool("help", false, "Show this help and exit.")
	systemPromptReq := flag.String("system-prompt", "", "Replace the built-in system prompt with this text.")
	systemPromptFileReq := flag.String("system-prompt-file", "", "Replace the built-in system prompt with a file's contents (highest priority).")
	useToolsReq := flag.Bool("use-tools", true, "Offer tools to the main agent at all.")
	enableBashReq := flag.Bool("enable-bash", true, "Enable the bash tool.")
	injectCWDReq := flag.Bool("inject-cwd", true, "Replace ${{CWD}} in the system prompt with the working directory.")
	injectSubagentsReq := flag.Bool("inject-subagents", true, "Add the '## Available Subagents' list to the system prompt (at ${{SUBAGENTS}}, else appended).")
	enableSubagentsReq := flag.Bool("enable-subagents", true, "Allow the agent to spawn subagents.")
	limitPlannerReq := flag.Bool("limit-orchestrator-as-planner", false, "Limit the orchestrator to a pure planner: planning, todos, and skill tools remain available, spawn_subagent is forced on, and direct file, shell, search, or external/MCP tool access is removed.")
	gemmaThinkingReq := flag.Bool("gemma-thinking", false, "Prepend the Gemma <|think|> token to the system prompt.")
	subagentMaxTurns := flag.Int("subagent-max-turns", 500, "Maximum turns per subagent.")
	// LATE_MAX_STREAM_RETRIES optionally overrides the default retry budget
	// for LLM stream errors; an explicit -max-stream-retries flag wins over it.
	maxStreamRetriesDefault := executor.DefaultMaxStreamRetries
	if v := os.Getenv("LATE_MAX_STREAM_RETRIES"); v != "" {
		if parsed, err := strconv.Atoi(v); err == nil {
			maxStreamRetriesDefault = parsed
		} else {
			fmt.Fprintf(os.Stderr, "Warning: ignoring invalid LATE_MAX_STREAM_RETRIES %q: %v\n", v, err)
		}
	}
	maxStreamRetries := flag.Int("max-stream-retries", maxStreamRetriesDefault, "Retries for LLM stream errors with backoff; 0 disables. Env: LATE_MAX_STREAM_RETRIES")
	// LATE_LOOP_THRESHOLD optionally overrides the default loop-detection
	// threshold; an explicit -loop-threshold flag wins over it.
	loopThresholdDefault := executor.DefaultLoopThreshold
	if v := os.Getenv("LATE_LOOP_THRESHOLD"); v != "" {
		if parsed, err := strconv.Atoi(v); err == nil {
			loopThresholdDefault = parsed
		} else {
			fmt.Fprintf(os.Stderr, "Warning: ignoring invalid LATE_LOOP_THRESHOLD %q: %v\n", v, err)
		}
	}
	loopThreshold := flag.Int("loop-threshold", loopThresholdDefault, "Identical tool-call turns before warning. Set 0 to disable both tool-call and streaming loop detection. Env: LATE_LOOP_THRESHOLD")
	saveSubagentHistoriesReq := flag.Bool("save-subagent-histories", false, "Persist subagent histories to disk (overrides session and config).")
	enableSqzReq := flag.Bool("enable-sqz", false, "Compress bash tool output with the external 'sqz' binary if available.")
	deferMCPToolsReq := flag.String("defer-mcp-tools", "", "Defer large MCP tool schemas behind mcp_search and mcp_call: auto (default), always, or off. Env: LATE_DEFER_MCP_TOOLS")
	appendSystemPromptReq := flag.String("append-system-prompt", "", "Append this text to the final system prompt.")
	versionReq := flag.Bool("version", false, "Print the version and exit.")
	unsupervisedReq := flag.Bool("i-promise-i-have-backups-and-will-not-file-issues", false, "UNSUPPORTED: run every tool without user confirmation.")
	flag.BoolVar(unsupervisedReq, "yolo", false, "Alias for -i-promise-i-have-backups-and-will-not-file-issues.")
	askForUserApprovalReq := flag.Bool("ask-for-user-approval", false, askForUserApprovalUsage)
	safeMode := flag.Bool("safe-mode", false, "ignore every project-local .late source (plugins, skills, MCP servers, allowlists); never prompt")
	trustFolder := flag.Bool("trust-folder", false, "mark the current folder as trusted, load .late normally; never prompt")
	enableImagesReq := flag.Bool("enable-images", false, "Force-enable image attachments even if the backend does not advertise vision support.")
	continueReq := flag.Bool("continue", false, "Resume the most recently updated session, regardless of which project directory it was started in.")
	continueProjectReq := flag.Bool("continue-project", false, "Resume the most recently updated session for the current project (git repo root of the working directory, or the working directory outside a repo); mutually exclusive with -continue.")
	showCWDReq := flag.Bool("show-cwd", true, "Show the git branch / working directory in the status bar.")
	vteCompatReq := flag.String("vte-compat", "", "Background fix for VTE terminals (GNOME Terminal, Ptyxis, Tilix): auto (on when $VTE_VERSION is set), on or off. Env: LATE_VTE_COMPAT.")
	themeReq := flag.String("theme", "", "Plugin theme id ('plugin:name' or bare name); env: LATE_THEME.")
	promptReq := flag.String("prompt", "", "Start the agent immediately with this prompt.")
	logitBiasReq := flag.String("logit-bias", "", "Main-agent token bias: JSON object or comma-separated TOKEN_ID:BIAS pairs.")
	suppressThinkingWordsReq := flag.Bool("suppress-thinking-words", false, "Bias anti-overthinking tokens (requires the same model for main agent and subagents).")
	subagentLogitBiasReq := flag.String("subagent-logit-bias", "", "Subagent token bias: JSON object or comma-separated TOKEN_ID:BIAS pairs.")
	maxAsyncSubagentsReq := flag.Int("max-async-subagents", 0, "Maximum number of concurrent subagents (default: 1, or from config)")
	autoSwitchViewOnSpawnReq := flag.Bool("auto-switch-view-on-spawn", false, "Switch the view to a newly spawned subagent automatically (default: off, or from config).")

	flag.Usage = func() {
		writeHelp(os.Stderr, flag.CommandLine)
	}
	flag.Parse()

	tool.SetSqzEnabled(*enableSqzReq)

	if *versionReq {
		// Full one-line build identity: version + stamped commit/build
		// date, degrading to the bare dev banner for a plain `go build`.
		fmt.Println(common.VersionDisplay())
		return
	}

	if *helpReq {
		flag.Usage()
		return
	}

	// --continue and --continue-project are mutually exclusive: both select
	// the session to resume, so asking for two is ambiguous (same rule and
	// messaging style as the permission flags).
	if err := validateContinueFlags(*continueReq, *continueProjectReq); err != nil {
		fmt.Fprintf(os.Stderr, "Error: %v\n", err)
		os.Exit(1)
	}

	// -safe-mode and -trust-folder are opposite answers to the same question,
	// so asking for both is ambiguous (same rule and messaging as the pair above).
	trustOpts := trustOptions{safeMode: *safeMode, trustFolder: *trustFolder}
	if err := validateTrustFlags(trustOpts); err != nil {
		fmt.Fprintf(os.Stderr, "Error: %v\n", err)
		os.Exit(1)
	}

	var loadedHistoryPath string
	var resumedSessionTitle string
	var loadedSessionMeta *session.SessionMeta

	switch {
	case *continueReq:
		// --continue: resume the most recently updated session overall,
		// regardless of the project directory it was started in.
		meta, err := resolveContinueSession()
		if err != nil {
			fmt.Fprintf(os.Stderr, "Error getting latest session: %v\n", err)
			os.Exit(1)
		}
		if meta == nil {
			fmt.Fprintln(os.Stderr, "No sessions found to continue.")
			fmt.Fprintln(os.Stderr, "Use `late session list` to see saved sessions, or `late session load <id>` to resume one directly.")
			os.Exit(1)
		}
		loadedHistoryPath = meta.HistoryPath
		resumedSessionTitle = fmt.Sprintf("Resumed session: %s (%s)", meta.ID, meta.Title)
		loadedSessionMeta = meta
	case *continueProjectReq:
		// --continue-project: resume the most recently updated session of
		// the current project (git repo root of the working directory, or
		// the working directory outside a repo). It works from inside a
		// subdirectory because the repo root is matched, not the CWD.
		meta, err := resolveContinueProjectSession()
		if err != nil {
			fmt.Fprintf(os.Stderr, "Error getting latest session: %v\n", err)
			os.Exit(1)
		}
		if meta == nil {
			if projectDir, dirErr := resolveContinueProjectDir(); dirErr == nil {
				fmt.Fprintf(os.Stderr, "No sessions found to continue in project %s.\n", projectDir)
			} else {
				fmt.Fprintln(os.Stderr, "No sessions found to continue in the current project.")
			}
			fmt.Fprintln(os.Stderr, "Use `late session list` to see sessions started in other projects, or `late session load <id>` to resume one directly.")
			os.Exit(1)
		}
		loadedHistoryPath = meta.HistoryPath
		resumedSessionTitle = fmt.Sprintf("Resumed session: %s (%s)", meta.ID, meta.Title)
		loadedSessionMeta = meta
	case flag.NArg() > 0 && flag.Arg(0) == "session":
		sessCmdResult := handleSessionCommand(flag.Args()[1:])
		if sessCmdResult.ShouldExit {
			return
		}
		loadedHistoryPath = sessCmdResult.HistoryPath
		loadedSessionMeta = sessCmdResult.Meta
	}

	if flag.NArg() > 0 && flag.Arg(0) == "worktree" {
		shouldExit := handleWorktreeCommand(flag.Args()[1:])
		if shouldExit {
			return
		}
	}

	// Load App configuration. A load error means the run proceeds with
	// degraded defaults (LoadConfig already wraps the error with the exact
	// config path); keep the message so the TUI status bar can surface it
	// before backend discovery reports.
	appConfig, err := appconfig.LoadConfig()
	configLoadWarning := initialBootstrapStatus(err)
	if err != nil {
		fmt.Fprintf(os.Stderr, "Warning: Failed to load app config: %v\n", err)
	}
	deferMCPMode := *deferMCPToolsReq
	if deferMCPMode == "" {
		deferMCPMode = os.Getenv("LATE_DEFER_MCP_TOOLS")
	}
	if deferMCPMode == "" && appConfig != nil {
		deferMCPMode = appConfig.DeferMCPTools
	}
	tool.SetDefaultDeferMCPMode(deferMCPMode)
	// Resolved before the project-trust gate so its screen gets the same VTE
	// workaround as the main TUI.
	vteCompat, vteErr := appconfig.ResolveVTECompat(appConfig, *vteCompatReq, os.LookupEnv)
	if vteErr != nil {
		fmt.Fprintf(os.Stderr, "Warning: %v\n", vteErr)
	}
	maxAsyncSubagents := appconfig.ResolveMaxAsyncSubagents(appConfig, *maxAsyncSubagentsReq)
	// spawn_subagents replaces spawn_subagent when more than one subagent may run at once.
	enableSubagents := *enableSubagentsReq || *limitPlannerReq
	batchSpawnEnabled := enableSubagents && maxAsyncSubagents > 1 &&
		appConfig != nil && appConfig.BatchSubagentsEnabled()

	// Project-trust gate.
	//
	// This is the FIRST thing that happens once the working directory is
	// known, and it must stay above every consumer of `.late`: the plugin
	// subcommand block below (SetProjectDir/Discover), mcp.LoadMCPConfig,
	// the main-path SetProjectDir/Discover and RegisterPluginSkills,
	// executor.RegisterTools, pluginManager.CallOnSessionStartHooks (which
	// EXECUTES project code) and the bootstrap goroutine's MCP connects.
	// A repository's `.late` is executable content, so "which folders may
	// run code from here?" has to be answered before any of them load.
	cwd, _ := os.Getwd()

	trustDecision, trustNotice, trustErr := resolveProjectTrust(cwd, trustOptions{
		safeMode:    *safeMode,
		trustFolder: *trustFolder,
		// LATE_TRUST_EPHEMERAL=1 (set by late-podman) keeps -trust-folder
		// from writing the trust store; it does nothing on its own.
		ephemeral: os.Getenv("LATE_TRUST_EPHEMERAL") == "1",
		// `late plugin ...` has no UI to prompt with, so it resolves
		// non-interactively instead.
		interactive: !isPluginSubcommand(),
		vteCompat:   vteCompat,
	})

	// "Quit" on the gate ends the run before anything is loaded.
	if errors.Is(trustErr, errTrustGateQuit) {
		return
	}

	// Degraded beats aborted: a trust decision that could not be reached
	// (unreadable store, failed gate) proceeds in safe mode with a notice on
	// stderr rather than killing the run, so late stays usable.
	safeModeActive := trustDecision == trust.DecisionSafe
	if trustErr != nil {
		fmt.Fprintf(os.Stderr, "Warning: %v\n", trustErr)
		fmt.Fprintf(os.Stderr, "Warning: project-local .late extensions are disabled for this run\n")
		safeModeActive = true
	}
	// One switch, read by internal/mcp, internal/executor and
	// internal/tool: it hides the project-local MCP config, skills and
	// approval allowlists for the whole process.
	trust.SetProjectLocalDisabled(safeModeActive)

	// The notice explains an automatic or degraded outcome (safe mode without
	// being asked, trust that could not be persisted, ...). The alt-screen
	// program does not exist yet, so stderr is the only place it can go —
	// and it goes there before any TUI paints over the screen.
	if trustNotice != "" {
		fmt.Fprintf(os.Stderr, "Warning: %s\n", trustNotice)
	}

	projectPluginsDir := filepath.Join(cwd, common.LateProjectPluginsDir())

	// Plugin command handler — dispatches before TUI startup
	var pluginManager *plugin.PluginManager
	if flag.NArg() > 0 && flag.Arg(0) == "plugin" {
		pluginsDir, err := common.LatePluginsDir()
		if err != nil {
			fmt.Fprintf(os.Stderr, "Warning: failed to get plugins directory: %v\n", err)
		} else {
			pm := plugin.NewPluginManager(pluginsDir)
			// Global plugins are always discovered; only the project-local
			// directory is gated on trust. This single guard is what stops
			// project plugins, their skills, hooks, inline tools, slash
			// commands, themes and MCP servers all at once.
			if !safeModeActive {
				if _, err := os.Stat(projectPluginsDir); err == nil {
					pm.SetProjectDir(projectPluginsDir)
				}
			}
			if err := pm.Discover(); err != nil {
				fmt.Fprintf(os.Stderr, "Warning: failed to discover plugins: %v\n", err)
			}
			pluginManager = pm
			if plugin.HandlePluginCommand(pm, flag.Args()[1:]) {
				return
			}
		}
	}

	if flag.NArg() > 0 && flag.Arg(0) == "subagent" {
		if handleSubagentCommand(flag.Args()[1:], appConfig) {
			return
		}
	}

	subagentRegistry, subagentWarnings := subagent.DiscoverDefault(cwd, knownModelRefs(appConfig), knownExternalToolNames(appConfig))
	for _, w := range subagentWarnings {
		loc := w.Path
		if loc == "" {
			loc = w.Subagent
		}
		fmt.Fprintf(os.Stderr, "Warning (%s): %s\n", loc, w.Message)
	}

	// Determine system prompt
	// Priority: --system-prompt-file > --system-prompt > LATE_SYSTEM_PROMPT env var
	var systemPrompt string

	if *systemPromptFileReq != "" {
		content, err := os.ReadFile(*systemPromptFileReq)
		if err != nil {
			fmt.Fprintf(os.Stderr, "Error reading system prompt file: %v\n", err)
			os.Exit(1)
		}
		systemPrompt = string(content)
	} else if *systemPromptReq != "" {
		systemPrompt = *systemPromptReq
	} else if envPrompt := os.Getenv("LATE_SYSTEM_PROMPT"); envPrompt != "" {
		systemPrompt = envPrompt
	} else {
		content, _ := assets.PromptsFS.ReadFile("prompts/instruction-orchestrator.md")
		systemPrompt = common.ApplyOptionalSection(string(content), "batch", batchSpawnEnabled)
		systemPrompt = common.ApplyOptionalSection(systemPrompt, "single", !batchSpawnEnabled)
		systemPrompt = common.ApplyOptionalSection(systemPrompt, "planner", *limitPlannerReq)
		systemPrompt = common.ApplyOptionalSection(systemPrompt, "default", !*limitPlannerReq)
	}

	systemPrompt = injectSubagentsSection(systemPrompt, subagentRegistry.FormatOrchestratorSection(), *injectSubagentsReq && enableSubagents && *useToolsReq)
	systemPrompt = common.ReplacePlaceholders(systemPrompt, map[string]string{
		"${{MAX_ASYNC_SUBAGENTS}}": fmt.Sprintf("%d", maxAsyncSubagents),
	})

	if *injectCWDReq {
		cwd, err := os.Getwd()
		if err == nil {
			systemPrompt = common.ReplacePlaceholders(systemPrompt, map[string]string{
				"${{CWD}}": cwd,
			})
		}
	}

	if *gemmaThinkingReq {
		systemPrompt = "<|think|>" + systemPrompt
	}

	if !*enableBashReq {
		systemPrompt = common.ReplacePlaceholders(systemPrompt,
			map[string]string{
				"${{NOTICE}}": "Bash is disabled. You must not attempt to use execute any bash commands. Doing so will result in an error.",
			})
	}

	if runtime.GOOS == "windows" {
		systemPrompt += "\n\n## Platform Note\nYou are running on **Windows** and commands execute in **PowerShell**. Prefer PowerShell-native commands and syntax:\n- Prefer `Get-ChildItem` (or `dir`) for directory listing\n- Prefer `Get-Content` for reading files\n- Prefer `Remove-Item` for deleting files/directories\n- Prefer `Copy-Item` and `Move-Item` for copy/move operations\n- Prefer `New-Item -ItemType Directory` for explicit directory creation\n- Use PowerShell quoting/escaping rules and avoid Unix-only shell syntax\n- Do NOT use bash/sh-specific features unless explicitly required"
	}

	if *appendSystemPromptReq != "" {
		systemPrompt = systemPrompt + *appendSystemPromptReq
	}

	// Sessions setup

	// Define history path with timestamp-based session ID
	sessionsDir, err := session.SessionDir()
	if err != nil {
		fmt.Fprintf(os.Stderr, "Failed to get session directory: %v\n", err)
		os.Exit(1)
	}
	sessionID := fmt.Sprintf("session-%s", time.Now().Format("20060102-150405"))
	historyPath := filepath.Join(sessionsDir, sessionID+".json")

	if loadedHistoryPath != "" {
		historyPath = loadedHistoryPath
	}

	// Effective session ID for this run — derived from the FINAL history path so
	// resumed sessions keep their original ID (the sessionID var above is a fresh
	// timestamp even on resume). Used to place subagent histories under the right
	// per-session folder. The helper falls back to "" for empty or unsafe IDs,
	// which disables subagent history persistence (in-memory fallback) instead of
	// writing files outside the session folder.
	effectiveSessionID := deriveEffectiveSessionID(historyPath)

	// Load existing history
	history, err := session.LoadHistory(historyPath)
	if err != nil {
		history = []client.ChatMessage{}
	}
	// Initialize MCP client
	mcpClient := mcp.NewClient()
	defer mcpClient.Close()

	// Load MCP configuration
	config, err := mcp.LoadMCPConfig()
	if err != nil {
		fmt.Fprintf(os.Stderr, "Warning: Failed to load MCP config: %v\n", err)
	}

	// Plugin discovery and surface registration
	var (
		skillsDir string
		skillsErr error
	)
	if pluginManager == nil {
		pluginsDir, err := common.LatePluginsDir()
		if err == nil {
			pm := plugin.NewPluginManager(pluginsDir)
			// Set the project-local dir only when this folder is trusted:
			// see the trust gate above. Global plugins are unaffected.
			if !safeModeActive {
				if _, statErr := os.Stat(projectPluginsDir); statErr == nil {
					pm.SetProjectDir(projectPluginsDir)
				}
			}
			if err := pm.Discover(); err != nil {
				fmt.Fprintf(os.Stderr, "Warning: failed to discover plugins: %v\n", err)
			} else {
				// Keep the manager even with zero plugins so plugin command
				// dispatch and hooks remain safely available.
				pluginManager = pm
				// Reconcile skill links even when this project has no plugins.
				skillsDir, skillsErr = pathutil.LateSkillsDir()
				if skillsErr == nil {
					if err := pm.RegisterPluginSkills(skillsDir); err != nil {
						fmt.Fprintf(os.Stderr, "Warning: failed to register plugin skills: %v\n", err)
					}
				}
				if pm.Count() > 0 {
					// Connect plugin MCP servers
					pluginMCP := pm.BuildMCPConfigMap()
					if len(pluginMCP) > 0 && config == nil {
						config = &mcp.MCPConfig{McpServers: make(map[string]mcp.MCPServer)}
					}
					if len(pluginMCP) > 0 && config != nil {
						for name, srv := range pluginMCP {
							config.McpServers[name] = mcp.MCPServer{
								Command:       srv.Command,
								Args:          srv.Args,
								Env:           srv.Env,
								URL:           srv.URL,
								TransportType: srv.TransportType,
								Disabled:      srv.Disabled,
								Dir:           srv.Dir,
							}
						}
					}
				}
			}
		}
	}

	enabledTools := make(map[string]bool)
	if appConfig != nil {
		for toolName, enabled := range appConfig.EnabledTools {
			enabledTools[toolName] = enabled
		}
	}
	enabledExternalTools := make(map[string]common.ExternalTool)
	if appConfig != nil {
		for name, externalTool := range appConfig.EnabledExternalTools {
			if strings.TrimSpace(name) != "" && strings.TrimSpace(externalTool.Path) != "" {
				enabledExternalTools[name] = externalTool
			}
		}
	}

	// Parse explicit user logit bias overrides if provided
	var explicitUserLogitBias map[string]int
	if *logitBiasReq != "" {
		parsed, err := client.ParseLogitBias(*logitBiasReq)
		if err != nil {
			fmt.Fprintf(os.Stderr, "Error parsing --logit-bias: %v\n", err)
			os.Exit(1)
		}
		explicitUserLogitBias = parsed
	}

	var explicitSubagentLogitBias map[string]int
	if *subagentLogitBiasReq != "" {
		parsed, err := client.ParseLogitBias(*subagentLogitBiasReq)
		if err != nil {
			fmt.Fprintf(os.Stderr, "Error parsing --subagent-logit-bias: %v\n", err)
			os.Exit(1)
		}
		explicitSubagentLogitBias = parsed
	}

	// Resolve subagent history persistence opt-in
	// (explicit CLI flag > saved session preference > config file).
	saveSubagentHistoriesCLI := false
	autoSwitchViewOnSpawnCLI := false
	subagentMaxTurnsCLI := false
	flag.Visit(func(f *flag.Flag) {
		switch f.Name {
		case "save-subagent-histories":
			saveSubagentHistoriesCLI = true
		case "auto-switch-view-on-spawn":
			autoSwitchViewOnSpawnCLI = true
		case "subagent-max-turns":
			subagentMaxTurnsCLI = true
		}
	})
	var storedSubagentHistoryPreference *bool
	if loadedSessionMeta != nil {
		storedSubagentHistoryPreference = loadedSessionMeta.SaveSubagentHistories
	}
	saveSubagentHistories := appconfig.ResolveSaveSubagentHistories(appConfig, saveSubagentHistoriesCLI, *saveSubagentHistoriesReq, storedSubagentHistoryPreference)
	autoSwitchViewOnSpawn := appconfig.ResolveAutoSwitchViewOnSpawn(appConfig, autoSwitchViewOnSpawnCLI, *autoSwitchViewOnSpawnReq)

	// Resolve the effective permission mode
	// (explicit CLI flag > config.json permission-mode > ask-for-user-approval).
	permissionMode, permissionModeWarning, err := appconfig.ResolvePermissionMode(appConfig, *askForUserApprovalReq, *unsupervisedReq)
	if err != nil {
		fmt.Fprintf(os.Stderr, "Error: %v\n", err)
		os.Exit(1)
	}
	if permissionModeWarning != "" {
		fmt.Fprintf(os.Stderr, "Warning: %s\n", permissionModeWarning)
	}

	// Initialize Core Components
	resolvedOpenAIConfig := appconfig.ResolveOpenAISettings(appConfig)
	resolvedClientConfig := client.Config{
		BaseURL:      resolvedOpenAIConfig.BaseURL,
		APIKey:       resolvedOpenAIConfig.APIKey,
		Model:        resolvedOpenAIConfig.Model,
		EnableImages: *enableImagesReq,
		LogitBias:    explicitUserLogitBias,
		AppVersion:   common.Version,
	}
	if appConfig != nil {
		if setting, ok := appConfig.GetModelForAgent("orchestrator"); ok {
			resolvedClientConfig.BaseURL = setting.URL
			resolvedClientConfig.APIKey = setting.Key
			resolvedClientConfig.Model = setting.Model
			resolvedClientConfig.SessionIDHeaderName = setting.SessionIDHeaderName
		}
	}
	resolvedSubagentConfig := appconfig.ResolveSubagentSettings(appConfig, resolvedOpenAIConfig)

	// Resolve the todos side pane: closed until the first todos are created
	// (then it opens by itself), unless config.json "show-todo-pane" says
	// otherwise. Width handling happens in the TUI (see model.ShowTodoPane).
	showTodoPane := appConfig.ResolveShowTodoPane()
	autoOpenTodoPane := appConfig.AutoOpenTodoPane()

	// Validate --suppress-thinking-words: only allowed in homogeneous setups
	if err := validateSuppressThinkingWords(*suppressThinkingWordsReq, resolvedClientConfig.Model, resolvedSubagentConfig.Model, appConfig, subagentRegistry); err != nil {
		fmt.Fprintf(os.Stderr, "Error: --suppress-thinking-words is currently only supported when orchestrator and subagents use the same model: %v\n", err)
		os.Exit(1)
	}

	c := client.NewClient(resolvedClientConfig)
	// An explicit context-size-tokens declaration wins over discovery: it is
	// applied BEFORE any request (and before DiscoverBackend can run) and
	// the client never lets a probe result clobber it. Without it the
	// context size stays -1 for providers that never advertise their window,
	// and the predictive compaction heuristic stays dark. Declared on the
	// root client; the subagent client below mirrors its own routed entry.
	if appConfig != nil {
		if setting, ok := appConfig.GetModelForAgent("orchestrator"); ok {
			if ctxSize, ok := setting.ContextSizeOverride(); ok {
				c.SetContextSize(ctxSize)
			}
		} else if appConfig.ContextSizeTokens > 0 {
			// Single-model setups have no agent_models entry: the top-level
			// declaration still reaches the client instead of being silently
			// dropped.
			c.SetContextSize(appConfig.ContextSizeTokens)
		}
	}

	// Initialize Subagent Client
	subagentClient := c
	if len(explicitSubagentLogitBias) > 0 || len(explicitUserLogitBias) > 0 ||
		resolvedSubagentConfig.BaseURL != resolvedClientConfig.BaseURL ||
		resolvedSubagentConfig.APIKey != resolvedClientConfig.APIKey ||
		resolvedSubagentConfig.Model != resolvedClientConfig.Model {
		subagentSessionIDHeader := ""
		if strings.TrimRight(resolvedSubagentConfig.BaseURL, "/") == strings.TrimRight(resolvedClientConfig.BaseURL, "/") {
			subagentSessionIDHeader = resolvedClientConfig.SessionIDHeaderName
		}
		subagentClient = client.NewClient(client.Config{
			BaseURL:             resolvedSubagentConfig.BaseURL,
			APIKey:              resolvedSubagentConfig.APIKey,
			Model:               resolvedSubagentConfig.Model,
			SessionIDHeaderName: subagentSessionIDHeader,
			EnableImages:        *enableImagesReq,
			LogitBias:           explicitSubagentLogitBias,
			AppVersion:          common.Version,
		})
		if appConfig != nil {
			if setting, ok := appConfig.GetModelForAgent("subagent"); ok {
				if ctxSize, ok := setting.ContextSizeOverride(); ok {
					subagentClient.SetContextSize(ctxSize)
				}
			} else if appConfig.ContextSizeTokens > 0 {
				// Same single-model fallback as the root client: the
				// subagent shares the declared window unless it has its
				// own routed entry.
				subagentClient.SetContextSize(appConfig.ContextSizeTokens)
			}
		}
	}

	// Flag overrides
	if !*enableBashReq {
		enabledTools["bash"] = false
	}

	var mcpTools []tool.Tool
	// MCP tool names are now namespaced as "{server}__{tool}" (sanitized —
	// e.g. "graph-rag__list_files"). For backwards compatibility with
	// configs that disable tools by bare name (e.g. "list_files": false),
	// we check the namespaced name first, then fall back to the bare name
	// so existing configs keep working without modification.
	//
	// usedToolNames records every name registered below (MCP first, then
	// inline) so inline tools are deduped against MCP names too — without
	// this, a plugin's inline tool can silently overwrite an MCP-backed
	// tool that sanitizes to the same namespaced name.
	usedToolNames := make(map[string]bool)
	for _, t := range mcpClient.GetTools() {
		if mcpToolEnabled(t, enabledTools) {
			mcpTools = append(mcpTools, t)
			usedToolNames[t.Name()] = true
		}
	}

	var inlineTools []pluginInlineTool
	// Register inline plugin tools (declared in the manifest's `late.tools`
	// field). Each inline tool is run as a local script via runHook and
	// hooks into the same ToolMiddleware chain as MCP-backed tools so
	// onToolCall hooks, confirmations, and tool-result reporting all work
	// uniformly for plugin-declared tools.
	if pluginManager != nil {
		for _, t := range pluginManager.GetInlineTools(usedToolNames) {
			if !toolEnabled(enabledTools, t.Name) {
				continue
			}
			inlineTools = append(inlineTools, pluginInlineTool{name: t.Name, description: t.Description, parameters: t.Parameters, runner: t.Runner})
		}
	}

	sess, subagentTools, pluginToolNames := buildRegistries(c, historyPath, history, systemPrompt, *useToolsReq, enabledTools, enabledExternalTools, mcpTools, inlineTools, *limitPlannerReq)
	if loadedSessionMeta != nil {
		sess.SetSubagentMetadata(loadedSessionMeta.SubagentSeq, loadedSessionMeta.SaveSubagentHistories)
		if loadedSessionMeta.WorkingDir != "" {
			sess.SetWorkingDir(loadedSessionMeta.WorkingDir)
		}
	} else {
		sess.SetSubagentMetadata(0, &saveSubagentHistories)
	}

	// Resolve theme: --theme flag > $LATE_THEME > config.json > bundled base.
	themeID := *themeReq
	if themeID == "" {
		themeID = os.Getenv("LATE_THEME")
	}
	if themeID == "" && appConfig != nil && appConfig.Theme != "" {
		themeID = appConfig.Theme
	}
	themeBytes := tui.LateTheme
	if themeID != "" && themeID != "default" && pluginManager != nil {
		if info, err := pluginManager.GetTheme(themeID); err == nil && info != nil {
			if merged, mErr := tui.ResolveRenderTheme(info.ID, info.Glamour); mErr == nil {
				themeBytes = merged
				themeID = info.ID
				fmt.Fprintf(os.Stderr, "Applied plugin theme: %s\n", info.ID)
			} else {
				themeID = "default"
			}
		} else {
			if err != nil {
				fmt.Fprintf(os.Stderr, "Theme lookup failed for %q: %v\n", themeID, err)
			}
			themeID = "default"
		}
	} else {
		themeID = "default"
	}
	// Initialize common renderer
	renderer, _ := glamour.NewTermRenderer(
		glamour.WithStylesFromJSONBytes(themeBytes),
		glamour.WithWordWrap(80),
		glamour.WithPreservedNewLines(),
	)

	// Create root orchestrator
	// We'll add middlewares later once the program is started
	// Context-exhaustion safeguard (Phase B): install the executor's
	// programmatic compaction hook so a stream request the provider rejects
	// (or truncates) for context exhaustion is recovered in-process — the
	// executor compacts the ROOT session's history and retries the request,
	// instead of surfacing the deterministic failure to the user.
	//
	// Upstream main has no history-compaction pipeline yet (see the
	// compaction PR): there is nothing here that can shrink history, so the
	// hook is installed as a typed failure. The executor's detection, the
	// no-retry-waste classification, the finish_reason=length discriminator,
	// and the guidance surface are all live; only the automatic SHRINK is
	// inert, and the surfaced error says exactly why ("auto-compaction
	// unavailable") instead of a bare failure. The compaction PR replaces
	// this closure with one wrapping the history runner (mutating mode
	// only), and recovery starts working with no executor change.
	// Process-wide like every executor hook (root + subagents share it).
	executor.SetContextCompactor(func(ctx context.Context) (executor.CompactionReport, error) {
		return executor.CompactionReport{}, executor.ErrCompactionUnavailable
	})

	rootAgent := orchestrator.NewBaseOrchestrator(common.MainAgentID, sess, nil, 0)

	model := tui.NewModel(rootAgent, renderer, appConfig)
	// Advertise safe mode in the status bar for the whole session, so the
	// user always knows project code from this folder is not being run.
	model.SafeMode = safeModeActive
	model.PluginToolRegistries = []*common.ToolRegistry{subagentTools}
	if !*limitPlannerReq {
		model.RootPluginToolRegistry = sess.Registry
		model.OnDeferredMCPPrompt = sess.SetDeferredMCPPrompt
	}
	model.SetActiveThemeStyles(themeBytes)
	if themeID != "" {
		model.SelectedTheme = themeID
	}
	model.ApplyOrchestratorModel = func(setting appconfig.ModelSetting) tea.Cmd {
		return func() tea.Msg {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			// Either both biases or none should be sent: only pass logit biases
			// if the switched model matches the configured orchestrator model.
			var bias map[string]int
			if setting.Model == resolvedClientConfig.Model {
				bias = c.LogitBias()
			}
			sess.SetClient(newModelClient(ctx, setting, *enableImagesReq, bias))
			return nil
		}
	}
	subagentSpecs := subagentRegistry.All()
	tuiSubagents := make([]tui.SubagentEntry, 0, len(subagentSpecs))
	for _, spec := range subagentSpecs {
		tuiSubagents = append(tuiSubagents, tui.SubagentEntry{
			Name:            spec.Name,
			Description:     spec.Description,
			Source:          string(spec.Source),
			SourcePath:      spec.SourcePath,
			Async:           spec.Async,
			MaxTurns:        spec.MaxTurns,
			Model:           spec.Model,
			Tools:           spec.Tools,
			ToolsSpecified:  spec.ToolsSpecified,
			DisallowedTools: spec.DisallowedTools,
			SystemPrompt:    spec.SystemPrompt,
			BuiltIn:         spec.BuiltIn,
		})
	}
	model.SetSubagents(tuiSubagents)
	model.DefaultSubagentModel = resolvedSubagentConfig.Model

	if appConfig != nil {
		if setting, ok := appConfig.GetModelForAgent("orchestrator"); ok {
			model.ModelName = setting.Model
		} else {
			model.ModelName = resolvedOpenAIConfig.Model
		}
	} else {
		model.ModelName = resolvedOpenAIConfig.Model
	}
	model.SubagentInfo = model.FormatSubagentInfo()

	// Register plugin command handler + message hook into the TUI.
	if pluginManager != nil {
		if pluginManager.HasMessageSendHooks() {
			model.MessageHook = func(text string) string {
				return pluginManager.HookedMessage(context.Background(), text)
			}
		}
		model.CommandHandler = pluginManager.HandleCommand
	}

	// Register plugin slash commands + theme catalog so plugin commands fire
	// when the user presses Enter.
	if pluginManager != nil && pluginManager.Count() > 0 {
		model.SetPluginCommands(pluginManager.PluginCommands())

		// Map plugin.ThemeInfo to tui.ThemeEntry so the /themes picker and
		// inline `/themes <name>` can resolve plugin themes at runtime.
		// Always include DefaultThemeEntry first so users can revert.
		pluginThemes := pluginManager.AllThemes()
		if len(pluginThemes) > 0 {
			entries := make([]tui.ThemeEntry, 0, len(pluginThemes)+1)
			entries = append(entries, tui.DefaultThemeEntry)
			for _, info := range pluginThemes {
				entries = append(entries, tui.ThemeEntry{
					ID:         info.ID,
					PluginName: info.PluginName,
					ThemeName:  info.ThemeName,
					Glamour:    info.Glamour,
				})
			}
			model.SetThemes(entries)
		}
	}

	// Fire OnSessionStart hooks for every enabled plugin in parallel. This
	// runs once, before the orchestrator is dispatched, so plugin scripts
	// can warm caches, register tools, or print startup announcements.
	if pluginManager != nil {
		pluginManager.CallOnSessionStartHooks()
	}

	model.ShowCWD = *showCWDReq
	model.VTECompat = vteCompat
	model.AutoSwitchViewOnSpawn = autoSwitchViewOnSpawn
	// Set ShowTodoPane BEFORE the SetSize calls below: SetSize -> updateLayout
	// reserves the side-pane width for terminals >= 85 cols and silently
	// closes the pane again below that threshold — the same guard as the
	// /todos command, without a startup toast. Users on narrow terminals
	// can open it with /todos later, which shows the standard toast. If the
	// size cannot be detected here, the initial WindowSizeMsg runs the same
	// updateLayout path.
	model.ShowTodoPane = showTodoPane
	model.TodoPaneAuto = autoOpenTodoPane
	model.LazyHistory = true

	model.PermissionMode = permissionMode

	pOpts := []tea.ProgramOption{
		tea.WithFPS(tui.FrameRate),
	}
	if w, h, err := term.GetSize(int(os.Stdout.Fd())); err == nil && w > 0 && h > 0 {
		model.SetSize(w, h)
		pOpts = append(pOpts, tea.WithWindowSize(w, h))
	} else if w, h, err := term.GetSize(int(os.Stdin.Fd())); err == nil && w > 0 && h > 0 {
		model.SetSize(w, h)
		pOpts = append(pOpts, tea.WithWindowSize(w, h))
	}

	// A degraded app config surfaces as the initial status-bar text so the
	// user sees it on the first paint; the async BootstrapStatusMsg traffic
	// below replaces it as soon as backend discovery reports. "Starting..."
	// only applies to a clean config load.
	if configLoadWarning != "" {
		model.BootstrapStatus = configLoadWarning
	} else {
		model.BootstrapStatus = "Starting..."
	}
	p := tea.NewProgram(model, pOpts...)

	// Clean up detached child sessions and temp outputs if the terminal closes or SSH drops.
	sighup := make(chan os.Signal, 1)
	signal.Notify(sighup, syscall.SIGHUP)
	go func() {
		<-sighup
		// Arm first: Quit blocks if Run hasn't started or its loop is stuck.
		time.AfterFunc(500*time.Millisecond, func() {
			tool.CleanupCommands()
			os.Exit(128 + int(syscall.SIGHUP))
		})
		tool.CleanupCommands()
		p.Quit()
	}()

	// diag is the mid-session diagnostics sink: hook timeouts/errors, hook
	// stderr, and dropped-progress-event notices are delivered to the live
	// TUI as DiagnosticMsg warning toasts instead of raw
	// fmt.Fprintf(os.Stderr, ...) writes, which paint text over the
	// alt-screen (duplicated footer rows, displaced agent-name line). The
	// trailing newline the stderr formatting carries is trimmed here so the
	// toast text is clean. Sources without a sink installed (CLI flows,
	// pre-TUI bootstrap) still fall back to os.Stderr.
	diag := func(msg string) {
		p.Send(tui.DiagnosticMsg{Text: strings.TrimRight(msg, "\n")})
	}

	// toolSync serializes plugin/MCP tool-registry refreshes triggered by
	// MCP servers' own tools/list_changed notifications (wired via
	// mcpClient.OnToolsChanged below). It recomputes the full current tool/
	// command/theme set and diffs it against the last set sent to the TUI.
	var initialRootToolNames []string
	if !*limitPlannerReq {
		directInit, deferredInit, _ := tool.PartitionMCPTools(mcpTools)
		for _, t := range directInit {
			initialRootToolNames = append(initialRootToolNames, t.Name())
		}
		if len(deferredInit) > 0 {
			initialRootToolNames = append(initialRootToolNames, "mcp_search", "mcp_call")
		}
		for _, t := range inlineTools {
			initialRootToolNames = append(initialRootToolNames, t.name)
		}
	}
	toolSync := &pluginToolSync{
		prev:     append([]string(nil), pluginToolNames...),
		prevRoot: initialRootToolNames,
	}
	mcpClient.OnToolsChanged = func() {
		toolSync.refresh(p, mcpClient, pluginManager, enabledTools)
	}

	// bootstrapReady closes when runBootstrap's MCP connections and backend
	// discovery finish. The root orchestrator's run waits on it (inside its
	// worker goroutine) so the first request advertises tools registered
	// during bootstrap; subagent orchestrators never get the gate and never
	// wait. The --prompt path is unaffected: StartPromptMsg is sent after
	// runBootstrap returns, so the gate is already closed there.
	bootstrapReady := make(chan struct{})
	rootAgent.SetBootstrapGate(bootstrapReady)

	// Show and clear the "waiting for bootstrap" status line while the
	// first request sits on the gate. The orchestrator's own reportf
	// diagnostics surface as toasts, which the bootstrap status line
	// hides, so the waiting indication must be a status message. false
	// fires on gate close, stop, and timeout alike, and the final
	// bootstrap status (Active:false) is sent after
	// close(bootstrapReady), so the line always clears.
	rootAgent.SetBootstrapGateWaitNotifier(func(isWaiting bool) {
		if isWaiting {
			p.Send(tui.BootstrapStatusMsg{Text: bootstrapGateWaitStatusText, Active: true})
		} else {
			p.Send(tui.BootstrapStatusMsg{Text: ""}) // Active:false → clears status line
		}
	})

	// Wire TUI integration
	go func() {
		// Set messenger first
		p.Send(tui.SetMessengerMsg{Messenger: p})

		// Install the diagnostics sink now that the program is live: every
		// mid-session diagnostic source reports through the TUI instead of
		// raw stderr (see diag above). Subagent orchestrators are separate
		// instances created per spawn — the runner below installs the same
		// sink on each child.
		if pluginManager != nil {
			pluginManager.SetDiagnostics(diag)
		}
		rootAgent.SetDiagnostics(diag)
		tool.SetDiagnostics(diag)
		if len(subagentWarnings) > 0 {
			diag(fmt.Sprintf("Subagent discovery had %d warning(s): %s (run 'late subagent validate')", len(subagentWarnings), subagentWarnings[0].Message))
		}

		if resumedSessionTitle != "" {
			p.Send(tui.BootstrapStatusMsg{
				Text:   resumedSessionTitle,
				Active: false,
			})
		}

		// Create context with InputProvider
		ctx := context.WithValue(context.Background(), common.InputProviderKey, tui.NewTUIInputProvider(p))
		switch permissionMode {
		case appconfig.PermissionModeUnsupervised:
			ctx = context.WithValue(ctx, common.SkipConfirmationKey, true)
		}
		ctx = context.WithValue(ctx, common.MaxStreamRetriesKey, *maxStreamRetries)
		ctx = context.WithValue(ctx, common.LoopThresholdKey, *loopThreshold)
		rootAgent.SetContext(ctx)

		// Set middlewares (see buildMiddlewares for ordering rationale).
		rootAgent.SetMiddlewares(buildMiddlewares(pluginManager, p, sess.Registry))

		// Start forwarding events from the root agent to the TUI
		ForwardOrchestratorEvents(p, rootAgent)

		// Wait only in this background goroutine: the TUI remains usable while
		// connections and discovery finish, but --prompt needs their results.
		runBootstrap(p, mcpClient, config, c, subagentClient, sess, subagentTools, enabledTools, pluginManager, toolSync, *suppressThinkingWordsReq, *limitPlannerReq, explicitUserLogitBias, explicitSubagentLogitBias, configLoadWarning, bootstrapReady)

		if *promptReq != "" {
			p.Send(tui.StartPromptMsg(*promptReq))
		}
	}()

	// Planner mode forces subagents on (see registerSpawnTool), so the runner
	// is built unconditionally.
	runner := func(ctx context.Context, goal string, ctxFiles []string, agentType string) (string, error) {
		spec, ok := subagentRegistry.Get(agentType)
		if !ok {
			return "", fmt.Errorf("unknown agent type: %s", agentType)
		}

		var (
			routedSetting appconfig.ModelSetting
			hasRoute      bool
		)
		if appConfig != nil {
			if setting, ok := appConfig.GetModelForAgent(agentType); ok {
				routedSetting = setting
				hasRoute = true
			} else if spec.Model != "" {
				if setting, ok := appConfig.GetModelByRef(spec.Model); ok {
					routedSetting = setting
					hasRoute = true
				}
			}
		}

		currentSubagentClient := subagentClient
		if hasRoute {
			var biasForSubagent map[string]int
			if routedSubagentGetsSubagentBias(routedSetting.Model, resolvedSubagentConfig.Model, resolvedClientConfig.Model, *suppressThinkingWordsReq) {
				biasForSubagent = subagentClient.LogitBias()
			}
			currentSubagentClient = newModelClient(ctx, routedSetting, *enableImagesReq, biasForSubagent)
		}

		effectiveMaxTurns := *subagentMaxTurns
		if !subagentMaxTurnsCLI && spec.MaxTurns > 0 {
			effectiveMaxTurns = spec.MaxTurns
		}

		child, err := agent.NewSubagentOrchestratorWithRegistry(
			currentSubagentClient,
			goal,
			ctxFiles,
			agentType,
			enabledTools,
			*injectCWDReq,
			*gemmaThinkingReq,
			effectiveMaxTurns,
			effectiveSessionID,
			saveSubagentHistories,
			rootAgent,
			p,
			subagentRegistry,
			subagentTools,
		)
		if err != nil {
			return "", err
		}
		child.SetMiddlewares(buildMiddlewares(pluginManager, p, child.Registry()))

		// Diagnostics sink: the child is its own BaseOrchestrator
		// instance, so without this its mid-session diagnostics would
		// fall back to raw os.Stderr and paint text over the alt-screen.
		if bo, ok := child.(*orchestrator.BaseOrchestrator); ok {
			bo.SetDiagnostics(diag)
		}

		res, err := child.Execute("")
		if err != nil {
			return "", err
		}

		if child.IsStopRequested() {
			return fmt.Sprintf("The subagent task was explicitly cancelled by the user. Final output before cancellation:\n\n%s", res), nil
		}

		return fmt.Sprintf("The subagent successfully completed its task. Final result:\n\n%s", res), nil
	}

	registerSpawnTool(sess, *enableSubagentsReq, *limitPlannerReq, batchSpawnEnabled,
		tool.SpawnSubagentTool{Runner: runner, Subagents: subagentRegistry.All},
		tool.SpawnSubagentsTool{Runner: runner, MaxConcurrent: maxAsyncSubagents, Subagents: subagentRegistry.All})

	_, err = p.Run()
	tool.CleanupCommands()
	if err != nil {
		fmt.Printf("Unspecified error: %v", err)
		os.Exit(1)
	}
}

// deriveEffectiveSessionID derives this run's session ID from the FINAL
// history path so resumed sessions keep their original ID. It returns ""
// for empty or unsafe results (a crafted meta file could claim an ID like
// ".."), which disables subagent history persistence for the run
// (in-memory fallback) instead of writing files outside the session folder.
func deriveEffectiveSessionID(historyPath string) string {
	id := strings.TrimSuffix(filepath.Base(historyPath), ".json")
	if id == "" || id == "." || id == ".." {
		return ""
	}
	return id
}

// bootstrapGateWaitStatusText is the status-line text the root
// orchestrator's gate-wait notifier shows while the first request waits on
// the bootstrap gate; the orchestrator clears it when the wait ends.
const bootstrapGateWaitStatusText = "Waiting for MCP servers and backend discovery to finish..."

// initialBootstrapStatus decides what the TUI status bar shows before the
// async backend-discovery messages arrive. A failed app-config load returns
// the "config error: ..." warning (the error already names the exact config
// path); a clean load returns "" so the caller falls back to "Starting...".
func initialBootstrapStatus(loadErr error) string {
	if loadErr != nil {
		return fmt.Sprintf("config error: %v", loadErr)
	}
	return ""
}

func newModelClient(ctx context.Context, setting appconfig.ModelSetting, enableImages bool, logitBias map[string]int) *client.Client {
	c := client.NewClient(client.Config{
		BaseURL:             setting.URL,
		APIKey:              setting.Key,
		Model:               setting.Model,
		SessionIDHeaderName: setting.SessionIDHeaderName,
		EnableImages:        enableImages,
		LogitBias:           logitBias,
		AppVersion:          common.Version,
	})
	// An explicit context-size-tokens declaration must be applied BEFORE
	// DiscoverBackend: the setter marks the value explicit, so discovery
	// still identifies the backend but never overwrites the declared
	// window. Applied after the (harmless) constructor either way — the
	// guard inside DiscoverBackend makes the ordering race-free.
	if ctxSize, ok := setting.ContextSizeOverride(); ok {
		c.SetContextSize(ctxSize)
	}
	c.DiscoverBackend(ctx)
	return c
}

// injectSubagentsSection adds the "## Available Subagents" list (roster lines
// from FormatOrchestratorSection) to prompt. It goes where ${{SUBAGENTS}}
// sits (the built-in prompt has it); a prompt without the placeholder (a
// custom one) gets it appended. Disabled, the placeholder is removed and
// nothing is added.
func injectSubagentsSection(prompt, roster string, enabled bool) string {
	const placeholder = "${{SUBAGENTS}}"
	if !enabled {
		return strings.ReplaceAll(prompt, placeholder, "")
	}
	section := "## Available Subagents\n" + roster
	if strings.Contains(prompt, placeholder) {
		return strings.ReplaceAll(prompt, placeholder, section)
	}
	trimmed := strings.TrimRight(prompt, "\n")
	if trimmed == "" {
		return section + "\n"
	}
	return trimmed + "\n\n" + section + "\n"
}

func validateSuppressThinkingWords(suppressThinkingWords bool, orchestratorModel, subagentModel string, appConfig *appconfig.Config, subagentRegistry *subagent.Registry) error {
	if !suppressThinkingWords {
		return nil
	}
	if subagentRegistry == nil {
		builtIns, _ := subagent.BuiltInSpecs()
		subagentRegistry = subagent.NewRegistry(builtIns, nil)
	}
	// A routed subagent (agent_models entry, or a spec `model` that resolves)
	// runs its own model; only the unrouted ones fall back to the default
	// subagent model (subagentModel). This mirrors the runner's client choice.
	// Checking subagentModel unconditionally would reject routed-only setups,
	// where it is unset but never used.
	usesDefaultSubagentModel := false
	for _, sub := range subagentRegistry.All() {
		if setting, ok := appConfig.GetModelForAgent(sub.Name); ok {
			if setting.Model != orchestratorModel {
				return fmt.Errorf("subagent %q uses a different model (%q vs %q)", sub.Name, setting.Model, orchestratorModel)
			}
			continue
		}
		if appConfig != nil && sub.Model != "" {
			if setting, ok := appConfig.GetModelByRef(sub.Model); ok {
				if setting.Model != orchestratorModel {
					return fmt.Errorf("subagent %q uses a different model (%q vs %q)", sub.Name, setting.Model, orchestratorModel)
				}
				continue
			}
		}
		usesDefaultSubagentModel = true
	}
	if usesDefaultSubagentModel && orchestratorModel != subagentModel {
		return fmt.Errorf("orchestrator and subagents use different models (%q vs %q)", orchestratorModel, subagentModel)
	}
	return nil
}

// routedSubagentGetsSubagentBias reports whether a subagent routed (through
// agent_models or its spec's `model`) to routedModel inherits the subagent
// client's logit bias.
// That bias is built for the default subagent model; with
// --suppress-thinking-words it also carries the thinking-word bias,
// tokenized for the orchestrator's model, and validateSuppressThinkingWords
// guarantees every routed subagent runs that model. Matching only against
// the default subagent model would drop the bias in agent_models-only
// setups, where that model is unset.
func routedSubagentGetsSubagentBias(routedModel, defaultSubagentModel, orchestratorModel string, suppressThinkingWords bool) bool {
	if routedModel == defaultSubagentModel {
		return true
	}
	return suppressThinkingWords && routedModel == orchestratorModel
}

// buildMiddlewares assembles the tool-call middleware chain for rootAgent and subagents.
// Middlewares are applied innermost-last, so the plugin onToolCall hooks
// run FIRST (outermost), then the TUI confirmation, then the onToolResult
// hooks. Confirmation must see the arguments AFTER plugins mutated them —
// otherwise a plugin could change the arguments after the user approved
// the call.
func buildMiddlewares(pluginManager *plugin.PluginManager, p tui.Messenger, registry *common.ToolRegistry) []common.ToolMiddleware {
	mws := []common.ToolMiddleware{}
	if pluginManager != nil {
		mws = append(mws, pluginManager.BuildHookMiddlewares(plugin.ToolHookOptions{
			Registry: registry,
			RequiresApproval: func(ctx context.Context, tc client.ToolCall) bool {
				return tui.ToolRequiresConfirmation(ctx, registry, tc)
			},
		})...)
	}
	mws = append(mws, tui.TUIConfirmMiddleware(p, registry))
	if pluginManager != nil {
		mws = append(mws, pluginManager.BuildToolResultMiddlewares(registry)...)
	}
	return mws
}

// pluginToolSync serializes tool/command/theme refreshes sent to the TUI.
// An MCP server's own tools/list_changed notification (wired via
// mcp.Client.OnToolsChanged) can trigger it to recompute the current set.
// Without the mutex, concurrent refreshes could interleave and send a
// diff computed against a stale `prev`.
type pluginToolSync struct {
	mu       sync.Mutex
	prev     []string
	prevRoot []string
}

// refresh recomputes the full current tool set (MCP + inline, with
// cross-source name collisions resolved the same way as the initial
// registration in main()), plus the current plugin commands/themes, and
// sends one PluginChangeMsg diffed against the last set this synced. The
// full command/theme set is always included — never a partial message —
// so a tools-only trigger (an MCP tool list change) can't blank out
// plugin commands/themes in the TUI.
func (s *pluginToolSync) refresh(p *tea.Program, mcpClient *mcp.Client, pluginManager *plugin.PluginManager, enabledTools map[string]bool) {
	s.mu.Lock()
	defer s.mu.Unlock()

	used := make(map[string]bool)
	var mcpAdded []common.Tool
	var added []common.Tool
	for _, t := range mcpClient.GetTools() {
		if !mcpToolEnabled(t, enabledTools) {
			continue
		}
		mcpAdded = append(mcpAdded, t)
		added = append(added, t)
		used[t.Name()] = true
	}

	var inlineAdded []common.Tool
	var cmds []string
	var entries []tui.ThemeEntry
	if pluginManager != nil {
		for _, t := range pluginManager.GetInlineTools(used) {
			if !toolEnabled(enabledTools, t.Name) {
				continue
			}
			it := pluginInlineTool{
				name:        t.Name,
				description: t.Description,
				parameters:  t.Parameters,
				runner:      t.Runner,
			}
			inlineAdded = append(inlineAdded, it)
			added = append(added, it)
		}

		cmds = pluginManager.PluginCommands()
		pluginThemes := pluginManager.AllThemes()
		if len(pluginThemes) > 0 {
			entries = make([]tui.ThemeEntry, 0, len(pluginThemes)+1)
			entries = append(entries, tui.DefaultThemeEntry)
			for _, info := range pluginThemes {
				entries = append(entries, tui.ThemeEntry{
					ID:         info.ID,
					PluginName: info.PluginName,
					ThemeName:  info.ThemeName,
					Glamour:    info.Glamour,
				})
			}
		}
	}

	directMCP, deferredMCP, deferredPrompt := tool.PartitionMCPTools(mcpAdded)
	var rootAdded []common.Tool
	rootAdded = append(rootAdded, directMCP...)
	if len(deferredMCP) > 0 {
		rootAdded = append(rootAdded, tool.NewMCPSearchTool(deferredMCP), tool.NewMCPCallTool(deferredMCP))
	}
	rootAdded = append(rootAdded, inlineAdded...)

	p.Send(tui.PluginChangeMsg{
		Commands:          cmds,
		Themes:            entries,
		RemovedTools:      append([]string(nil), s.prev...),
		AddedTools:        added,
		HasRootToolDiff:   true,
		RootRemovedTools:  append([]string(nil), s.prevRoot...),
		RootAddedTools:    rootAdded,
		DeferredMCPPrompt: deferredPrompt,
	})
	s.prev = s.prev[:0]
	for _, t := range added {
		s.prev = append(s.prev, t.Name())
	}
	s.prevRoot = s.prevRoot[:0]
	for _, t := range rootAdded {
		s.prevRoot = append(s.prevRoot, t.Name())
	}
}

// syncSessionMCPTools reconciles the root session's MCP tools and deferred MCP
// prompt index synchronously as servers connect during bootstrap, ensuring
// large servers stay deferred before bootstrapReady closes.
func syncSessionMCPTools(sess *session.Session, mcpClient *mcp.Client, enabledTools map[string]bool, prev *[]string) {
	if sess == nil || mcpClient == nil || !sess.UseTools() {
		return
	}
	var allMCP []common.Tool
	for _, t := range mcpClient.GetTools() {
		if mcpToolEnabled(t, enabledTools) {
			allMCP = append(allMCP, t)
		}
	}
	for _, name := range *prev {
		sess.Registry.Unregister(name)
	}
	directMCP, deferredMCP, deferredPrompt := tool.PartitionMCPTools(allMCP)
	sess.SetDeferredMCPPrompt(deferredPrompt)

	next := make([]string, 0, len(directMCP)+2)
	for _, t := range directMCP {
		sess.Registry.Register(t)
		next = append(next, t.Name())
	}
	if len(deferredMCP) > 0 {
		sess.Registry.Register(tool.NewMCPSearchTool(deferredMCP))
		sess.Registry.Register(tool.NewMCPCallTool(deferredMCP))
		next = append(next, "mcp_search", "mcp_call")
	}
	*prev = next
}

// mcpToolEnabled preserves raw-name settings even when the exposed MCP
// name has been sanitized, truncated, or deduplicated.
func mcpToolEnabled(t tool.Tool, enabledTools map[string]bool) bool {
	if enabled, ok := enabledTools[t.Name()]; ok {
		return enabled
	}
	if named, ok := t.(interface{ BareName() string }); ok {
		if enabled, exists := enabledTools[named.BareName()]; exists {
			return enabled
		}
	}
	return toolEnabled(enabledTools, t.Name())
}

// toolEnabled checks exact names before legacy aliases. Unknown tools
// default to enabled.
func toolEnabled(enabledTools map[string]bool, name string) bool {
	if v, ok := enabledTools[name]; ok {
		return v
	}
	if idx := strings.Index(name, "__"); idx >= 0 {
		legacy := name[:idx] + ":" + name[idx+2:]
		if v, ok := enabledTools[legacy]; ok {
			return v
		}
	}
	if v, ok := enabledTools[common.BareToolName(name)]; ok {
		return v
	}
	// Old config keys may contain punctuation removed from exposed names.
	// A disabled matching alias wins when multiple raw keys sanitize alike.
	for raw, enabled := range enabledTools {
		if !enabled && common.SanitizeToolName(raw) == common.BareToolName(name) {
			return false
		}
	}
	return true
}

func linkSkillScriptInheritance(orchestratorRegistry, subagentRegistry *tool.Registry) {
	for _, reg := range []*tool.Registry{orchestratorRegistry, subagentRegistry} {
		activate, ok := reg.Get("activate_skill").(tool.ActivateSkillTool)
		if !ok {
			continue
		}
		activate.SubagentReg = subagentRegistry
		reg.Register(activate)
	}
}

type sessionCommandResult struct {
	HistoryPath string
	Meta        *session.SessionMeta
	ShouldExit  bool
}

// validateContinueFlags enforces that at most one of --continue and
// --continue-project is passed: both select the session to resume, so
// requesting both is ambiguous. The messaging mirrors the permission-flag
// exclusivity error.
func validateContinueFlags(continueFlag, continueProjectFlag bool) error {
	if continueFlag && continueProjectFlag {
		return fmt.Errorf("continue flags are mutually exclusive; pass at most one of -continue, -continue-project")
	}
	return nil
}

// resolveContinueSession returns the session to resume for --continue: the
// most recently updated session overall, regardless of which project
// directory it was started in. It returns (nil, nil) when no sessions exist.
func resolveContinueSession() (*session.SessionMeta, error) {
	return session.GetLatestSession()
}

// resolveContinueProjectDir returns the project directory that scopes
// --continue-project: the git repository root containing the current working
// directory (so the flag also works from inside a subdirectory), or the
// working directory itself when it is not inside a git repository.
func resolveContinueProjectDir() (string, error) {
	cwd, err := os.Getwd()
	if err != nil {
		return "", fmt.Errorf("determining current directory: %w", err)
	}
	if root, ok := git.RepoRoot(cwd); ok {
		return root, nil
	}
	return cwd, nil
}

// resolveContinueProjectSession returns the session to resume for
// --continue-project: the most recently updated session whose recorded
// project directory is the current project. It returns (nil, nil) when no
// matching session exists.
func resolveContinueProjectSession() (*session.SessionMeta, error) {
	projectDir, err := resolveContinueProjectDir()
	if err != nil {
		return nil, err
	}
	return session.GetLatestSessionForDir(projectDir)
}

// handleSessionCommand processes session subcommands.
func handleSessionCommand(args []string) sessionCommandResult {
	if len(args) == 0 {
		fmt.Println("Usage: late session <list|load|delete> [args...]")
		fmt.Println("")
		fmt.Println("Commands:")
		fmt.Println("  list [-v]      List all saved sessions (use -v for verbose/detailed view)")
		fmt.Println("  load <id>      Load a session by ID (can use prefix)")
		fmt.Println("  delete <id>    Delete a session by ID")
		return sessionCommandResult{}
	}

	// Parse flags for specific commands
	verbose := false
	commandArgs := args

	switch args[0] {
	case "list":
		// Parse flags for list command
		fs := flag.NewFlagSet("list", flag.ContinueOnError)
		verbosePtr := fs.Bool("v", false, "Verbose output")
		_ = fs.Parse(args[1:])
		verbose = *verbosePtr
		commandArgs = fs.Args()
	case "load", "delete":
		// These commands don't use flags, just pass through
		// commandArgs should be args[1:] to skip the command name
		if len(args) > 1 {
			commandArgs = args[1:]
		} else {
			commandArgs = []string{}
		}
	}

	switch args[0] {
	case "list":
		handleSessionList(verbose)
		return sessionCommandResult{ShouldExit: true}
	case "load":
		if len(commandArgs) < 1 {
			fmt.Println("Error: session ID required")
			fmt.Println("Usage: late session load <id>")
			os.Exit(1)
		}
		meta := handleSessionLoad(commandArgs[0])
		return sessionCommandResult{HistoryPath: meta.HistoryPath, Meta: meta}
	case "delete":
		if len(commandArgs) < 1 {
			fmt.Println("Error: session ID required")
			fmt.Println("Usage: late session delete <id>")
			os.Exit(1)
		}
		if err := handleSessionDelete(commandArgs[0]); err != nil {
			fmt.Fprintf(os.Stderr, "Error: %v\n", err)
			os.Exit(1)
		}
		return sessionCommandResult{ShouldExit: true}
	default:
		fmt.Printf("Unknown session command: %s\n", args[0])
		handleSessionCommand([]string{})
		return sessionCommandResult{ShouldExit: true}
	}
}

// handleSessionList displays all saved sessions
func handleSessionList(verbose bool) {
	metas, err := session.ListSessions()
	if err != nil {
		fmt.Fprintf(os.Stderr, "Error listing sessions: %v\n", err)
		os.Exit(1)
	}

	if len(metas) == 0 {
		fmt.Println("No sessions found.")
		fmt.Println("")
		fmt.Println("Use 'late session load <id>' to load a saved session or start a new session with 'late'.")
		return
	}

	fmt.Println("Available sessions:")
	for _, meta := range metas {
		fmt.Print(strings.TrimSpace(session.FormatSessionDisplay(meta, verbose)) + "\n")
	}
	fmt.Println(session.FormatResumePrompt())
}

// handleSessionLoad returns metadata for the given session ID.
func handleSessionLoad(id string) *session.SessionMeta {
	meta, err := session.LoadSessionMeta(id)
	if err != nil {
		fmt.Fprintf(os.Stderr, "Error loading session: %v\n", err)
		os.Exit(1)
	}
	if meta == nil {
		fmt.Fprintf(os.Stderr, "Session not found: %s\n", id)
		fmt.Println("")
		fmt.Println("Use 'late session list' to see available sessions.")
		os.Exit(1)
	}

	fmt.Printf("Resuming session: %s (%s)\n", meta.ID, meta.Title)
	time.Sleep(500 * time.Millisecond) // Give user a moment to see what's happening
	return meta
}

// removeIfExists removes path, treating an already-missing file as success.
func removeIfExists(path string) error {
	if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
		return err
	}
	return nil
}

// handleSessionDelete removes a session. The session's folder (subagent
// histories and image blobs) and history file are removed before the meta
// file, which is the index entry: a partial failure mid-way leaves the session
// discoverable instead of orphaning its history. A folder that cannot be
// removed is only a warning, so one undeletable file never blocks deleting the
// rest of the session.
func handleSessionDelete(id string) error {
	meta, err := session.LoadSessionMeta(id)
	if err != nil {
		return fmt.Errorf("loading session: %w", err)
	}
	if meta == nil {
		fmt.Println("")
		fmt.Println("Use 'late session list' to see available sessions.")
		return fmt.Errorf("session not found: %s", id)
	}

	// Delete the session's folder (subagent histories and image blobs) first.
	// RemoveSessionFolder treats a missing folder as success, so legacy flat
	// sessions are a no-op. A failure here is a warning, not an error: the
	// history and meta files must still go so the session stays deletable.
	if err := session.RemoveSessionFolder(meta.ID); err != nil {
		fmt.Fprintf(os.Stderr, "Warning: Failed to delete session folder: %v\n", err)
	}

	// Delete history file
	if err := removeIfExists(meta.HistoryPath); err != nil {
		return fmt.Errorf("deleting history: %w", err)
	}

	// Delete metadata last: it is the index entry, so removing it only once
	// everything else is gone keeps a partial failure recoverable.
	sessionsDir, err := session.SessionDir()
	if err != nil {
		return fmt.Errorf("getting session directory: %w", err)
	}
	metaPath := filepath.Join(sessionsDir, meta.ID+".meta.json")
	if err := removeIfExists(metaPath); err != nil {
		return fmt.Errorf("deleting metadata: %w", err)
	}

	fmt.Printf("Deleted session: %s\n", meta.Title)
	return nil
}

// handleWorktreeCommand processes worktree subcommands
// Returns: true if a valid command was handled, false otherwise
func handleWorktreeCommand(args []string) bool {
	if len(args) == 0 {
		fmt.Println("Usage: late worktree <command> [args...]")
		fmt.Println("")
		fmt.Println("Commands:")
		fmt.Println("  list              List all worktrees")
		fmt.Println("  create <path> [branch]  Create a new worktree at given path (defaults to current branch)")
		fmt.Println("  remove <path>     Remove a worktree")
		fmt.Println("  active            Show current worktree")
		return false
	}

	switch args[0] {
	case "list":
		handleWorktreeList()
		return true
	case "create":
		if len(args) < 2 {
			fmt.Println("Error: path required for create command")
			fmt.Println("Usage: late worktree create <path> [branch]")
			return true
		}
		path := args[1]
		branch := ""
		if len(args) >= 3 {
			branch = args[2]
		}
		handleWorktreeCreate(path, branch)
		return true
	case "remove":
		if len(args) < 2 {
			fmt.Println("Error: path required for remove command")
			fmt.Println("Usage: late worktree remove <path>")
			return true
		}
		handleWorktreeRemove(args[1])
		return true
	case "active":
		handleWorktreeActive()
		return true
	default:
		fmt.Printf("Unknown worktree command: %s\n", args[0])
		fmt.Println("")
		fmt.Println("Usage: late worktree <command> [args...]")
		fmt.Println("")
		fmt.Println("Commands:")
		fmt.Println("  list              List all worktrees")
		fmt.Println("  create <path> [branch]  Create a new worktree at given path (defaults to current branch)")
		fmt.Println("  remove <path>     Remove a worktree")
		fmt.Println("  active            Show current worktree")
		return false
	}
}

// handleWorktreeList displays all git worktrees
func handleWorktreeList() {
	worktrees, err := git.ListWorktrees()
	if err != nil {
		fmt.Fprintf(os.Stderr, "Error listing worktrees: %v\n", err)
		os.Exit(1)
	}

	if len(worktrees) == 0 {
		fmt.Println("No worktrees found.")
		return
	}

	fmt.Println("Git worktrees:")
	for _, wt := range worktrees {
		fmt.Printf("  %s", wt.Path)
		if wt.IsDetached {
			fmt.Printf(" (detached from %s)", wt.Branch)
		} else {
			fmt.Printf(" (%s)", wt.Branch)
		}
		if wt.Status != "" {
			fmt.Printf(" - %s", wt.Status)
		}
		fmt.Println()
	}
}

// handleWorktreeCreate creates a new worktree at the specified path
func handleWorktreeCreate(path string, branch string) {
	// If branch not specified, use current branch
	if branch == "" {
		cmd := exec.Command("git", "rev-parse", "--abbrev-ref", "HEAD")
		output, err := cmd.Output()
		if err != nil {
			fmt.Fprintf(os.Stderr, "Error getting current branch: %v\n", err)
			os.Exit(1)
		}
		branch = strings.TrimSpace(string(output))
	}

	// Create the worktree
	if err := git.CreateWorktree(path, branch); err != nil {
		fmt.Fprintf(os.Stderr, "Error creating worktree: %v\n", err)
		os.Exit(1)
	}

	fmt.Printf("Created worktree at %s (branch: %s)\n", path, branch)
}

// handleWorktreeRemove removes an existing worktree
func handleWorktreeRemove(path string) {
	if err := git.RemoveWorktree(path); err != nil {
		fmt.Fprintf(os.Stderr, "Error removing worktree: %v\n", err)
		os.Exit(1)
	}
	fmt.Printf("Removed worktree at %s\n", path)
}

// handleWorktreeActive shows the currently active worktree
func handleWorktreeActive() {
	path, err := git.GetActiveWorktree()
	if err != nil {
		fmt.Fprintf(os.Stderr, "Error getting active worktree: %v\n", err)
		os.Exit(1)
	}

	fmt.Println(path)
}

// ForwardOrchestratorEvents is a helper that recursively forwards all events from an orchestrator
// to the Bubble Tea program.
func ForwardOrchestratorEvents(p *tea.Program, o common.Orchestrator) {
	go func() {
		for event := range o.Events() {
			p.Send(tui.OrchestratorEventMsg{Event: event})
			if added, ok := event.(common.ChildAddedEvent); ok {
				ForwardOrchestratorEvents(p, added.Child)
			}
		}
	}()
}

// buildRegistries builds the two tool registries exactly as main wires them: the
// orchestrator session registry (planner-filtered) and the shared subagent registry,
// which always keeps external, MCP, and inline plugin tools.
func buildRegistries(c *client.Client, historyPath string, history []client.ChatMessage, systemPrompt string, useTools bool, enabledTools map[string]bool, enabledExternalTools map[string]common.ExternalTool, mcpTools []tool.Tool, inlineTools []pluginInlineTool, limitPlanner bool) (*session.Session, *tool.Registry, []string) {
	// Main agent is a planner: explicitly enable planner tools and disable coding tools
	mainTools := make(map[string]bool)
	for k, v := range enabledTools {
		if limitPlanner {
			mainTools[k] = false
		} else {
			mainTools[k] = v
		}
	}
	mainTools["write_implementation_plan"] = true
	mainTools["create_todos"] = true
	mainTools["list_todos"] = true
	mainTools["finish_todo"] = true
	mainTools["write_file"] = false
	mainTools["target_edit"] = false

	subagentRegistry := tool.NewRegistry()
	// The subagent registry is shared and has no session of its own, so it
	// probes the root client for vision support at call time.
	executor.RegisterToolsWithCaps(subagentRegistry, mainTools, common.Capabilities{Vision: func() bool { return c != nil && c.SupportsVision() }}, "Subagent")
	executor.RegisterExternalTools(subagentRegistry, enabledExternalTools)

	sess := session.New(c, historyPath, history, systemPrompt, useTools)
	// Read the session's client at call time so a /model switch (which swaps
	// the client via sess.SetClient) is honoured; a session without a client
	// reports no vision instead of panicking.
	executor.RegisterToolsWithCaps(sess.Registry, mainTools, common.Capabilities{Vision: sess.SupportsVision}, "Orchestrator")
	if !limitPlanner {
		executor.RegisterExternalTools(sess.Registry, enabledExternalTools)
	}
	linkSkillScriptInheritance(sess.Registry, subagentRegistry)

	// Register MCP tools into the subagent registry (direct, so subagent allowlists
	// match individual tools) and into the session registry (deferred when large).
	//
	// pluginToolNames records every plugin-provided tool registered here so
	// toolSync tracks the initial tool set.
	var pluginToolNames []string
	for _, t := range mcpTools {
		subagentRegistry.Register(t)
		pluginToolNames = append(pluginToolNames, t.Name())
	}
	if !limitPlanner && useTools {
		directMCP, deferredMCP, deferredPrompt := tool.PartitionMCPTools(mcpTools)
		sess.SetDeferredMCPPrompt(deferredPrompt)
		for _, t := range directMCP {
			sess.Registry.Register(t)
		}
		if len(deferredMCP) > 0 {
			sess.Registry.Register(tool.NewMCPSearchTool(deferredMCP))
			sess.Registry.Register(tool.NewMCPCallTool(deferredMCP))
		}
	}

	// Register inline plugin tools the same way.
	for _, t := range inlineTools {
		subagentRegistry.Register(t)
		if !limitPlanner {
			sess.Registry.Register(t)
		}
		pluginToolNames = append(pluginToolNames, t.name)
	}

	return sess, subagentRegistry, pluginToolNames
}

// registerSpawnTool registers the spawn tool the root orchestrator gets. Planner
// mode forces subagents on, so spawn_subagent is available even when
// --enable-subagents is off.
func registerSpawnTool(sess *session.Session, enableSubagentsReq, limitPlanner, batchSpawnEnabled bool, spawnSingle tool.Tool, spawnMulti tool.Tool) {
	if !(enableSubagentsReq || limitPlanner) {
		return
	}
	spawn := spawnSingle
	if batchSpawnEnabled {
		spawn = spawnMulti
	}
	sess.Registry.Register(spawn)

	// The orchestrator has no write tools; point its bash description at the
	// spawn tool so file changes go to a subagent instead of being attempted
	// through bash first. Re-registered as a copy rather than mutated in place.
	if sh, ok := sess.Registry.Get("bash").(*tool.ShellTool); ok && !sh.HasWriteTools {
		updated := *sh
		updated.SpawnTool = spawn.Name()
		sess.Registry.Register(&updated)
	}
}

// runBootstrap runs startup work (MCP connections and LLM backend discovery)
// concurrently in the background so the TUI renders immediately. It streams live
// animated status updates into the UI and completes when all tasks finish.
func runBootstrap(p *tea.Program, mcpClient *mcp.Client, config *mcp.MCPConfig, c *client.Client, subagentClient *client.Client, sess *session.Session, subagentRegistry *tool.Registry, enabledTools map[string]bool, pluginManager *plugin.PluginManager, toolSync *pluginToolSync, suppressThinkingWords bool, limitPlanner bool, explicitUserLogitBias, explicitSubagentLogitBias map[string]int, configLoadWarning string, bootstrapReady chan struct{}) {
	var (
		wg             sync.WaitGroup
		mu             sync.Mutex
		connected      int
		failed         []string
		logitBiasToast *tui.ToastMsg
	)

	sendMsg := func(msg tea.Msg) {
		if p != nil {
			p.Send(msg)
		}
	}

	hasMCP := config != nil && len(config.McpServers) > 0

	// Initial notification inside TUI
	if hasMCP {
		sendMsg(tui.BootstrapStatusMsg{
			Text:   "Connecting MCP servers & discovering backend...",
			Active: true,
		})
	} else {
		sendMsg(tui.BootstrapStatusMsg{
			Text:   "Discovering model backend...",
			Active: true,
		})
	}

	// Task 1: MCP Server Connections (concurrent)
	if hasMCP {
		var prevSessionMCP []string
		wg.Add(1)
		go func() {
			defer wg.Done()
			_ = mcpClient.ConnectFromConfigConcurrent(context.Background(), config, func(r mcp.ServerConnectResult) {
				mu.Lock()
				defer mu.Unlock()
				if r.Err != nil {
					failed = append(failed, r.Name)
					sendMsg(tui.BootstrapStatusMsg{
						Text:    fmt.Sprintf("MCP %s failed: %v", r.Name, r.Err),
						Warning: true,
						Active:  true,
					})
					return
				}
				for _, a := range r.Adapters {
					if mcpToolEnabled(a, enabledTools) {
						if subagentRegistry != nil {
							subagentRegistry.Register(a)
						}
					}
				}
				if !limitPlanner && sess != nil {
					syncSessionMCPTools(sess, mcpClient, enabledTools, &prevSessionMCP)
				}
				if toolSync != nil && p != nil {
					toolSync.refresh(p, mcpClient, pluginManager, enabledTools)
				}
				connected++
				sendMsg(tui.BootstrapStatusMsg{
					Text:   fmt.Sprintf("MCP: %s connected", r.Name),
					Active: true,
				})
			})
		}()
	}

	// Task 2: Main LLM Backend Discovery (concurrent)
	wg.Add(1)
	go func() {
		defer wg.Done()
		b := c.DiscoverBackend(context.Background())
		ctxSize := c.ContextSize()
		ctxText := ""
		if ctxSize > 0 {
			ctxText = fmt.Sprintf(" (%dk ctx)", ctxSize/1024)
		}
		sendMsg(tui.BootstrapStatusMsg{
			Text:        fmt.Sprintf("Backend: %s%s", b, ctxText),
			Active:      true,
			RefreshView: true,
		})

		if suppressThinkingWords {
			if c.IsLlamaCPP() {
				resolveCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
				defer cancel()
				resolved, err := client.ResolveThinkingBiases(resolveCtx, c.BaseURL(), c.APIKey(), c.HTTPClient())
				if err != nil {
					mu.Lock()
					logitBiasToast = &tui.ToastMsg{
						Text:    "Logit bias failed: tokenize error",
						Warning: true,
					}
					mu.Unlock()
				} else {
					c.SetLogitBias(client.MergeLogitBiases(resolved, explicitUserLogitBias))
					if subagentClient != c {
						subagentClient.SetLogitBias(client.MergeLogitBiases(resolved, explicitSubagentLogitBias))
					}
					mu.Lock()
					logitBiasToast = &tui.ToastMsg{
						Text: "Applied logit biases",
					}
					mu.Unlock()
				}
			} else {
				mu.Lock()
				logitBiasToast = &tui.ToastMsg{
					Text:    "Logit bias failed: not llama.cpp",
					Warning: true,
				}
				mu.Unlock()
			}
		} else if len(explicitUserLogitBias) > 0 || len(explicitSubagentLogitBias) > 0 {
			mu.Lock()
			logitBiasToast = &tui.ToastMsg{
				Text: "Applied logit biases",
			}
			mu.Unlock()
		}
	}()

	// Task 3: Subagent LLM Backend Discovery (if distinct client)
	if subagentClient != c {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_ = subagentClient.DiscoverBackend(context.Background())
		}()
	}

	// Wait for all background bootstrap tasks to finish
	wg.Wait()
	close(bootstrapReady)

	// Build final summary
	mu.Lock()
	totalMCP := connected + len(failed)
	var (
		parts []string
		warn  bool
	)
	if totalMCP > 0 {
		if len(failed) == 0 {
			unit := "server"
			if totalMCP != 1 {
				unit = "servers"
			}
			parts = append(parts, fmt.Sprintf("MCP: %d %s ready", connected, unit))
		} else {
			parts = append(parts, fmt.Sprintf("MCP: %d/%d (failed: %s)", connected, totalMCP, strings.Join(failed, ", ")))
			warn = true
		}
	}

	backendType := c.Backend()
	ctxSize := c.ContextSize()
	if backendType != "" && backendType != client.BackendUnknown {
		if ctxSize > 0 {
			parts = append(parts, fmt.Sprintf("Backend: %s (%dk)", backendType, ctxSize/1024))
		} else {
			parts = append(parts, fmt.Sprintf("Backend: %s", backendType))
		}
	}
	mu.Unlock()

	summary := "Ready"
	if len(parts) > 0 {
		summary = strings.Join(parts, " • ")
	}

	sendMsg(finalBootstrapStatus(summary, warn, configLoadWarning, logitBiasToast))
}

func finalBootstrapStatus(summary string, warn bool, configLoadWarning string, logitBiasToast *tui.ToastMsg) tui.BootstrapStatusMsg {
	nextToast := logitBiasToast
	if configLoadWarning != "" {
		nextToast = &tui.ToastMsg{
			Text:     configLoadWarning,
			Warning:  true,
			Duration: 10 * time.Second,
		}
		if logitBiasToast != nil {
			nextToast.Text += " • " + logitBiasToast.Text
		}
	}
	return tui.BootstrapStatusMsg{
		Text:        summary,
		Warning:     warn,
		Active:      false,
		RefreshView: true,
		NextToast:   nextToast,
	}
}
