package subagent

import (
	"bufio"
	"fmt"
	"regexp"
	"strings"

	"gopkg.in/yaml.v3"
)

// SourceKind identifies where a subagent definition originated.
type SourceKind string

const (
	SourceBuiltIn SourceKind = "built-in"
	SourcePlugin  SourceKind = "plugin"
	SourceUser    SourceKind = "user"
	SourceProject SourceKind = "project"
)

// DefaultSafeTools is applied when a subagent omits the tools field.
var DefaultSafeTools = []string{
	"read_file",
	"search_content",
	"find_files",
	"skills",
}

// HardBlockedTools cannot be granted to any subagent, regardless of tools config.
var HardBlockedTools = map[string]bool{
	"spawn_subagent":            true,
	"spawn_subagents":           true,
	"batch_spawn_subagents":     true,
	"write_implementation_plan": true,
	"create_todos":              true,
	"list_todos":                true,
	"finish_todo":               true,
}

// KnownBuiltinTools lists recognized built-in tool names and shorthands.
var KnownBuiltinTools = map[string]bool{
	"read_file":            true,
	"write_file":           true,
	"target_edit":          true,
	"bash":                 true,
	"search_content":       true,
	"find_files":           true,
	"search_tool":          true,
	"skills":               true,
	"activate_skill":       true,
	"skill_read_reference": true,
}

// ReservedNames cannot be used as custom subagent names.
var ReservedNames = map[string]bool{
	"orchestrator": true,
	"main":         true,
	"subagent":     true,
	"default":      true,
}

