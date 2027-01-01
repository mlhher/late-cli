package tool

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"sync/atomic"

	"late/internal/common"
)

const (
	// DeferMCPAuto defers MCP servers whose tool count or schema size exceed
	// the direct budgets below, while keeping small servers directly callable.
	DeferMCPAuto = "auto"
	// DeferMCPAlways defers every MCP tool behind mcp_search + mcp_call.
	DeferMCPAlways = "always"
	// DeferMCPOff disables deferral and registers every MCP tool directly.
	DeferMCPOff = "off"

	// Thresholds used by DeferMCPAuto so large MCP servers do not bloat every
	// turn's prompt and KV cache with tens of thousands of schema tokens.
	maxDirectMCPServerTools = 8
	maxDirectMCPServerBytes = 8192
	maxDirectMCPTotalTools  = 12
	maxDirectMCPTotalBytes  = 16384

	maxMCPSearchFullResults = 5
	maxMCPSearchListResults = 25
	maxMCPSearchExactTools  = 10
)

var defaultDeferMCPMode atomic.Value

func init() {
	defaultDeferMCPMode.Store(DeferMCPAuto)
}

// NormalizeDeferMCPMode normalizes a defer-mcp-tools setting into one of
// DeferMCPAuto, DeferMCPAlways, or DeferMCPOff. Empty/unknown values default
// to DeferMCPAuto.
func NormalizeDeferMCPMode(mode string) string {
	switch strings.ToLower(strings.TrimSpace(mode)) {
	case DeferMCPAlways, "on", "true":
		return DeferMCPAlways
	case DeferMCPOff, "never", "false":
		return DeferMCPOff
	default:
		return DeferMCPAuto
	}
}

// SetDefaultDeferMCPMode sets the process-wide default deferral mode used by
// PartitionMCPTools (configured once at startup from CLI flag / env / config).
func SetDefaultDeferMCPMode(mode string) {
	defaultDeferMCPMode.Store(NormalizeDeferMCPMode(mode))
}

// DefaultDeferMCPMode returns the current process-wide deferral mode.
func DefaultDeferMCPMode() string {
	if v, ok := defaultDeferMCPMode.Load().(string); ok && v != "" {
		return v
	}
	return DeferMCPAuto
}

type mcpServerNamer interface {
	ServerName() string
}

type mcpBareNamer interface {
	BareName() string
}

func mcpToolServer(t common.Tool) string {
	if namer, ok := t.(mcpServerNamer); ok {
		if s := strings.TrimSpace(namer.ServerName()); s != "" {
			return s
		}
	}
	if server, _, ok := strings.Cut(t.Name(), "__"); ok && server != "" {
		return server
	}
	return "mcp"
}

func mcpToolBareName(t common.Tool) string {
	if namer, ok := t.(mcpBareNamer); ok {
		if b := strings.TrimSpace(namer.BareName()); b != "" {
			return b
		}
	}
	if _, bare, ok := strings.Cut(t.Name(), "__"); ok && bare != "" {
		return bare
	}
	return t.Name()
}

func mcpToolSchemaBytes(t common.Tool) int {
	return len(t.Name()) + len(t.Description()) + len(t.Parameters())
}

// PartitionMCPTools splits MCP tools using DefaultDeferMCPMode().
func PartitionMCPTools(tools []common.Tool) (direct []common.Tool, deferred []common.Tool, promptSection string) {
	return PartitionMCPToolsWithMode(tools, DefaultDeferMCPMode())
}

