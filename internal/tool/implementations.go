package tool

import (
	"bytes"
	"context"
	"encoding/json" // used for hash generation
	"fmt"
	"image"
	// The image decoders are registered here, not inherited: image.DecodeConfig
	// only knows the formats whose decoder package is linked in, and read_file
	// must recognise an image in a build that never touches the session store.
	_ "image/gif"
	_ "image/jpeg"
	_ "image/png"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"late/internal/common"
	"late/internal/tool/ast"
)

// ReadFileTool reads content from a file.
type ReadFileTool struct {
	LastReads map[string]ReadState
	// caps reports what the model this tool is offered to can accept. Vision
	// gates only the Description() sentence; the image branch in
	// ExecuteWithImages is unconditional (the capability gate lives in the
	// executor chokepoint).
	caps common.Capabilities
}

type ReadState struct {
	ModTime    time.Time
	Size       int64
	LastParams string
}

func NewReadFileTool() *ReadFileTool {
	return NewReadFileToolWithCaps(common.Capabilities{})
}

// NewReadFileToolWithCaps builds a read_file tool that advertises what the
// model it will serve can accept — image support when caps reports vision. A
// zero-value caps means "no capabilities". The description is the only thing
// gated: the image branch itself is not.
func NewReadFileToolWithCaps(caps common.Capabilities) *ReadFileTool {
	return &ReadFileTool{
		LastReads: make(map[string]ReadState),
		caps:      caps,
	}
}

func (t *ReadFileTool) hasVision() bool { return t.caps.HasVision() }

func (t *ReadFileTool) Name() string { return "read_file" }
func (t *ReadFileTool) Description() string {
	desc := "Read the content of a file. Output lines use '<line_number>|<content>' with no extra space after '|'; everything after '|' is exact file content."
	if t.hasVision() {
		desc += fmt.Sprintf(" Image files are returned as an image; a session can attach up to %d images.", common.MaxImagesPerSession)
	}
	return desc
}
func (t *ReadFileTool) Parameters() json.RawMessage {
	return json.RawMessage(`{
		"type": "object",
		"properties": {
			"path": { "type": "string", "description": "Path to the file to read" },
			"start_line": { "type": "integer", "description": "Optional: Start reading from this line number (1-indexed)" },
			"end_line": { "type": "integer", "description": "Optional: Stop reading at this line number (inclusive)" }
		},
		"required": ["path"]
	}`)
}
func (t *ReadFileTool) Execute(ctx context.Context, args json.RawMessage) (string, error) {
	out, err := t.ExecuteWithImages(ctx, args)
	return out.Text, err
}

