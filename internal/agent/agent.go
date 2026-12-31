package agent

import (
	"encoding/json"
	"fmt"
	"late/internal/client"
	"late/internal/common"
	"late/internal/executor"
	"late/internal/orchestrator"
	"late/internal/session"
	"late/internal/subagent"
	"late/internal/tool"
	"late/internal/tui"
	"os"
	"strings"
)

// NewSubagentOrchestrator creates a new BaseOrchestrator for a built-in subagent.
// toolRegistry is the shared subagent tool registry the child inherits
// non-builtin tools (MCP, external, plugin, skill scripts) from.
func NewSubagentOrchestrator(
	c *client.Client,
	goal string,
	ctxFiles []string,
	agentType string,
	enabledTools map[string]bool,
	injectCWD bool,
	gemmaThinking bool,
	maxTurns int,
	parentSessionID string,
	saveSubagentHistory bool,
	parent common.Orchestrator,
	messenger tui.Messenger,
	toolRegistry *common.ToolRegistry,
) (common.Orchestrator, error) {
	return NewSubagentOrchestratorWithRegistry(
		c,
		goal,
		ctxFiles,
		agentType,
		enabledTools,
		injectCWD,
		gemmaThinking,
		maxTurns,
		parentSessionID,
		saveSubagentHistory,
		parent,
		messenger,
		nil,
		toolRegistry,
	)
}

