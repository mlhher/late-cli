package tui

import (
	"context"
	"encoding/json"
	"fmt"
	"late/internal/client"
	"late/internal/common"
	"late/internal/tool"
	"runtime"
	"strings"
)

// TUIInputProvider implements common.InputProvider by sending messages to the TUI.
type TUIInputProvider struct {
	Messenger Messenger
}

func NewTUIInputProvider(messenger Messenger) *TUIInputProvider {
	return &TUIInputProvider{Messenger: messenger}
}

func (p *TUIInputProvider) Prompt(ctx context.Context, req common.PromptRequest) (json.RawMessage, error) {
	if p.Messenger == nil {
		return nil, fmt.Errorf("tui input provider: no messenger available")
	}

	resultCh := make(chan json.RawMessage, 1)
	errCh := make(chan error, 1)

	p.Messenger.Send(PromptRequestMsg{
		OrchestratorID: common.GetOrchestratorID(ctx),
		Request:        req,
		ResultCh:       resultCh,
		ErrCh:          errCh,
	})

	select {
	case result := <-resultCh:
		return result, nil
	case err := <-errCh:
		return nil, err
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// PromptRequestMsg is sent to the TUI to request user input.
type PromptRequestMsg struct {
	OrchestratorID string
	Request        common.PromptRequest
	ResultCh       chan json.RawMessage
	ErrCh          chan error
}

// ToolRequiresConfirmation reports whether a tool call requires interactive user confirmation.
func ToolRequiresConfirmation(ctx context.Context, reg *common.ToolRegistry, tc client.ToolCall) bool {
	// Check for unsupervised execution flag in context
	if skip, ok := ctx.Value(common.SkipConfirmationKey).(bool); ok && skip {
		// On Windows, never bypass shell command confirmation.
		if !(runtime.GOOS == "windows" && tc.Function.Name == "bash") {
			return false
		}
	}

	// Check if the tool requires confirmation
	if reg != nil {
		if t := reg.Get(tc.Function.Name); t != nil {
			allowKey := tool.ApprovalKeyForTool(t, tc.Function.Name, json.RawMessage(tc.Function.Arguments))
			// Check project-allowed tools (local or global)
			if allowed, _ := tool.LoadAllAllowedTools(); allowed[allowKey] {
				return false
			}

			// Skip confirmation if the tool doesn't require it based on its own logic
			if !t.RequiresConfirmation(json.RawMessage(tc.Function.Arguments)) {
				return false
			}
		}
	}

	return true
}

// TUIConfirmMiddleware implements tool confirmation using the TUI.
func TUIConfirmMiddleware(messenger Messenger, reg *common.ToolRegistry) common.ToolMiddleware {
	return func(next common.ToolRunner) common.ToolRunner {
		return func(ctx context.Context, tc client.ToolCall) (string, error) {
			if messenger == nil {
				return next(ctx, tc)
			}

			if !ToolRequiresConfirmation(ctx, reg, tc) {
				// Mark approved context if unsupervised or explicitly whitelisted
				if skip, ok := ctx.Value(common.SkipConfirmationKey).(bool); ok && skip {
					if !(runtime.GOOS == "windows" && tc.Function.Name == "bash") {
						ctx = context.WithValue(ctx, common.ToolApprovalKey, true)
					}
				} else if reg != nil {
					allowKey := tool.ApprovalKeyForTool(reg.Get(tc.Function.Name), tc.Function.Name, json.RawMessage(tc.Function.Arguments))
					if allowed, _ := tool.LoadAllAllowedTools(); allowed[allowKey] {
						ctx = context.WithValue(ctx, common.ToolApprovalKey, true)
					}
				}
				return next(ctx, tc)
			}
			// For ShellTool, check if the command is blocked (e.g., cd commands)
			if reg != nil {
				if t := reg.Get(tc.Function.Name); t != nil {
					if bashTool, ok := t.(*tool.ShellTool); ok {
						var params struct {
							Command string `json:"command"`
							Cwd     string `json:"cwd"`
						}
						if err := json.Unmarshal([]byte(tc.Function.Arguments), &params); err == nil {
							if blocked, err := bashTool.IsCommandBlocked(params.Command, params.Cwd); blocked {
								return "", bashTool.WrapError(ctx, err)
							}
						}
					}
				}
			}

			// Ask for confirmation for tools that require it. Unwrap deferred
			// mcp_call envelopes for display so the user sees the real MCP tool
			// name and inner arguments (canonicalized via reg) instead of mcp_call.
			confirmTC := tc
			if targetName, targetArgs, wrapped := tool.UnwrapMCPCall(reg, tc.Function.Name, tc.Function.Arguments); wrapped {
				confirmTC.Function.Name = targetName
				confirmTC.Function.Arguments = string(targetArgs)
			}

			resultCh := make(chan string, 1)
			errCh := make(chan error, 1)

			messenger.Send(ConfirmRequestMsg{
				OrchestratorID: common.GetOrchestratorID(ctx),
				ToolCall:       confirmTC,
				ResultCh:       resultCh,
				ErrCh:          errCh,
			})

			select {
			case choice := <-resultCh:
				switch choice {
				case "y", "s", "S", "p", "P", "g", "G":
					if t := reg.Get(tc.Function.Name); t != nil {
						if _, ok := t.(*tool.ShellTool); ok {
							var params struct {
								Command string `json:"command"`
							}
							if err := json.Unmarshal([]byte(tc.Function.Arguments), &params); err == nil {
								switch choice {
								case "s", "S":
									tool.SaveSessionAllowedCommand(params.Command)
								case "p", "P":
									_ = tool.SaveAllowedCommand(params.Command, false)
								case "g", "G":
									_ = tool.SaveAllowedCommand(params.Command, true)
								}
							}
						} else {
							allowKey := tool.ApprovalKeyForTool(t, tc.Function.Name, json.RawMessage(tc.Function.Arguments))
							switch choice {
							case "s", "S":
								tool.SaveSessionAllowedTool(allowKey)
							case "p", "P":
								_ = tool.SaveAllowedTool(allowKey, false)
							case "g", "G":
								_ = tool.SaveAllowedTool(allowKey, true)
							}
						}
					}
					approvedCtx := context.WithValue(ctx, common.ToolApprovalKey, true)
					return next(approvedCtx, tc)
				case "n":
					return "Tool execution cancelled by user", nil
				default:
					if reason, ok := strings.CutPrefix(choice, denyReasonPrefix); ok && strings.TrimSpace(reason) != "" {
						return "Tool execution cancelled by user. The user said: " + strings.TrimSpace(reason), nil
					}
					return "Tool execution cancelled by user", nil
				}
			case err := <-errCh:
				return "", err
			case <-ctx.Done():
				return "", ctx.Err()
			}
		}
	}
}

// ConfirmRequestMsg is sent to the TUI to request tool execution confirmation.
//
// The answer sent on ResultCh is one of "y" (once), "s"/"p"/"g" (remember for
// the session, project or globally), "n" (deny), or denyReasonPrefix followed by
// the user's own words (deny and tell the agent why).
type ConfirmRequestMsg struct {
	OrchestratorID string
	ToolCall       client.ToolCall
	ResultCh       chan string
	ErrCh          chan error

	// preview is built by the TUI when the request arrives; it lives and dies
	// with the pending confirmation.
	preview *approvalPreview
}
