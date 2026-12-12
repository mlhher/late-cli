package tui

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"

	"late/internal/config"
	"late/internal/pathutil"
)

func TestModelPickerAppliesOrchestratorModelImmediately(t *testing.T) {
	configHome := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", configHome)
	t.Setenv("HOME", configHome)
	t.Setenv("APPDATA", configHome)

	lateConfigDir, err := pathutil.LateConfigDir()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(lateConfigDir, 0o700); err != nil {
		t.Fatal(err)
	}

	cfg := &config.Config{
		Models: []config.ModelSetting{
			{URL: "https://example.test/v1", Key: "secret", Model: "new-model"},
		},
	}
	model := NewModel(&mockOrchestrator{}, nil, cfg)
	model.Mode = ViewModelPicker
	model.ModelPickerAgents = []string{"orchestrator"}
	model.ModelPickerModels = []string{"default", "new-model"}
	model.ModelPickerAgentSelections = map[string]int{"orchestrator": 1}

	var applied config.ModelSetting
	model.ApplyOrchestratorModel = func(setting config.ModelSetting) tea.Cmd {
		applied = setting
		return nil
	}

	updated, _ := model.updateChat(mockKey{code: '\r', text: "enter"})

	if applied != cfg.Models[0] {
		t.Fatalf("applied model = %#v, want %#v", applied, cfg.Models[0])
	}
	if updated.ModelName != "new-model" {
		t.Fatalf("displayed model = %q, want %q", updated.ModelName, "new-model")
	}
	if updated.Mode != ViewChat {
		t.Fatalf("mode = %v, want ViewChat", updated.Mode)
	}
}

func TestModelPickerPersistsStableModelID(t *testing.T) {
	configHome := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", configHome)
	t.Setenv("HOME", configHome)
	t.Setenv("APPDATA", configHome)

	lateConfigDir, err := pathutil.LateConfigDir()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(lateConfigDir, 0o700); err != nil {
		t.Fatal(err)
	}

	cfg := &config.Config{
		Models: []config.ModelSetting{
			{ID: "provider-a", URL: "https://a.example/v1", Model: "shared-model"},
			{ID: "provider-b", URL: "https://b.example/v1", Model: "shared-model"},
		},
	}
	model := NewModel(&mockOrchestrator{}, nil, cfg)
	model.Mode = ViewModelPicker
	model.ModelPickerAgents = []string{"orchestrator"}
	model.ModelPickerModels = []string{"default", "provider-a", "provider-b"}
	model.ModelPickerAgentSelections = map[string]int{"orchestrator": 2}

	updated, _ := model.updateChat(mockKey{code: '\r', text: "enter"})

	if got := cfg.AgentModels["orchestrator"]; got != "provider-b" {
		t.Fatalf("configured model reference = %q, want provider-b", got)
	}
	if updated.ModelName != "shared-model" {
		t.Fatalf("displayed model = %q, want shared-model", updated.ModelName)
	}
}

func TestModelPickerUnavailableWhileAgentIsActive(t *testing.T) {
	model := NewModel(&mockOrchestrator{}, nil, &config.Config{})
	model.GetAgentState("active-child").State = StateThinking
	model.Input.SetValue("/model")

	updated, _ := model.updateChat(mockKey{code: '\r', text: "enter"})

	if updated.Mode != ViewChat {
		t.Fatalf("mode = %v, want ViewChat", updated.Mode)
	}
	if !updated.ToastWarning {
		t.Fatal("expected a warning toast")
	}
	if updated.ToastMessage != "Models can be changed when all agents are idle" {
		t.Fatalf("toast = %q", updated.ToastMessage)
	}
}