// NewSubagentOrchestratorWithRegistry creates a new BaseOrchestrator for a subagent
// resolved from registry (defaulting to built-in specs when registry is nil).
// Non-builtin tools are inherited from toolRegistry, filtered by the spec.
func NewSubagentOrchestratorWithRegistry(
	c *client.Client,
	goal string,
	ctxFiles []string,
	agentType string,
	enabledTools map[string]bool,
	injectCWD bool,
	gemmaThinking bool,
	maxTurns int,
	parentSessionID string,
	saveSubagentHistory bool,
	parent common.Orchestrator,
	messenger tui.Messenger,
	registry *subagent.Registry,
	toolRegistry *common.ToolRegistry,
) (common.Orchestrator, error) {
	// 1. Resolve Subagent Spec
	if registry == nil {
		builtIns, err := subagent.BuiltInSpecs()
		if err != nil {
			return nil, fmt.Errorf("failed to load built-in subagents: %w", err)
		}
		registry = subagent.NewRegistry(builtIns, nil)
	}

	spec, ok := registry.Get(agentType)
	if !ok {
		return nil, fmt.Errorf("unknown agent type: %s", agentType)
	}
	if saveSubagentHistory && parentSessionID != "" {
		if _, err := session.SubagentHistoryDir(parentSessionID); err != nil {
			return nil, fmt.Errorf("failed to resolve subagent history path: %w", err)
		}
	}

	systemPrompt := spec.SystemPrompt

	if injectCWD {
		cwd, err := os.Getwd()
		if err == nil {
			systemPrompt = common.ReplacePlaceholders(systemPrompt, map[string]string{
				"${{CWD}}": cwd,
			})
		}
	}

	if gemmaThinking {
		systemPrompt = "<|think|>" + systemPrompt
	}

	// Mint the child ID up-front so it can be embedded in the subagent history
	// path. The parent must be a *BaseOrchestrator: its mutex-protected counter
	// is the only ID source that cannot collide under concurrent spawns.
	baseParent, ok := parent.(*orchestrator.BaseOrchestrator)
	if !ok {
		return nil, fmt.Errorf("subagent parent must be a *orchestrator.BaseOrchestrator")
	}
	id, err := baseParent.NextChildID(agentType)
	if err != nil {
		return nil, err
	}

	// 2. Setup Subagent Session (Isolated History; persisted only when opted in)
	var subagentHistoryPath string
	if saveSubagentHistory && parentSessionID != "" {
		path, err := session.SubagentHistoryPath(parentSessionID, id)
		if err != nil {
			return nil, fmt.Errorf("failed to resolve subagent history path: %w", err)
		}
		subagentHistoryPath = path
	}
	// Register strictly capability-scoped built-in tools (global cap AND spec allowlist)
	builtinNames := []string{"read_file", "write_file", "target_edit", "bash", "search_content", "find_files"}
	subagentBuiltins := make(map[string]bool, len(builtinNames))
	builtinSet := make(map[string]bool, len(builtinNames))
	for _, name := range builtinNames {
		builtinSet[name] = true
		globallyEnabled := enabledTools[name]
		if (name == "search_content" || name == "find_files") && enabledTools["search_tool"] {
			globallyEnabled = true
		}
		if globallyEnabled && spec.AllowsTool(name, "builtin") {
			subagentBuiltins[name] = true
		}
	}

	// Collect allowed non-builtin tools before creating the session so large
	// inherited MCP tool sets can be deferred and indexed in the system prompt.
	var allowedMCP []common.Tool
	var otherInherited []common.Tool
	if toolRegistry != nil {
		for _, t := range toolRegistry.All() {
			name := t.Name()
			if subagent.IsHardBlockedTool(name) {
				continue
			}
			if builtinSet[name] || name == "activate_skill" || name == "skill_read_reference" {
				continue
			}
			origin := ""
			if o, ok := t.(common.ToolOrigin); ok {
				origin = o.ToolSource()
			}
			if spec.AllowsTool(name, origin) {
				if origin == "mcp" {
					allowedMCP = append(allowedMCP, t)
				} else {
					otherInherited = append(otherInherited, t)
				}
			}
		}
	}
	directMCP, deferredMCP, deferredPrompt := tool.PartitionMCPTools(allowedMCP)

	sess := session.NewSubagentSession(c, subagentHistoryPath, []client.ChatMessage{}, systemPrompt)
	// A subagent session whose history is not persisted (the default,
	// --save-subagent-histories off) has no history path, so its images directory
	// cannot be derived from one and is pinned here instead. It lives under the
	// parent session's folder, so session.RemoveSessionFolder removes it together
	// with the rest of the parent. Best-effort: an unresolvable directory leaves
	// the subagent without image storage, which the executor reports as a note.
	if subagentHistoryPath == "" && parentSessionID != "" {
		if dir, err := session.SubagentImageDir(parentSessionID, id); err == nil {
			sess.SetImageDir(dir)
		}
	}
	sess.SetDeferredMCPPrompt(deferredPrompt)

	role := spec.Name
	if role == "" {
		role = agentType
	}
	// Subagents inherit read_file, so they must advertise image reading too when
	// their own client reports vision. The SupportsVision method value reads the
	// client at call time, so a swapped subagent client is honoured.
	executor.RegisterBuiltinTools(sess.Registry, subagentBuiltins, common.Capabilities{Vision: sess.SupportsVision}, formatRoleName(role))

	// Register skills only when permitted by the subagent spec and not globally disabled
	allowActivate := spec.AllowsTool("activate_skill", "skill")
	if v, set := enabledTools["activate_skill"]; set && !v {
		allowActivate = false
	}
	allowReadRef := spec.AllowsTool("skill_read_reference", "skill")
	if v, set := enabledTools["skill_read_reference"]; set && !v {
		allowReadRef = false
	}
	if allowActivate || allowReadRef {
		executor.RegisterSkillTools(sess.Registry)
		if !allowActivate {
			sess.Registry.Unregister("activate_skill")
		}
		if !allowReadRef {
			sess.Registry.Unregister("skill_read_reference")
		}
	}

	for _, t := range otherInherited {
		sess.Registry.Register(t)
	}
	for _, t := range directMCP {
		sess.Registry.Register(t)
	}
	if len(deferredMCP) > 0 {
		sess.Registry.Register(tool.NewMCPSearchTool(deferredMCP))
		sess.Registry.Register(tool.NewMCPCallTool(deferredMCP))
	}

	// 3. Construct Initial Context
	initialMsg := fmt.Sprintf("Goal: %s", goal)
	if len(ctxFiles) > 0 {
		initialMsg += "\n\nContext Files:\n"
		for _, f := range ctxFiles {
			content, err := os.ReadFile(f)
			if err == nil {
				initialMsg += fmt.Sprintf("- %s:\n```\n%s\n```\n", f, string(content))
			}
		}
	}
	initialMsg = strings.TrimRight(initialMsg, "\r\n")

	if err := sess.AddUserMessage(initialMsg); err != nil {
		return nil, fmt.Errorf("failed to add initial message: %w", err)
	}

	mws := parent.Middlewares()

	if messenger != nil {
		mws = []common.ToolMiddleware{
			tui.TUIConfirmMiddleware(messenger, sess.Registry),
		}
	}

	child := orchestrator.NewBaseOrchestrator(id, sess, mws, maxTurns)
	child.SetContext(parent.Context())

	if p, ok := parent.(*orchestrator.BaseOrchestrator); ok {
		p.AddChild(child)
	}

	return child, nil
}

func FormatToolConfirmPrompt(tc client.ToolCall) string {
	if targetName, targetArgs, wrapped := tool.UnwrapMCPCall(nil, tc.Function.Name, tc.Function.Arguments); wrapped {
		tc.Function.Name = targetName
		tc.Function.Arguments = string(targetArgs)
	}
	var jsonObj map[string]interface{}
	args := tc.Function.Arguments
	if err := json.Unmarshal([]byte(args), &jsonObj); err == nil {
		pretty, _ := json.MarshalIndent(jsonObj, "", "  ")
		args = string(pretty)
	}
	return fmt.Sprintf("Execute **%s**:\n\n```json\n%s\n```", tc.Function.Name, args)
}

func formatRoleName(name string) string {
	name = strings.TrimSpace(name)
	if name == "" {
		return ""
	}
	b := name[0]
	if b >= 'a' && b <= 'z' {
		return string(b-'a'+'A') + name[1:]
	}
	return name
}