// PartitionMCPToolsWithMode splits MCP tools into directly registered tools
// and deferred tools (accessed via mcp_search + mcp_call).
// Returns deterministic sorted slices and a compact system-prompt index when
// deferred is non-empty.
func PartitionMCPToolsWithMode(tools []common.Tool, mode string) (direct []common.Tool, deferred []common.Tool, promptSection string) {
	if len(tools) == 0 {
		return nil, nil, ""
	}
	mode = NormalizeDeferMCPMode(mode)

	type serverGroup struct {
		name  string
		tools []common.Tool
		bytes int
	}

	byServer := make(map[string]*serverGroup)
	for _, t := range tools {
		srv := mcpToolServer(t)
		g := byServer[srv]
		if g == nil {
			g = &serverGroup{name: srv}
			byServer[srv] = g
		}
		g.tools = append(g.tools, t)
		g.bytes += mcpToolSchemaBytes(t)
	}

	groups := make([]*serverGroup, 0, len(byServer))
	for _, g := range byServer {
		sort.Slice(g.tools, func(i, j int) bool {
			return g.tools[i].Name() < g.tools[j].Name()
		})
		groups = append(groups, g)
	}
	sort.Slice(groups, func(i, j int) bool {
		return groups[i].name < groups[j].name
	})

	if mode == DeferMCPOff {
		for _, g := range groups {
			direct = append(direct, g.tools...)
		}
		return direct, nil, ""
	}

	var directGroups []*serverGroup
	var deferredGroups []*serverGroup
	directToolsCount := 0
	directBytesCount := 0

	for _, g := range groups {
		if mode == DeferMCPAlways || len(g.tools) > maxDirectMCPServerTools || g.bytes > maxDirectMCPServerBytes {
			deferredGroups = append(deferredGroups, g)
		} else {
			directGroups = append(directGroups, g)
			directToolsCount += len(g.tools)
			directBytesCount += g.bytes
		}
	}

	// If combined small servers still exceed total direct budget, defer the largest ones first.
	for (directToolsCount > maxDirectMCPTotalTools || directBytesCount > maxDirectMCPTotalBytes) && len(directGroups) > 0 {
		maxIdx := 0
		for i := 1; i < len(directGroups); i++ {
			if directGroups[i].bytes > directGroups[maxIdx].bytes ||
				(directGroups[i].bytes == directGroups[maxIdx].bytes && directGroups[i].name > directGroups[maxIdx].name) {
				maxIdx = i
			}
		}
		g := directGroups[maxIdx]
		directGroups = append(directGroups[:maxIdx], directGroups[maxIdx+1:]...)
		directToolsCount -= len(g.tools)
		directBytesCount -= g.bytes
		deferredGroups = append(deferredGroups, g)
	}

	sort.Slice(directGroups, func(i, j int) bool { return directGroups[i].name < directGroups[j].name })
	sort.Slice(deferredGroups, func(i, j int) bool { return deferredGroups[i].name < deferredGroups[j].name })

	for _, g := range directGroups {
		direct = append(direct, g.tools...)
	}
	for _, g := range deferredGroups {
		deferred = append(deferred, g.tools...)
	}

	if len(deferred) == 0 {
		return direct, nil, ""
	}

	var b strings.Builder
	b.WriteString("## Deferred MCP Tools\n")
	b.WriteString("The MCP tools below are connected but deferred to keep prompt size small.\n")
	b.WriteString("Workflow: call `mcp_search` (with `tools: [\"<exact_name>\"]`, `server`, or `query`) to read parameter schemas, then call `mcp_call` with `name` and `arguments`.\n\n")
	for _, g := range deferredGroups {
		names := make([]string, len(g.tools))
		for i, t := range g.tools {
			names[i] = t.Name()
		}
		fmt.Fprintf(&b, "- **%s** (%d): %s\n", g.name, len(g.tools), strings.Join(names, ", "))
	}

	return direct, deferred, strings.TrimRight(b.String(), "\n")
}

// MCPSearchTool discovers deferred MCP tools and returns their parameter schemas on demand.
type MCPSearchTool struct {
	tools  []common.Tool
	byName map[string]common.Tool
	byBare map[string][]common.Tool
}

func NewMCPSearchTool(deferred []common.Tool) *MCPSearchTool {
	sorted := make([]common.Tool, len(deferred))
	copy(sorted, deferred)
	sort.Slice(sorted, func(i, j int) bool { return sorted[i].Name() < sorted[j].Name() })
	byName := make(map[string]common.Tool, len(sorted))
	byBare := make(map[string][]common.Tool, len(sorted))
	for _, t := range sorted {
		byName[t.Name()] = t
		bare := mcpToolBareName(t)
		byBare[bare] = append(byBare[bare], t)
	}
	return &MCPSearchTool{tools: sorted, byName: byName, byBare: byBare}
}

func (t *MCPSearchTool) Name() string { return "mcp_search" }

func (t *MCPSearchTool) Description() string {
	return "Search deferred MCP tools or fetch full JSON parameter schemas for specific deferred MCP tools before invoking them via mcp_call."
}