func TestModelPickerDoesNotSaveWhileAgentBecomesActive(t *testing.T) {
	cfg := &config.Config{
		Models: []config.ModelSetting{
			{URL: "https://example.test/v1", Model: "new-model"},
		},
		AgentModels: map[string]string{"orchestrator": "old-model"},
	}
	model := NewModel(&mockOrchestrator{}, nil, cfg)
	model.Mode = ViewModelPicker
	model.ModelPickerAgents = []string{"orchestrator"}
	model.ModelPickerModels = []string{"default", "new-model"}
	model.ModelPickerAgentSelections = map[string]int{"orchestrator": 1}
	model.GetAgentState("active-child").State = StateStreaming

	applied := false
	model.ApplyOrchestratorModel = func(config.ModelSetting) tea.Cmd {
		applied = true
		return nil
	}

	updated, _ := model.updateChat(mockKey{code: '\r', text: "enter"})

	if updated.Mode != ViewModelPicker {
		t.Fatalf("mode = %v, want ViewModelPicker", updated.Mode)
	}
	if got := cfg.AgentModels["orchestrator"]; got != "old-model" {
		t.Fatalf("configured model = %q, want old-model", got)
	}
	if applied {
		t.Fatal("model was applied while an agent was active")
	}
}

func TestModelPickerPublishesOnlyAfterSaveSucceeds(t *testing.T) {
	configHome := t.TempDir()
	blockingPath := configHome + "/not-a-directory"
	if err := os.WriteFile(blockingPath, []byte("file"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("XDG_CONFIG_HOME", blockingPath)
	t.Setenv("HOME", configHome)
	t.Setenv("APPDATA", configHome)

	cfg := &config.Config{
		Models: []config.ModelSetting{
			{URL: "https://example.test/v1", Model: "new-model"},
		},
		AgentModels: map[string]string{"orchestrator": "old-model"},
	}
	model := NewModel(&mockOrchestrator{}, nil, cfg)
	model.Mode = ViewModelPicker
	model.ModelPickerAgents = []string{"orchestrator"}
	model.ModelPickerModels = []string{"default", "new-model"}
	model.ModelPickerAgentSelections = map[string]int{"orchestrator": 1}

	applied := false
	model.ApplyOrchestratorModel = func(config.ModelSetting) tea.Cmd {
		applied = true
		return nil
	}

	updated, _ := model.updateChat(mockKey{code: '\r', text: "enter"})

	if updated.Err == nil {
		t.Fatal("expected config save to fail")
	}
	if got := cfg.AgentModels["orchestrator"]; got != "old-model" {
		t.Fatalf("configured model = %q, want old-model", got)
	}
	if applied {
		t.Fatal("model was applied after config save failed")
	}
}

// TestModelPickerEmptyStateShowsRealConfigPath verifies the empty-state hint
// points at the OS-real config location (pathutil.LateConfigDir) instead of the
// hardcoded ~/.config/late literal (Diagnosis item 2).
func TestModelPickerEmptyStateShowsRealConfigPath(t *testing.T) {
	configHome := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", configHome)
	t.Setenv("HOME", configHome)
	t.Setenv("APPDATA", configHome)

	wantPath, err := pathutil.LateConfigDir()
	if err != nil {
		t.Skipf("LateConfigDir unavailable in test env: %v", err)
	}
	wantPath = filepath.Join(wantPath, "config.json")

	// Empty picker: AppConfig present but zero models, only the default row.
	model := NewModel(&mockOrchestrator{}, nil, &config.Config{})
	model.Viewport.SetWidth(200)
	model.Viewport.SetHeight(40)
	model.Mode = ViewModelPicker
	model.ModelPickerAgents = []string{"orchestrator"}
	model.ModelPickerModels = []string{"default"}
	model.renderModelPickerView()

	plain := ansi.Strip(model.Viewport.View())
	if !strings.Contains(plain, "No models configured in "+wantPath) {
		t.Fatalf("model picker empty state missing real config path %q, got:\n%s", wantPath, plain)
	}
	if strings.Contains(plain, "~/.config/late") {
		t.Fatalf("model picker empty state shows hardcoded ~ path, got:\n%s", plain)
	}
}

func TestModelPickerEmptyStateExplainsDegradedConfig(t *testing.T) {
	configHome := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", configHome)
	t.Setenv("HOME", configHome)
	t.Setenv("APPDATA", configHome)

	cfgDir, err := pathutil.LateConfigDir()
	if err != nil {
		t.Fatal(err)
	}
	model := NewModel(&mockOrchestrator{}, nil, &config.Config{Degraded: true})
	model.Viewport.SetWidth(200)
	model.Viewport.SetHeight(40)
	model.Mode = ViewModelPicker
	model.ModelPickerAgents = []string{"orchestrator"}
	model.ModelPickerModels = []string{"default"}
	model.renderModelPickerView()

	plain := ansi.Strip(model.Viewport.View())
	want := "config.json could not be loaded; fix " + filepath.Join(cfgDir, "config.json") + " first"
	if !strings.Contains(plain, want) {
		t.Fatalf("missing degraded config hint %q, got:\n%s", want, plain)
	}
	if strings.Contains(plain, "No models configured") || strings.Contains(plain, "Please add a 'models' array") {
		t.Fatalf("degraded config shown as an empty config:\n%s", plain)
	}
}

func TestModelPickerIncludesCustomSubagentsAndScrolls(t *testing.T) {
	configHome := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", configHome)
	t.Setenv("HOME", configHome)
	t.Setenv("APPDATA", configHome)

	lateConfigDir, err := pathutil.LateConfigDir()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(lateConfigDir, 0o700); err != nil {
		t.Fatal(err)
	}

	cfg := &config.Config{
		Models: []config.ModelSetting{
			{ID: "fast", URL: "https://fast.example/v1", Model: "qwen-fast"},
		},
	}
	m := NewModel(&mockOrchestrator{}, nil, cfg)
	m.SetSize(100, 14) // Small height so scrolling triggers when many agents exist

	entries := []SubagentEntry{
		{Name: "coder"},
		{Name: "researcher"},
		{Name: "api-reviewer"},
		{Name: "db-migrator"},
		{Name: "docs-writer"},
		{Name: "perf-auditor"},
		{Name: "security-scanner"},
		{Name: "ui-tester"},
	}
	m.SetSubagents(entries)

	m.Input.SetValue("/model")
	m, _ = m.updateChat(mockKey{code: '\r', text: "enter"})
	if m.Mode != ViewModelPicker {
		t.Fatalf("mode = %v, want ViewModelPicker", m.Mode)
	}
	if len(m.ModelPickerAgents) != len(entries)+1 {
		t.Fatalf("ModelPickerAgents = %v (len %d), want %d", m.ModelPickerAgents, len(m.ModelPickerAgents), len(entries)+1)
	}

	// Move down to the last custom subagent ("ui-tester") and verify viewport scrolls.
	for i := 0; i < len(entries); i++ {
		m, _ = m.updateChat(mockKey{text: "down"})
	}
	if m.ModelPickerAgentIndex != len(entries) {
		t.Fatalf("ModelPickerAgentIndex = %d, want %d", m.ModelPickerAgentIndex, len(entries))
	}
	if m.Viewport.YOffset() == 0 {
		t.Errorf("expected viewport to scroll down for long subagent list, YOffset = 0")
	}

	// Select "fast" model and save.
	m, _ = m.updateChat(mockKey{text: "right"})
	m, _ = m.updateChat(mockKey{code: '\r', text: "enter"})

	if got := cfg.AgentModels["ui-tester"]; got != "fast" {
		t.Fatalf("cfg.AgentModels[ui-tester] = %q, want fast", got)
	}
	if !strings.Contains(m.SubagentInfo, "ui-tester:qwen-fast") {
		t.Errorf("expected SubagentInfo to include ui-tester:qwen-fast, got %q", m.SubagentInfo)
	}
}
