package tui

import (
	"strings"
	"testing"

	"github.com/charmbracelet/x/ansi"

	"late/internal/config"
)

func TestSubagentsInspectorFlow(t *testing.T) {
	m := NewModel(&mockOrchestrator{}, nil, &config.Config{
		Models: []config.ModelSetting{
			{ID: "fast", URL: "https://fast.example/v1", Model: "qwen-fast"},
			{ID: "override", URL: "https://override.example/v1", Model: "frontier"},
		},
		AgentModels: map[string]string{
			"reviewer": "override",
		},
	})
	m.SetSize(100, 30)
	m.SetSubagents([]SubagentEntry{
		{
			Name:           "coder",
			Description:    "Built-in coding worker.",
			Source:         "built-in",
			SourcePath:     "embedded:subagents/coder.md",
			Async:          true,
			Tools:          []string{"read_file", "write_file", "bash"},
			ToolsSpecified: true,
			SystemPrompt:   "Write clean code.",
			BuiltIn:        true,
		},
		{
			Name:           "reviewer",
			Description:    "Audits diffs for correctness.",
			Source:         "project",
			SourcePath:     ".late/subagents/reviewer.md",
			Async:          false,
			MaxTurns:       40,
			Model:          "fast",
			Tools:          []string{"read_file"},
			ToolsSpecified: true,
			SystemPrompt:   "Check edge cases carefully.\nReport file and line numbers.",
		},
	})

	// Open /subagents from chat input
	m.Input.SetValue("/subagents")
	m, _ = m.updateChat(mockKey{code: '\r', text: "enter"})
	if m.Mode != ViewSubagents {
		t.Fatalf("expected Mode ViewSubagents, got %v", m.Mode)
	}
	if m.SubagentDetail {
		t.Fatal("expected list view first, not detail view")
	}

	plainList := ansi.Strip(m.Viewport.View())
	for _, want := range []string{"Subagents (2 loaded)", "coder", "reviewer", "[built-in]", "[project]"} {
		if !strings.Contains(plainList, want) {
			t.Errorf("list view missing %q:\n%s", want, plainList)
		}
	}

	// Navigate down to reviewer
	m, _ = m.updateChat(mockKey{text: "down"})
	if m.SubagentIndex != 1 {
		t.Fatalf("SubagentIndex = %d, want 1", m.SubagentIndex)
	}

	// Press enter to open detail view
	m, _ = m.updateChat(mockKey{code: '\r', text: "enter"})
	if !m.SubagentDetail {
		t.Fatal("expected SubagentDetail = true")
	}
	plainDetail := ansi.Strip(m.Viewport.View())
	for _, want := range []string{
		"Subagent: reviewer",
		"project (.late/subagents/reviewer.md)",
		"sync",
		"Max turns: 40",
		"frontier (agent_models override; frontmatter: fast)",
		"read_file",
		"Check edge cases carefully.",
	} {
		if !strings.Contains(plainDetail, want) {
			t.Errorf("detail view missing %q:\n%s", want, plainDetail)
		}
	}

	// Esc in detail returns to list
	m, _ = m.updateChat(mockKey{text: "esc"})
	if m.Mode != ViewSubagents || m.SubagentDetail {
		t.Fatalf("expected return to ViewSubagents list, got Mode=%v Detail=%v", m.Mode, m.SubagentDetail)
	}

	// Esc in list returns to chat
	m, _ = m.updateChat(mockKey{text: "esc"})
	if m.Mode != ViewChat {
		t.Fatalf("expected return to ViewChat, got %v", m.Mode)
	}
}

func TestSubagentsInspectorEmptyDoesNotPanic(t *testing.T) {
	m := NewModel(&mockOrchestrator{}, nil, &config.Config{})
	m.SetSize(80, 24)
	m.Mode = ViewSubagents
	m.renderSubagentsView()
	plain := ansi.Strip(m.Viewport.View())
	if !strings.Contains(plain, "No subagents loaded.") {
		t.Fatalf("expected empty message, got:\n%s", plain)
	}
}

func TestFocusedModelInfo_UsesFrontmatterBeforeDefault(t *testing.T) {
	cfg := &config.Config{
		Models: []config.ModelSetting{
			{ID: "fast", URL: "https://fast.example/v1", Model: "fast-model"},
			{ID: "override", URL: "https://override.example/v1", Model: "override-model"},
		},
		AgentModels: map[string]string{
			"custom-override": "override",
		},
	}
	m := NewModel(&mockOrchestrator{}, nil, cfg)
	m.ModelName = "main-model"
	m.DefaultSubagentModel = "default-sub-model"
	m.SetSubagents([]SubagentEntry{
		{Name: "reviewer", Model: "fast"},
		{Name: "custom-override", Model: "fast"},
		{Name: "plain"},
	})

	// 1. Frontmatter model resolves when agent_models has no entry.
	m.Focused = &typedOrchestrator{mockOrchestrator{}, "reviewer-subagent-0"}
	if host, name := m.focusedModelInfo(); host != "fast.example" || name != "fast-model" {
		t.Errorf("reviewer focusedModelInfo = (%q, %q), want (fast.example, fast-model)", host, name)
	}

	// 2. agent_models overrides frontmatter model.
	m.Focused = &typedOrchestrator{mockOrchestrator{}, "custom-override-subagent-1"}
	if host, name := m.focusedModelInfo(); host != "override.example" || name != "override-model" {
		t.Errorf("custom-override focusedModelInfo = (%q, %q), want (override.example, override-model)", host, name)
	}

	// 3. Unrouted subagent falls back to DefaultSubagentModel.
	m.Focused = &typedOrchestrator{mockOrchestrator{}, "plain-subagent-2"}
	if _, name := m.focusedModelInfo(); name != "default-sub-model" {
		t.Errorf("plain focusedModelInfo name = %q, want default-sub-model", name)
	}
}