func (t *MCPSearchTool) Parameters() json.RawMessage {
	return json.RawMessage(`{
  "type": "object",
  "properties": {
    "tools": {
      "type": "array",
      "items": {"type": "string"},
      "description": "Exact deferred MCP tool names (e.g. apple-notes__list_notes) to return full schemas for."
    },
    "server": {
      "type": "string",
      "description": "Filter by MCP server name (e.g. apple-notes, grafana, outline)."
    },
    "query": {
      "type": "string",
      "description": "Keywords to match tool names and descriptions (space-separated)."
    }
  }
}`)
}

func (t *MCPSearchTool) RequiresConfirmation(args json.RawMessage) bool { return false }

func (t *MCPSearchTool) CallString(args json.RawMessage) string {
	var p struct {
		Tools  []string `json:"tools"`
		Server string   `json:"server"`
		Query  string   `json:"query"`
	}
	if json.Unmarshal(args, &p) == nil {
		if len(p.Tools) > 0 {
			return fmt.Sprintf("Inspecting MCP schemas (%s)...", strings.Join(p.Tools, ", "))
		}
		if p.Server != "" && p.Query != "" {
			return fmt.Sprintf("Searching MCP tools (%s: %s)...", p.Server, p.Query)
		}
		if p.Server != "" {
			return fmt.Sprintf("Listing MCP tools for %s...", p.Server)
		}
		if p.Query != "" {
			return fmt.Sprintf("Searching MCP tools (%s)...", p.Query)
		}
	}
	return "Searching deferred MCP tools..."
}

func (t *MCPSearchTool) Execute(ctx context.Context, args json.RawMessage) (string, error) {
	var p struct {
		Tools  []string `json:"tools"`
		Server string   `json:"server"`
		Query  string   `json:"query"`
	}
	if len(args) > 0 {
		if err := json.Unmarshal(args, &p); err != nil {
			return "", fmt.Errorf("invalid arguments: %w", err)
		}
	}

	if len(p.Tools) > 0 {
		var b strings.Builder
		limit := len(p.Tools)
		if limit > maxMCPSearchExactTools {
			limit = maxMCPSearchExactTools
		}
		for i := 0; i < limit; i++ {
			req := strings.TrimSpace(p.Tools[i])
			target, err := resolveDeferredTool(req, t.byName, t.byBare)
			if err != nil {
				fmt.Fprintf(&b, "### %s\nError: %v\n\n", req, err)
				continue
			}
			writeFullToolSchema(&b, target)
		}
		if len(p.Tools) > limit {
			fmt.Fprintf(&b, "(Truncated to first %d tools.)\n", limit)
		}
		return strings.TrimSpace(b.String()), nil
	}

	srvFilter := strings.ToLower(strings.TrimSpace(p.Server))
	tokens := strings.Fields(strings.ToLower(strings.TrimSpace(p.Query)))

	type match struct {
		tool  common.Tool
		score int
	}
	var matches []match
	for _, cand := range t.tools {
		srv := strings.ToLower(mcpToolServer(cand))
		if srvFilter != "" && srv != srvFilter && !strings.Contains(srv, srvFilter) {
			continue
		}
		if len(tokens) == 0 {
			matches = append(matches, match{tool: cand, score: 1})
			continue
		}
		nameLower := strings.ToLower(cand.Name())
		descLower := strings.ToLower(cand.Description())
		score := 0
		ok := true
		for _, tok := range tokens {
			if strings.Contains(nameLower, tok) {
				score += 3
			} else if strings.Contains(descLower, tok) {
				score += 1
			} else {
				ok = false
				break
			}
		}
		if ok {
			matches = append(matches, match{tool: cand, score: score})
		}
	}

	if len(matches) == 0 {
		return "No deferred MCP tools matched. Try a broader query or omit filters to list servers.", nil
	}

	sort.Slice(matches, func(i, j int) bool {
		if matches[i].score != matches[j].score {
			return matches[i].score > matches[j].score
		}
		return matches[i].tool.Name() < matches[j].tool.Name()
	})

	var b strings.Builder
	if len(matches) <= maxMCPSearchFullResults {
		for _, m := range matches {
			writeFullToolSchema(&b, m.tool)
		}
		return strings.TrimSpace(b.String()), nil
	}

	limit := len(matches)
	if limit > maxMCPSearchListResults {
		limit = maxMCPSearchListResults
	}
	fmt.Fprintf(&b, "Found %d matching deferred MCP tools (showing %d). Call mcp_search with tools: [\"<name>\"] for full parameter schemas:\n\n", len(matches), limit)
	for i := 0; i < limit; i++ {
		m := matches[i].tool
		fmt.Fprintf(&b, "- %s: %s\n", m.Name(), oneLineDesc(m.Description(), 140))
	}
	return strings.TrimSpace(b.String()), nil
}