var namePattern = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,47}$`)

var validOriginPrefixes = map[string]bool{
	"builtin":  true,
	"mcp":      true,
	"plugin":   true,
	"external": true,
	"skill":    true,
}

// Spec describes a loaded subagent definition.
type Spec struct {
	Name            string
	Description     string
	Tools           []string // nil when omitted (use DefaultSafeTools); non-nil empty when tools: []
	ToolsSpecified  bool
	DisallowedTools []string
	Async           bool
	MaxTurns        int
	Model           string
	Disabled        bool
	SystemPrompt    string
	Source          SourceKind
	SourceName      string
	SourcePath      string
	BuiltIn         bool
}

// LoadWarning records a non-fatal issue encountered while discovering or validating subagents.
type LoadWarning struct {
	Path     string
	Subagent string
	Message  string
	IsError  bool
}

type frontmatter struct {
	Name            string    `yaml:"name"`
	Description     string    `yaml:"description"`
	Tools           *[]string `yaml:"tools"`
	AllowedTools    *[]string `yaml:"allowed_tools"`
	DisallowedTools []string  `yaml:"disallowed_tools"`
	Async           *bool     `yaml:"async"`
	MaxTurns        int       `yaml:"max_turns"`
	Model           string    `yaml:"model"`
	Disabled        bool      `yaml:"disabled"`
}

// ValidateName enforces cross-platform filesystem safety, model-routing key sanity,
// and compatibility with TUI "<type>-subagent-<seq>" child ID parsing.
func ValidateName(name string) error {
	if name == "" {
		return fmt.Errorf("subagent name is required")
	}
	if !namePattern.MatchString(name) {
		return fmt.Errorf("subagent name %q must match ^[a-z0-9][a-z0-9_-]{0,47}$", name)
	}
	if ReservedNames[name] {
		return fmt.Errorf("subagent name %q is reserved", name)
	}
	if strings.Contains(name, "-subagent-") {
		return fmt.Errorf("subagent name %q cannot contain \"-subagent-\"", name)
	}
	return nil
}

// IsHardBlockedTool reports whether toolName is permanently withheld from subagents.
func IsHardBlockedTool(toolName string) bool {
	return HardBlockedTools[toolName]
}

// ParseMarkdown parses a Markdown subagent definition with YAML frontmatter.
// fallbackName is used when frontmatter omits `name`.
func ParseMarkdown(data []byte, fallbackName string) (*Spec, error) {
	rawFM, body, err := splitFrontmatter(string(data))
	if err != nil {
		return nil, err
	}

	var fm frontmatter
	if err := yaml.Unmarshal([]byte(rawFM), &fm); err != nil {
		return nil, fmt.Errorf("failed to unmarshal YAML frontmatter: %w", err)
	}

	if fm.Tools != nil && fm.AllowedTools != nil {
		return nil, fmt.Errorf("cannot specify both 'tools' and 'allowed_tools' in frontmatter")
	}

	if fm.MaxTurns < 0 {
		return nil, fmt.Errorf("max_turns cannot be negative (%d)", fm.MaxTurns)
	}

	name := strings.TrimSpace(fm.Name)
	if name == "" {
		name = strings.TrimSpace(fallbackName)
	}
	if err := ValidateName(name); err != nil {
		return nil, err
	}

	description := strings.TrimSpace(fm.Description)
	if !fm.Disabled {
		if description == "" {
			return nil, fmt.Errorf("subagent %q is missing 'description' field", name)
		}
		if body == "" {
			return nil, fmt.Errorf("subagent %q has an empty system prompt body", name)
		}
	}

	async := true
	if fm.Async != nil {
		async = *fm.Async
	}

	var tools []string
	toolsSpecified := false
	if fm.Tools != nil {
		toolsSpecified = true
		tools = cleanToolList(*fm.Tools)
	} else if fm.AllowedTools != nil {
		toolsSpecified = true
		tools = cleanToolList(*fm.AllowedTools)
	}

	return &Spec{
		Name:            name,
		Description:     description,
		Tools:           tools,
		ToolsSpecified:  toolsSpecified,
		DisallowedTools: cleanToolList(fm.DisallowedTools),
		Async:           async,
		MaxTurns:        fm.MaxTurns,
		Model:           strings.TrimSpace(fm.Model),
		Disabled:        fm.Disabled,
		SystemPrompt:    body,
	}, nil
}

func cleanToolList(in []string) []string {
	out := make([]string, 0, len(in))
	for _, item := range in {
		trimmed := strings.TrimSpace(item)
		if trimmed != "" {
			out = append(out, trimmed)
		}
	}
	return out
}

func splitFrontmatter(content string) (string, string, error) {
	scanner := bufio.NewScanner(strings.NewReader(content))
	// Allow long lines in prompts without tripping the 64KB default token limit.
	scanner.Buffer(make([]byte, 0, 64*1024), 4*1024*1024)

	var fm strings.Builder
	var body strings.Builder
	var inFrontmatter bool
	var found bool
	var complete bool

	lineNum := 0
	for scanner.Scan() {
		line := strings.TrimSuffix(scanner.Text(), "\r")
		lineNum++

		if lineNum == 1 && line == "---" {
			inFrontmatter = true
			found = true
			continue
		}
		if inFrontmatter && line == "---" {
			inFrontmatter = false
			complete = true
			continue
		}
		if inFrontmatter {
			fm.WriteString(line)
			fm.WriteByte('\n')
		} else {
			body.WriteString(line)
			body.WriteByte('\n')
		}
	}
	if err := scanner.Err(); err != nil {
		return "", "", fmt.Errorf("failed to read subagent markdown: %w", err)
	}

	if !found || !complete {
		return "", "", fmt.Errorf("subagent file must have YAML frontmatter enclosed in '---'")
	}

	const maxFrontmatterSize = 1 << 20 // 1 MB
	if fm.Len() > maxFrontmatterSize {
		return "", "", fmt.Errorf("YAML frontmatter exceeds maximum size of %d bytes", maxFrontmatterSize)
	}

	return fm.String(), strings.TrimSpace(body.String()), nil
}

// EffectiveTools returns the allowlist patterns applied to this subagent.
// When tools was omitted, DefaultSafeTools is used.
func (s Spec) EffectiveTools() []string {
	if !s.ToolsSpecified {
		out := make([]string, len(DefaultSafeTools))
		copy(out, DefaultSafeTools)
		return out
	}
	out := make([]string, len(s.Tools))
	copy(out, s.Tools)
	return out
}

// AllowsTool evaluates whether toolName with optional origin ("builtin", "mcp",
// "plugin", "external", "skill") is permitted by this spec.
func (s Spec) AllowsTool(toolName, origin string) bool {
	if IsHardBlockedTool(toolName) {
		return false
	}

	allowed := false
	for _, pattern := range s.EffectiveTools() {
		if matchToolPattern(pattern, toolName, origin) {
			allowed = true
			break
		}
	}
	if !allowed {
		return false
	}

	for _, pattern := range s.DisallowedTools {
		if matchToolPattern(pattern, toolName, origin) {
			return false
		}
	}
	return true
}

func matchToolPattern(pattern, toolName, origin string) bool {
	pattern = strings.TrimSpace(pattern)
	if pattern == "" || toolName == "" {
		return false
	}
	if pattern == "*" || pattern == toolName {
		return true
	}
	if pattern == "search_tool" && (toolName == "search_content" || toolName == "find_files") {
		return true
	}
	if (pattern == "skills" || pattern == "skill:*") &&
		(origin == "skill" || toolName == "activate_skill" || toolName == "skill_read_reference") {
		return true
	}
	if prefix, glob, ok := strings.Cut(pattern, ":"); ok && validOriginPrefixes[prefix] {
		return origin == prefix && wildcardMatch(glob, toolName)
	}
	if strings.ContainsAny(pattern, "*?") {
		return wildcardMatch(pattern, toolName)
	}
	return false
}

// wildcardMatch matches '*' (any sequence) and '?' (any single byte) against s.
func wildcardMatch(pattern, s string) bool {
	pi, si := 0, 0
	starIdx, matchIdx := -1, 0

	for si < len(s) {
		switch {
		case pi < len(pattern) && (pattern[pi] == '?' || pattern[pi] == s[si]):
			pi++
			si++
		case pi < len(pattern) && pattern[pi] == '*':
			starIdx = pi
			matchIdx = si
			pi++
		case starIdx != -1:
			pi = starIdx + 1
			matchIdx++
			si = matchIdx
		default:
			return false
		}
	}
	for pi < len(pattern) && pattern[pi] == '*' {
		pi++
	}
	return pi == len(pattern)
}

// ValidateToolSpecs checks a spec's tools and disallowed_tools for common authoring mistakes.
func ValidateToolSpecs(s Spec, knownTools map[string]bool) []LoadWarning {
	var warnings []LoadWarning

	if s.ToolsSpecified {
		for _, entry := range s.Tools {
			if IsHardBlockedTool(entry) {
				warnings = append(warnings, LoadWarning{
					Path:     s.SourcePath,
					Subagent: s.Name,
					Message:  fmt.Sprintf("subagent %q lists restricted tool %q in tools; it is always withheld from subagents", s.Name, entry),
				})
				continue
			}
			if w, ok := validatePatternEntry(s, entry, "tools", knownTools); ok {
				warnings = append(warnings, w)
			}
		}
	}

	for _, entry := range s.DisallowedTools {
		if w, ok := validatePatternEntry(s, entry, "disallowed_tools", knownTools); ok {
			warnings = append(warnings, w)
		}
	}

	return warnings
}

func validatePatternEntry(s Spec, entry, field string, knownTools map[string]bool) (LoadWarning, bool) {
	if prefix, _, ok := strings.Cut(entry, ":"); ok {
		if !validOriginPrefixes[prefix] {
			return LoadWarning{
				Path:     s.SourcePath,
				Subagent: s.Name,
				Message:  fmt.Sprintf("subagent %q has unknown tool prefix %q in %s entry %q", s.Name, prefix, field, entry),
			}, true
		}
		return LoadWarning{}, false
	}
	if strings.ContainsAny(entry, "*?") {
		return LoadWarning{}, false
	}
	if KnownBuiltinTools[entry] || IsHardBlockedTool(entry) || strings.Contains(entry, "__") {
		return LoadWarning{}, false
	}
	if knownTools != nil && knownTools[entry] {
		return LoadWarning{}, false
	}
	return LoadWarning{
		Path:     s.SourcePath,
		Subagent: s.Name,
		Message:  fmt.Sprintf("subagent %q references unknown tool %q in %s", s.Name, entry, field),
	}, true
}
