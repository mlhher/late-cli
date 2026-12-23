package main

import (
	"context"
	"fmt"
	"late/internal/agent"
	"late/internal/common"
	appconfig "late/internal/config"
	"late/internal/orchestrator"
	"late/internal/text"
	"late/internal/tool"
	"strings"
)

// acpSubagentSupportKey is the clientCapabilities._meta flag a client sets
// when it shows Late's workers as child sessions. Each worker is announced on
// the main session by a tool call whose _meta carries acpSubagentStartedKey
// and, once it ends, acpSubagentCompletedKey. Its own messages and tool calls
// are sent with the worker's child session ID.
const (
	acpSubagentSupportKey   = "late/subagentSessions"
	acpSubagentStartedKey   = "late/subagent_started"
	acpSubagentCompletedKey = "late/subagent_completed"
)

func (s *acpSession) workerRunner(appConfig *appconfig.Config, workerModel string, enabledTools map[string]bool, subagentTools *common.ToolRegistry) tool.SubagentRunner {
	return func(ctx context.Context, goal string, ctxFiles []string, agentType string) (string, error) {
		spec, ok := s.subagents.Get(agentType)
		if !ok {
			return "", fmt.Errorf("unknown agent type: %s", agentType)
		}
		childClient, childModel := s.workerClient, workerModel
		s.mu.Lock()
		override := s.workerSetting
		s.mu.Unlock()
		if override == nil {
			if setting, ok := workerRoute(appConfig, agentType, spec.Model); ok {
				override = &setting
			}
		}
		workerKey := workerModel
		if override != nil {
			childClient, childModel = newModelClient(ctx, *override, s.enableImages, nil), override.Model
			workerKey = s.reasoningKey(*override)
		}
		maxTurns := 500
		if spec.MaxTurns > 0 {
			maxTurns = spec.MaxTurns
		}
		child, err := agent.NewSubagentOrchestratorWithRegistry(childClient, goal, ctxFiles, agentType, enabledTools,
			true, false, maxTurns, s.id, false, s.root, nil, s.subagents, subagentTools)
		if err != nil {
			return "", err
		}
		var stream acpStream
		stopEvents := s.forwardEvents(child, func(ev common.Event) {
			s.handleWorkerEvent(child.ID(), &stream, ev)
		})
		s.mu.Lock()
		effort := s.workerEfforts[workerKey]
		s.mu.Unlock()
		if body := reasoningBody(s.reasoning[workerKey], effort); body != nil {
			child.(*orchestrator.BaseOrchestrator).SetExtraBody(body)
		}

		s.subagentStarted(child.ID(), agentType, goal, childModel)
		res, err := child.Execute("")
		stopped := err == nil && child.IsStopRequested()
		stopEvents()
		s.subagentFinished(child.ID(), agentType, goal, childModel, res, err, stopped)
		return workerResult(res, err, stopped)
	}
}

func (s *acpSession) childSessionID(agentID string) string {
	return s.id + "/" + agentID
}

func acpIsSpawnTool(name string) bool {
	return name == "spawn_subagent" || name == "spawn_subagents"
}

func acpSubagentTitle(agentType, goal string) string {
	goal = strings.Join(strings.Fields(goal), " ")
	if len(goal) > 80 {
		goal = text.Cut(goal, 77) + "..."
	}
	return agentType + ": " + goal
}

func (s *acpSession) subagentStarted(agentID, agentType, goal, model string) {
	if !s.subagentSessions {
		return
	}
	s.update(map[string]any{
		"sessionUpdate": "tool_call",
		"toolCallId":    "subagent/" + agentID,
		"title":         acpSubagentTitle(agentType, goal),
		"kind":          "think",
		"status":        "in_progress",
		"_meta":         map[string]any{acpSubagentStartedKey: s.subagentStartMeta(agentID, agentType, goal, model)},
	})
}

func (s *acpSession) subagentStartMeta(agentID, agentType, goal, model string) map[string]any {
	return map[string]any{
		"agentId": s.childSessionID(agentID),
		"task":    goal,
		"title":   agentType,
		"model":   acpModelName(model),
	}
}

func (s *acpSession) subagentFinished(agentID, agentType, goal, model, result string, err error, stopped bool) {
	if !s.subagentSessions {
		return
	}
	status, summary := "completed", result
	switch {
	case err != nil:
		status, summary = "failed", err.Error()
	case stopped:
		status = "failed"
	}
	s.update(map[string]any{
		"sessionUpdate": "tool_call_update",
		"toolCallId":    "subagent/" + agentID,
		"status":        status,
		"_meta": map[string]any{
			acpSubagentStartedKey: s.subagentStartMeta(agentID, agentType, goal, model),
			acpSubagentCompletedKey: map[string]any{
				"agentId": s.childSessionID(agentID),
				"success": status == "completed",
				"summary": summary,
			},
		},
	})
}

// handleWorkerEvent streams a worker's replies, without its reasoning, to its
// child session.
func (s *acpSession) handleWorkerEvent(agentID string, st *acpStream, ev common.Event) {
	if e, ok := ev.(common.ContentEvent); ok && s.subagentSessions {
		e.ReasoningContent = ""
		s.streamContent(s.childSessionID(agentID), st, e)
	}
}