func writeFullToolSchema(b *strings.Builder, t common.Tool) {
	fmt.Fprintf(b, "### %s\n", t.Name())
	if desc := strings.TrimSpace(t.Description()); desc != "" {
		fmt.Fprintf(b, "%s\n", desc)
	}
	params := strings.TrimSpace(string(t.Parameters()))
	if params == "" || params == "null" {
		params = "{}"
	}
	fmt.Fprintf(b, "Parameters JSON schema:\n%s\n\n", params)
}

func oneLineDesc(s string, maxLen int) string {
	s = strings.Join(strings.Fields(s), " ")
	if len(s) <= maxLen {
		return s
	}
	return s[:maxLen-3] + "..."
}

func resolveDeferredTool(name string, byName map[string]common.Tool, byBare map[string][]common.Tool) (common.Tool, error) {
	if target, ok := byName[name]; ok {
		return target, nil
	}
	sanitized := common.SanitizeToolName(name)
	if target, ok := byName[sanitized]; ok {
		return target, nil
	}
	if matches := byBare[name]; len(matches) == 1 {
		return matches[0], nil
	} else if len(matches) > 1 {
		names := make([]string, len(matches))
		for i, m := range matches {
			names[i] = m.Name()
		}
		return nil, fmt.Errorf("ambiguous bare tool name %q; specify one of: %s", name, strings.Join(names, ", "))
	}
	return nil, fmt.Errorf("unknown deferred MCP tool %q (use mcp_search to find the exact name)", name)
}

// MCPCallTool invokes a deferred MCP tool by name with its JSON arguments.
type MCPCallTool struct {
	byName map[string]common.Tool
	byBare map[string][]common.Tool
}

func NewMCPCallTool(deferred []common.Tool) *MCPCallTool {
	byName := make(map[string]common.Tool, len(deferred))
	byBare := make(map[string][]common.Tool, len(deferred))
	for _, t := range deferred {
		byName[t.Name()] = t
		bare := mcpToolBareName(t)
		byBare[bare] = append(byBare[bare], t)
	}
	return &MCPCallTool{byName: byName, byBare: byBare}
}

func (t *MCPCallTool) Name() string { return "mcp_call" }

func (t *MCPCallTool) Description() string {
	return "Call a deferred MCP tool by exact name. First inspect its parameter schema with mcp_search unless already known."
}

func (t *MCPCallTool) Parameters() json.RawMessage {
	return json.RawMessage(`{
  "type": "object",
  "properties": {
    "name": {
      "type": "string",
      "description": "Exact namespaced deferred MCP tool name (e.g. apple-notes__list_notes)."
    },
    "arguments": {
      "type": "object",
      "description": "Arguments object matching the tool's parameter schema."
    }
  },
  "required": ["name"]
}`)
}

func (t *MCPCallTool) RequiresConfirmation(args json.RawMessage) bool { return true }

// MCPCallTargetName extracts the target MCP tool name from mcp_call arguments.
func MCPCallTargetName(args json.RawMessage) string {
	var p struct {
		Name string `json:"name"`
	}
	if json.Unmarshal(args, &p) == nil {
		return strings.TrimSpace(p.Name)
	}
	return ""
}

// ApprovalKeyForTool returns the allowlist key used for confirmation persistence.
// For mcp_call, this resolves to the target deferred MCP tool's canonical name so
// approving one deferred MCP tool never implicitly approves all others.
func ApprovalKeyForTool(t common.Tool, fallbackName string, args json.RawMessage) string {
	if callTool, ok := t.(*MCPCallTool); ok {
		if targetName := MCPCallTargetName(args); targetName != "" {
			if target, err := resolveDeferredTool(targetName, callTool.byName, callTool.byBare); err == nil {
				return target.Name()
			}
		}
	}
	return fallbackName
}