func (t *ReadFileTool) ExecuteWithImages(ctx context.Context, args json.RawMessage) (common.ToolOutput, error) {
	var params struct {
		Path      string `json:"path"`
		StartLine int    `json:"start_line"`
		EndLine   int    `json:"end_line"`
	}
	if err := json.Unmarshal(args, &params); err != nil {
		return common.ToolOutput{}, err
	}

	data, err := os.ReadFile(params.Path)
	if err != nil {
		return common.ToolOutput{}, err
	}

	// UTF-16 must be decoded before the binary check: UTF-16 text contains NUL
	// bytes (every ASCII char carries a zero byte), so the NUL scan below would
	// misclassify readable text as binary.
	var text string
	if decoded, ok := decodeUTF16(data); ok {
		text = decoded
	} else {
		mime := http.DetectContentType(data[:min(512, len(data))])

		// The image branch sits before the binary check because a JPEG contains
		// NUL bytes, so IsBinary would otherwise win. The tool already holds the
		// bytes in data, so handing them over avoids a second read and any TOCTOU
		// between the reported dimensions and the stored blob.
		if strings.HasPrefix(mime, "image/") {
			if cfg, _, err := image.DecodeConfig(bytes.NewReader(data)); err == nil {
				return common.ToolOutput{
					Text: fmt.Sprintf("Image file: %s (%s, %dx%d)", params.Path, mime, cfg.Width, cfg.Height),
					Images: []common.ImageRef{{
						Name: filepath.Base(params.Path),
						Data: data, Mime: mime,
					}},
				}, nil
			}
			// Not decodable (a CSV starting "BM" sniffs as image/bmp, a stub JPEG sniffs
			// as image/jpeg): fall through to the text/binary decision below.
			// http.DetectContentType is never the text/binary predicate.
		}

		if IsBinary(data) || bytes.HasPrefix(data, []byte("%PDF-")) {
			if strings.HasPrefix(mime, "image/") && !common.IsSupportedImageMime(mime) {
				return common.ToolOutput{Text: fmt.Sprintf("image file: %s (%s) — this image format is not supported; convert it to PNG, JPEG or GIF.", params.Path, mime)}, nil
			}
			return common.ToolOutput{Text: fmt.Sprintf("binary file: %s (%s, %d bytes) — not shown as text", params.Path, mime, len(data))}, nil
		}
		text = string(data)
	}

	lines := strings.Split(text, "\n")
	totalLines := len(lines)

	type lineInfo struct {
		lineNum int
		content string
	}
	fileLines := make([]lineInfo, totalLines)
	for i, line := range lines {
		fileLines[i] = lineInfo{
			lineNum: i + 1,
			content: line,
		}
	}

	start := 1
	end := totalLines

	if params.StartLine > 0 {
		start = params.StartLine
	}
	if params.EndLine > 0 {
		end = params.EndLine
	}

	if start < 1 {
		start = 1
	}
	if end > totalLines {
		end = totalLines
	}
	if start > end {
		return common.ToolOutput{Text: fmt.Sprintf("Invalid range: start_line %d > end_line %d (total: %d)", start, end, totalLines)}, nil
	}

	result := fileLines[start-1 : end]

	var sb strings.Builder
	for _, l := range result {
		lineStr := fmt.Sprintf("%d|%s\n", l.lineNum, l.content)
		if sb.Len()+len(lineStr) > maxReadFileChars {
			sb.WriteString("... (output truncated)")
			break
		}
		sb.WriteString(lineStr)
	}

	return common.ToolOutput{Text: sb.String()}, nil
}
func (t *ReadFileTool) RequiresConfirmation(args json.RawMessage) bool { return false }

func (t *ReadFileTool) CallString(args json.RawMessage) string {
	path := getToolParam(args, "path")
	if cwd, err := os.Getwd(); err == nil {
		path = strings.Replace(path, cwd, ".", 1)
	}
	return fmt.Sprintf("Reading file %s", truncate(path, 50))
}

// WriteFileTool writes content to a file.
type WriteFileTool struct{}

func (t WriteFileTool) Name() string { return "write_file" }
func (t WriteFileTool) Description() string {
	return "Write content to a file. Requires confirmation if writing outside CWD."
}
func (t WriteFileTool) Parameters() json.RawMessage {
	return json.RawMessage(`{
		"type": "object",
		"properties": {
			"path": { "type": "string", "description": "Path to the file to write" },
			"content": { "type": "string", "description": "Content to write to the file" }
		},
		"required": ["path", "content"]
	}`)
}
func (t WriteFileTool) Execute(ctx context.Context, args json.RawMessage) (string, error) {
	var params struct {
		Path    string `json:"path"`
		Content string `json:"content"`
	}
	if err := json.Unmarshal(args, &params); err != nil {
		return "", err
	}

	if params.Content == "" {
		return "", fmt.Errorf("Your edit to %s failed: content cannot be empty", params.Path)
	}
	if err := os.WriteFile(params.Path, []byte(params.Content), 0644); err != nil {
		return "", err
	}
	return fmt.Sprintf("Successfully wrote to %s", params.Path), nil
}
func (t WriteFileTool) RequiresConfirmation(args json.RawMessage) bool {
	path := getToolParam(args, "path")
	if path == "" {
		return true // Default to safe if we can't parse yet
	}
	return !IsSafePath(path)
}

func (t WriteFileTool) CallString(args json.RawMessage) string {
	path := getToolParam(args, "path")
	if path == "" {
		return "Writing to file..."
	}
	if cwd, err := os.Getwd(); err == nil {
		path = strings.Replace(path, cwd, ".", 1)
	}
	return fmt.Sprintf("Writing to file %s", truncate(path, 50))
}

func (t *ShellTool) getAnalyzer(cwd string) CommandAnalyzer {
	platform := ast.CurrentPlatform()
	allowed, _ := LoadAllAllowedCommands()
	return newASTAnalyzer(platform, cwd, allowed)
}

// SaveToAllowList persists a command to the allow-list. Defaults to local scope.
func (t *ShellTool) SaveToAllowList(command string) error {
	return SaveAllowedCommand(command, false)
}

