package tool

import (
	"context"
	"encoding/json"
	"fmt"
	"os/exec"
	"strings"
)

// ExternalBinaryTool executes a configured external binary directly without a shell.
type ExternalBinaryTool struct {
	name        string
	path        string
	description string
}

func NewExternalBinaryTool(name, path, description string) ExternalBinaryTool {
	return ExternalBinaryTool{name: name, path: path, description: description}
}

type externalBinaryArgs struct {
	Args    []string       `json:"args"`
	Cwd     string         `json:"cwd"`
	Timeout commandTimeout `json:"timeout"`
}

func (t ExternalBinaryTool) Name() string { return t.name }

// ToolSource identifies configured external binary tools for subagent allowlists.
func (t ExternalBinaryTool) ToolSource() string { return "external" }

func (t ExternalBinaryTool) Description() string {
	if strings.TrimSpace(t.description) != "" {
		return t.description
	}
	return fmt.Sprintf("Execute the external binary %q without a shell.", t.path)
}

func (t ExternalBinaryTool) Parameters() json.RawMessage {
	return json.RawMessage(`{
        "type": "object",
        "properties": {
            "args": {
                "type": "array",
                "items": { "type": "string" },
                "description": "Arguments to pass to the binary."
            },
            "cwd": {
                "type": "string",
                "description": "Optional working directory for the process."
            },
            ` + timeoutParameter() + `
        }
    }`)
}

func (t ExternalBinaryTool) RequiresConfirmation(args json.RawMessage) bool {
	return true
}

func (t ExternalBinaryTool) CallString(args json.RawMessage) string {
	var params externalBinaryArgs
	if json.Unmarshal(args, &params) != nil || len(params.Args) == 0 {
		return fmt.Sprintf("Running external tool %q...", t.name)
	}
	return fmt.Sprintf("Running external tool %q with args: %s...", t.name, strings.Join(params.Args, " "))
}

func (t ExternalBinaryTool) Execute(ctx context.Context, args json.RawMessage) (string, error) {
	if strings.TrimSpace(t.name) == "" {
		return "", fmt.Errorf("external tool name is required")
	}
	if strings.TrimSpace(t.path) == "" {
		return "", fmt.Errorf("external tool path is required for %q", t.name)
	}

	var params externalBinaryArgs
	if err := json.Unmarshal(args, &params); err != nil {
		return "", fmt.Errorf("invalid parameters for %q: %w", t.name, err)
	}

	run := runCommand(ctx, params.Timeout.duration(), func(ctx context.Context) *exec.Cmd {
		cmd := exec.CommandContext(ctx, t.path, params.Args...)
		cmd.Dir = params.Cwd
		return cmd
	})
	output := run.output.text()
	if text, ok := run.interrupted(output); ok {
		return text, nil
	}
	output = run.withNotes(output)
	if run.err != nil {
		if output = strings.TrimSpace(output); output != "" {
			return "", fmt.Errorf("external tool %q failed: %w: %s", t.name, run.err, output)
		}
		return "", fmt.Errorf("external tool %q failed: %w", t.name, run.err)
	}

	return output, nil
}