// parseMCPCallArgs decodes the mcp_call argument envelope shared by the direct
// and unwrapped forms: a tool name, and the inner arguments defaulted to "{}".
// It performs no validation of the name itself; callers decide how an empty
// name or a decode failure is reported.
func parseMCPCallArgs(args json.RawMessage) (name string, inner json.RawMessage, err error) {
	var p struct {
		Name      string          `json:"name"`
		Arguments json.RawMessage `json:"arguments"`
	}
	if err := json.Unmarshal(args, &p); err != nil {
		return "", nil, err
	}
	inner = p.Arguments
	if len(inner) == 0 || string(inner) == "null" {
		inner = json.RawMessage(`{}`)
	}
	return strings.TrimSpace(p.Name), inner, nil
}

// UnwrapMCPCall inspects a tool invocation and, when it calls mcp_call with a
// non-empty target name, returns the canonical target MCP tool name (resolved
// via reg when available, like ApprovalKeyForTool), the inner JSON arguments
// (defaulting to "{}"), and wrapped=true. Non-mcp_call or malformed payloads
// return the original name and arguments with wrapped=false.
func UnwrapMCPCall(reg *common.ToolRegistry, name, rawArgs string) (targetName string, targetArgs json.RawMessage, wrapped bool) {
	if name != "mcp_call" {
		return name, json.RawMessage(rawArgs), false
	}
	target, inner, err := parseMCPCallArgs(json.RawMessage(rawArgs))
	if err != nil {
		return name, json.RawMessage(rawArgs), false
	}
	if target == "" {
		return name, json.RawMessage(rawArgs), false
	}
	if reg != nil {
		if callTool, ok := reg.Get("mcp_call").(*MCPCallTool); ok {
			if resolved, err := resolveDeferredTool(target, callTool.byName, callTool.byBare); err == nil {
				target = resolved.Name()
			}
		}
	}
	return target, inner, true
}

// RewrapMCPCallArguments rebuilds an mcp_call JSON payload with the given
// target tool name and updated inner arguments JSON.
func RewrapMCPCallArguments(targetName string, updatedArgs json.RawMessage) (string, error) {
	b, err := json.Marshal(struct {
		Name      string          `json:"name"`
		Arguments json.RawMessage `json:"arguments"`
	}{
		Name:      targetName,
		Arguments: updatedArgs,
	})
	if err != nil {
		return "", err
	}
	return string(b), nil
}

func (t *MCPCallTool) CallString(args json.RawMessage) string {
	if name := MCPCallTargetName(args); name != "" {
		return fmt.Sprintf("Calling MCP tool '%s'...", name)
	}
	return "Calling deferred MCP tool..."
}

var (
	// The compiler already guarantees common.Tool at the registration site;
	// losing this one would silently stop images flowing through mcp_call.
	_ common.ImageTool = (*MCPCallTool)(nil)
)

// resolveCall parses the mcp_call arguments and resolves the target tool.
// Both Execute and ExecuteWithImages go through it so the two paths parse
// identically.
func (t *MCPCallTool) resolveCall(args json.RawMessage) (common.Tool, json.RawMessage, error) {
	name, rawArgs, err := parseMCPCallArgs(args)
	if err != nil {
		return nil, nil, fmt.Errorf("invalid arguments: %w", err)
	}
	if name == "" {
		return nil, nil, fmt.Errorf("name is required")
	}
	target, err := resolveDeferredTool(name, t.byName, t.byBare)
	if err != nil {
		return nil, nil, err
	}
	return target, rawArgs, nil
}

// Execute runs the deferred MCP tool named in args.
func (t *MCPCallTool) Execute(ctx context.Context, args json.RawMessage) (string, error) {
	out, err := t.ExecuteWithImages(ctx, args)
	return out.Text, err
}

// ExecuteWithImages resolves the deferred tool and forwards the call, keeping
// any images it returned. A deferred MCP tool is still an MCP tool: a
// screenshot taken through mcp_call has to reach the model exactly as it would
// when the server's tools are registered directly. Without this, a server
// large enough to be deferred (Playwright exposes ~50 tools) could never
// deliver an image at all.
func (t *MCPCallTool) ExecuteWithImages(ctx context.Context, args json.RawMessage) (common.ToolOutput, error) {
	target, rawArgs, err := t.resolveCall(args)
	if err != nil {
		return common.ToolOutput{}, err
	}
	if it, ok := target.(common.ImageTool); ok {
		return it.ExecuteWithImages(ctx, rawArgs)
	}
	text, err := target.Execute(ctx, rawArgs)
	if err != nil {
		return common.ToolOutput{}, err
	}
	return common.ToolOutput{Text: text}, nil
}