// analyzeBashCommand is now a wrapper around the platform-specific analyzer.
func (t *ShellTool) analyzeBashCommand(command string, cwd string) (isBlocked bool, blockReason error, needsConfirmation bool) {
	analyzer := t.getAnalyzer(cwd)
	analysis := analyzer.Analyze(command)
	return analysis.IsBlocked, analysis.BlockReason, analysis.NeedsConfirmation
}

// searchCommands that are unconditionally blocked by the bash gate.
var searchCommands = map[string]bool{
	"grep": true, "rg": true, "ag": true, "ack": true, "fd": true,
}

// findNameFlags are find flags that indicate search intent (not file operations like -exec, -delete).
var findNameFlags = []string{"-name", "-iname", "-path", "-ipath", "-regex", "-lname", "-ilname"}

// isSearchCommand checks if a command string represents a search operation.
// grep/rg/ag/ack/fd are always search. find is only search when used with name/path matching flags.
func isSearchCommand(command string) bool {
	parts := strings.Fields(command)
	if len(parts) == 0 {
		return false
	}
	cmd := parts[0]
	if searchCommands[cmd] {
		return true
	}
	if cmd == "find" {
		// Only block find when used for search (name/path matching), not operations (exec/delete)
		for _, flag := range findNameFlags {
			if strings.Contains(command, " "+flag) {
				return true
			}
		}
	}
	return false
}

// extractCommand returns the first word of a command string (for error messages).
func extractCommand(command string) string {
	parts := strings.Fields(command)
	if len(parts) > 0 {
		return parts[0]
	}
	return "command"
}

// getBashGateLevel returns the current bash gate configuration.
// "enforce" (default) — block search commands with error pointing to search_tool
// "warn" — log warning but allow through
// "allow" — no gate, pass through normally
func getBashGateLevel() string {
	if v := os.Getenv("LATE_BASH_GATE"); v != "" {
		return v
	}
	return "enforce"
}

// ValidateBashCommand validates shell commands before execution.
// Blocks search-shaped commands (grep/rg/find/ag/ack/fd) with a hint to use search_tool.
// find is only blocked when used with name/path matching flags, not action flags (-exec, -delete).
func (t *ShellTool) ValidateBashCommand(command string, cwd string) error {
	// Bash gate: detect search-shaped commands before AST analysis
	gateLevel := getBashGateLevel()
	if gateLevel != "allow" && isSearchCommand(command) {
		if gateLevel == "enforce" {
			return fmt.Errorf("bash refused: `%s` detected. Use the native `search_content` (for text inside files) or `find_files` (for finding files/directories) tools instead — they respect .gitignore, permission gates, and apply output caps.", extractCommand(command))
		}
		// "warn" level: log but allow through — routed through the
		// diagnostics sink so a TUI session gets a toast instead of raw
		// stderr painting over the alt-screen (see tool.SetDiagnostics).
		reportf("[WARN] Consider using search_content or find_files instead of bash %s\n", extractCommand(command))
	}

	blocked, err, _ := t.analyzeBashCommand(command, cwd)
	if blocked {
		return err
	}
	return nil
}

// WrapError wraps a validation error with descriptive guidance based on the orchestrator ID.
func (t *ShellTool) WrapError(ctx context.Context, err error) error {
	if err == nil {
		return nil
	}

	// Passthrough search gate errors — they're already self-contained with tool hints
	if strings.HasPrefix(err.Error(), "bash refused:") {
		return err
	}

	// Passthrough cd errors — they are about directory navigation, not file writing/modification.
	if strings.Contains(err.Error(), "change directories") {
		return err
	}

	orchestratorID := common.GetOrchestratorID(ctx)

	var errorMsg string
	if t.HasWriteTools || strings.Contains(strings.ToLower(orchestratorID), "coder") {
		errorMsg = fmt.Sprintf("Do not use %s commands like `cat > file` or `echo > file` to write files. Use the native `write_file` or `target_edit` tools instead. %s", shellDisplayName(), err.Error())
	} else if role := strings.TrimSpace(t.Role); role != "" && !strings.EqualFold(role, "Orchestrator") {
		errorMsg = fmt.Sprintf("File writes are forbidden in your current role as %s. %s", role, err.Error())
	} else if t.SpawnTool != "" {
		errorMsg = fmt.Sprintf("You cannot write files directly. To change files, delegate to a subagent via `%s`. %s", t.SpawnTool, err.Error())
	} else {
		// No write tools and no spawn tool: there is no way to change files,
		// so say so instead of pointing at a tool that does not exist.
		errorMsg = fmt.Sprintf("File writes are not available to you in this session. %s", err.Error())
	}

	return fmt.Errorf("%s", errorMsg)
}

// IsCommandBlocked checks if a shell command should be blocked entirely (not asked for confirmation).
// Returns true and an error if the command is blocked (e.g., cd commands).
func (t *ShellTool) IsCommandBlocked(command string, cwd string) (bool, error) {
	blocked, err, _ := t.analyzeBashCommand(command, cwd)
	return blocked, err
}

// Maximum number of output lines shown to the model
const maxBashOutputLines = 1024

// Roughly 8192 tokens (assuming ~4 chars per token)
const maxReadFileChars = 32768

// Maximum number of characters for shell output to prevent session poisoning
const maxBashOutputChars = 32768

// ShellTool executes host-native shell commands with security restrictions.
type ShellTool struct {
	HasWriteTools bool
	Role          string
	// SpawnTool names the subagent spawn tool registered alongside this
	// shell tool ("" when none). Without write tools, the description then
	// points file changes at it instead of leaving bash as the only option.
	SpawnTool string
}

func shellDisplayName() string {
	if runtime.GOOS == "windows" {
		return "PowerShell"
	}
	return "bash"
}

func allowedRedirectNote() string {
	if runtime.GOOS == "windows" {
		return "'2>&1' is allowed"
	}
	return "'2>&1' and '/dev/null' are allowed"
}

func (t ShellTool) Name() string { return "bash" }
func (t ShellTool) Description() string {
	base := fmt.Sprintf(
		"Execute a %s command (e.g., builds, tests, git, CLI tools). Do not use 'cd' — set the 'cwd' parameter instead. Do not use grep/rg/find — use search_content or find_files instead. ",
		shellDisplayName(),
	)
	if t.HasWriteTools {
		return base + fmt.Sprintf(
			"Do not redirect output to files ('>'/'>>') — use write_file or target_edit instead (%s).",
			allowedRedirectNote(),
		)
	}
	delegate := ""
	if t.SpawnTool != "" {
		delegate = fmt.Sprintf(" To change files, delegate to a subagent via `%s`.", t.SpawnTool)
	}
	if role := strings.TrimSpace(t.Role); role != "" {
		return base + fmt.Sprintf(
			"Do not write or redirect output to files ('>'/'>>') — file writes are forbidden in your current role as %s (%s).",
			role,
			allowedRedirectNote(),
		) + delegate
	}
	return base + fmt.Sprintf(
		"Do not write or redirect output to files ('>'/'>>') — file writes are forbidden in your current role (%s).",
		allowedRedirectNote(),
	) + delegate
}
func (t ShellTool) Parameters() json.RawMessage {
	return json.RawMessage(fmt.Sprintf(`{
		"type": "object",
		"properties": {
			"command": { "type": "string", "description": "The full %s command to execute." },
			"cwd": { "type": "string", "description": "Working directory for execution. Use this instead of 'cd' commands to change directories." },
			%s
		},
		"required": ["command"]
	}`, shellDisplayName(), timeoutParameter()))
}
func (t ShellTool) Execute(ctx context.Context, args json.RawMessage) (string, error) {
	var params struct {
		Command string         `json:"command"`
		Cwd     string         `json:"cwd"`
		Timeout commandTimeout `json:"timeout"`
	}
	if err := json.Unmarshal(args, &params); err != nil {
		return "", err
	}

	// Validate command before any execution
	if err := t.ValidateBashCommand(params.Command, params.Cwd); err != nil {
		return "", t.WrapError(ctx, err)
	}

	// Enforce approval in the execution path so shell commands fail closed
	// even if middleware wiring is missing.
	if t.RequiresConfirmation(args) {
		approved, ok := ctx.Value(common.ToolApprovalKey).(bool)
		if !ok || !approved {
			return "", fmt.Errorf("shell command requires explicit approval before execution")
		}
	}

	// Validate and set working directory
	if params.Cwd != "" {
		if !IsSafePath(params.Cwd) {
			return "", fmt.Errorf("cwd '%s' is outside the allowed directory", params.Cwd)
		}
	} else {
		// Default to current directory
		cwd, err := os.Getwd()
		if err != nil {
			return "", fmt.Errorf("failed to get current working directory: %w", err)
		}
		params.Cwd = cwd
	}

	// Execute command using a platform-specific shell wrapper. The timeout
	// starts here, so waiting for approval does not count towards it.
	run := runCommand(ctx, params.Timeout.duration(), func(ctx context.Context) *exec.Cmd {
		cmd := newShellCommand(ctx, params.Command)
		cmd.Dir = params.Cwd
		return cmd
	})
	output := run.output.text()

	// If sqz is available, compress the output. If that fails, we just fall
	// back to the raw output.
	if IsSqzAvailable() && !run.stopped && run.output.total > 0 && !run.output.binary() {
		if raw, err := run.output.full(); err == nil {
			if compressed, err := CompressWithSqz(ctx, raw, params.Command); err == nil {
				output = limitOutput(compressed, run.output.path)
			}
		}
	}

	// This comes before the error handling below: telling a coder to abort would
	// contradict the advice to retry with a higher timeout.
	if text, ok := run.interrupted(output); ok {
		return text, nil
	}
	output = run.withNotes(output)

	if run.err != nil {
		sandwich := ""
		if orchestratorID := common.GetOrchestratorID(ctx); t.HasWriteTools || strings.Contains(strings.ToLower(orchestratorID), "coder") {
			sandwich = "\n\n=========================================\nSYSTEM DIRECTIVE:\nYou just encountered an error. If fixing this requires modifying components or architecture you were not explicitly instructed to edit, YOU MUST ABORT AND RETURN TO THE MAIN AGENT.\n========================================="
		}

		if exitErr, ok := run.err.(*exec.ExitError); ok {
			return fmt.Sprintf("Command failed with exit code %d\n%s%s", exitErr.ExitCode(), output, sandwich), nil
		}
		return fmt.Sprintf("Error executing command: %v\n%s%s", run.err, output, sandwich), nil
	}

	return output, nil
}
func (t ShellTool) RequiresConfirmation(args json.RawMessage) bool {
	var params struct {
		Command string `json:"command"`
		Cwd     string `json:"cwd"`
	}
	if err := json.Unmarshal(args, &params); err != nil {
		return true // Default to requiring confirmation if we can't parse
	}

	_, _, needsConfirmation := t.analyzeBashCommand(params.Command, params.Cwd)
	return needsConfirmation
}

func (t ShellTool) CallString(args json.RawMessage) string {
	var params struct {
		Command string `json:"command"`
		Cwd     string `json:"cwd"`
	}
	if err := json.Unmarshal(args, &params); err != nil {
		if runtime.GOOS == "windows" {
			return "Executing in PowerShell: (invalid args)"
		}
		return "Executing: (invalid args)"
	}

	// Build the display string
	var result string
	if runtime.GOOS == "windows" {
		result = fmt.Sprintf("Executing in PowerShell: %s", params.Command)
	} else {
		result = fmt.Sprintf("Executing: %s", params.Command)
	}
	if params.Cwd != "" {
		result += " in dir: " + params.Cwd
	}
	return result
}

// WriteImplementationPlanTool writes the implementation plan to a fixed file.
type WriteImplementationPlanTool struct{}

func (t WriteImplementationPlanTool) Name() string { return "write_implementation_plan" }
func (t WriteImplementationPlanTool) Description() string {
	return "Write the implementation plan to ./implementation_plan.md in the current working directory."
}
func (t WriteImplementationPlanTool) Parameters() json.RawMessage {
	return json.RawMessage(`{
		"type": "object",
		"properties": {
			"plan": { "type": "string", "description": "The full content of the implementation plan in Markdown format." }
		},
		"required": ["plan"]
	}`)
}
func (t WriteImplementationPlanTool) Execute(ctx context.Context, args json.RawMessage) (string, error) {
	var params struct {
		Plan string `json:"plan"`
	}
	if err := json.Unmarshal(args, &params); err != nil {
		return "", err
	}

	if params.Plan == "" {
		return "", fmt.Errorf("Implementation plan cannot be empty")
	}

	path := "implementation_plan.md"
	if err := os.WriteFile(path, []byte(params.Plan), 0644); err != nil {
		return "", err
	}
	return fmt.Sprintf("Successfully wrote implementation plan to %s", path), nil
}
func (t WriteImplementationPlanTool) RequiresConfirmation(args json.RawMessage) bool { return false }

func (t WriteImplementationPlanTool) CallString(args json.RawMessage) string {
	return "Writing implementation plan to ./implementation_plan.md..."
}
