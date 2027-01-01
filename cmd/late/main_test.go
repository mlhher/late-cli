package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"late/internal/agent"
	"late/internal/assets"
	"late/internal/client"
	"late/internal/common"
	appconfig "late/internal/config"
	"late/internal/mcp"
	"late/internal/orchestrator"
	"late/internal/pathutil"
	"late/internal/plugin"
	"late/internal/session"
	"late/internal/skill"
	"late/internal/subagent"
	"late/internal/tool"
)

// TestPluginInlineTool_RequiresConfirmation guards the documented contract
// that plugin inline tools (arbitrary scripts) go through the normal user
// confirmation flow. plugin-example.md: "user confirmation still prompts
// the user"; plugin-sdk.md: "plugin tools respect user confirmation".
func TestPluginInlineTool_RequiresConfirmation(t *testing.T) {
	tool := pluginInlineTool{name: "example:lookup"}
	if !tool.RequiresConfirmation(nil) {
		t.Error("plugin inline tool must require confirmation before running its script")
	}
}

// TestToolEnabled_LegacyColonKeyFallback guards migration compatibility: a
// config written before tool names were namespaced as "server__tool" may
// still disable a tool by its old "server:tool" key. toolEnabled must
// reconstruct and check that legacy form before falling back further to
// the bare tool name.
func TestToolEnabled_LegacyColonKeyFallback(t *testing.T) {
	enabledTools := map[string]bool{"myserver:mytool": false}

	if toolEnabled(enabledTools, "myserver__mytool") {
		t.Error("expected the namespaced name to resolve via the legacy colon key and report disabled")
	}

	// A namespaced-key entry still takes priority over the legacy form.
	enabledTools["other__tool"] = true
	enabledTools["other:tool"] = false
	if !toolEnabled(enabledTools, "other__tool") {
		t.Error("expected the exact namespaced key to win over the legacy colon key")
	}

	// Unrelated tools still default to enabled.
	if !toolEnabled(enabledTools, "unrelated__tool") {
		t.Error("expected an unconfigured tool to default to enabled")
	}
}

// TestToolEnabled_BareNameFallback guards compatibility with configs
// written before tool names were namespaced at all (e.g. "list_files":
// false), which must still disable a namespaced MCP tool name via
// common.BareToolName's fallback. A namespaced-key entry still takes
// priority over the bare-name form.
func TestToolEnabled_BareNameFallback(t *testing.T) {
	if toolEnabled(map[string]bool{"list_files": false}, "graph-rag__list_files") {
		t.Fatal("legacy bare-name setting did not disable a namespaced MCP tool")
	}
	enabledTools := map[string]bool{"list_files": false, "graph-rag__list_files": true}
	if !toolEnabled(enabledTools, "graph-rag__list_files") {
		t.Fatal("namespaced setting did not override the bare-name setting")
	}
}

// writeTestSession creates a flat session in the injected sessions directory:
// <dir>/<id>.json (history) and <dir>/<id>.meta.json. It returns both paths.
// An optional workingDir argument records the session's working directory.
func writeTestSession(t *testing.T, sessionsDir, id string, workingDir ...string) (metaPath, historyPath string) {
	t.Helper()

	historyPath = filepath.Join(sessionsDir, id+".json")
	if err := session.SaveHistory(historyPath, []client.ChatMessage{
		{Role: "user", Content: client.TextContent("hello")},
	}); err != nil {
		t.Fatalf("SaveHistory(%s): %v", id, err)
	}

	meta := session.SessionMeta{
		ID:           id,
		Title:        "Test session " + id,
		CreatedAt:    time.Now(),
		LastUpdated:  time.Now(),
		HistoryPath:  historyPath,
		MessageCount: 1,
	}
	if len(workingDir) > 0 {
		meta.WorkingDir = workingDir[0]
	}
	if err := session.SaveSessionMeta(meta); err != nil {
		t.Fatalf("SaveSessionMeta(%s): %v", id, err)
	}

	return filepath.Join(sessionsDir, id+".meta.json"), historyPath
}

// injectSessionDir points session.SessionDir at a temp dir for the test's duration.
func injectSessionDir(t *testing.T) string {
	t.Helper()

	tmp := t.TempDir()
	oldDir := session.SessionDir
	session.SessionDir = func() (string, error) { return tmp, nil }
	t.Cleanup(func() { session.SessionDir = oldDir })

	return tmp
}

func assertFileGone(t *testing.T, path string) {
	t.Helper()
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("expected %s to be removed, but it still exists", path)
	}
}

func assertFileExists(t *testing.T, path string) {
	t.Helper()
	if _, err := os.Stat(path); err != nil {
		t.Fatalf("expected %s to still exist: %v", path, err)
	}
}

// captureTestStderr runs fn while redirecting os.Stderr to a pipe and returns
// everything written during fn. Used to pin that warnings reach stderr and
// that the session-not-found path does not print there twice.
func captureTestStderr(t *testing.T, fn func()) string {
	t.Helper()

	orig := os.Stderr
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatalf("pipe: %v", err)
	}
	os.Stderr = w
	done := make(chan []byte, 1)
	go func() {
		buf, _ := io.ReadAll(r)
		done <- buf
	}()
	fn()
	_ = w.Close()
	os.Stderr = orig
	return string(<-done)
}

func TestHandleSessionDelete_RemovesSubagentFolder(t *testing.T) {
	tmp := injectSessionDir(t)

	metaA, historyA := writeTestSession(t, tmp, "session-20250101-123456")
	// Session A also has the hierarchical subagent history folder.
	folderA := filepath.Join(tmp, "session-20250101-123456")
	subagentsDir := filepath.Join(folderA, "subagents")
	if err := os.MkdirAll(subagentsDir, 0700); err != nil {
		t.Fatalf("creating subagent dir: %v", err)
	}
	if err := os.WriteFile(filepath.Join(subagentsDir, "researcher-subagent-0.json"), []byte("[]"), 0600); err != nil {
		t.Fatalf("writing subagent history: %v", err)
	}

	metaB, historyB := writeTestSession(t, tmp, "session-20250102-999999")

	if err := handleSessionDelete("session-20250101-123456"); err != nil {
		t.Fatalf("handleSessionDelete() = %v, want nil", err)
	}

	// Session A: meta, history, and the entire subagent folder are all gone.
	assertFileGone(t, metaA)
	assertFileGone(t, historyA)
	assertFileGone(t, folderA)

	// Session B is untouched.
	assertFileExists(t, metaB)
	assertFileExists(t, historyB)
}

func TestHandleSessionDelete_LegacyFlatSession(t *testing.T) {
	tmp := injectSessionDir(t)

	metaC, historyC := writeTestSession(t, tmp, "session-20250103-000000")

	if err := handleSessionDelete("session-20250103-000000"); err != nil {
		t.Fatalf("handleSessionDelete() = %v, want nil", err)
	}

	assertFileGone(t, metaC)
	assertFileGone(t, historyC)
}

// TestHandleSessionDelete_MissingHistoryFileIsNotAnError guards the case that
// used to kill the process: an already-missing history file must count as
// success, and the meta file (the index entry) must still be removed.
func TestHandleSessionDelete_MissingHistoryFileIsNotAnError(t *testing.T) {
	tmp := injectSessionDir(t)

	const id = "session-20250104-000000"
	metaD, historyD := writeTestSession(t, tmp, id)
	if err := os.Remove(historyD); err != nil {
		t.Fatalf("removing history file: %v", err)
	}

	if err := handleSessionDelete(id); err != nil {
		t.Fatalf("handleSessionDelete() = %v, want nil when the history file is already gone", err)
	}

	assertFileGone(t, metaD)
}

// TestHandleSessionDelete_FolderRemovalErrorWarnsAndContinues guards that an
// undeletable session folder does not make the whole session undeletable: the
// folder removal itself fails — RemoveSessionFolder's own SessionDir lookup is
// stubbed to error, so this does not depend on directory permissions and also
// runs when the test process is root — while the history and meta deletions
// still run, the failure is a warning on stderr, and the call reports success
// so the exit code stays 0.
func TestHandleSessionDelete_FolderRemovalErrorWarnsAndContinues(t *testing.T) {
	tmp := injectSessionDir(t)

	const id = "session-20250107-000000"
	metaPath, historyPath := writeTestSession(t, tmp, id)

	// Match on the caller rather than counting calls, so the stub breaks only
	// the folder removal and leaves the other SessionDir lookups (meta load,
	// meta path) working.
	session.SessionDir = func() (string, error) {
		if pc, _, _, ok := runtime.Caller(1); ok {
			if fn := runtime.FuncForPC(pc); fn != nil && strings.HasSuffix(fn.Name(), "session.RemoveSessionFolder") {
				return "", errors.New("injected session dir failure")
			}
		}
		return tmp, nil
	}

	stderr := captureTestStderr(t, func() {
		if err := handleSessionDelete(id); err != nil {
			t.Errorf("handleSessionDelete() = %v, want nil: an undeletable session folder must only warn", err)
		}
	})

	if !strings.Contains(stderr, "Warning: Failed to delete session folder:") {
		t.Errorf("stderr = %q, want a warning that the session folder could not be deleted", stderr)
	}

	// History and meta are gone even though the folder removal failed.
	assertFileGone(t, historyPath)
	assertFileGone(t, metaPath)
}

// TestHandleSessionDelete_UnknownSessionReturnsError guards that an unknown ID
// is reported to the caller as an error instead of exiting the process: the
// test completing at all is the assertion that nothing called os.Exit. It also
// pins that the not-found path leaves stderr to the caller's "Error: " line
// instead of printing its own copy.
func TestHandleSessionDelete_UnknownSessionReturnsError(t *testing.T) {
	injectSessionDir(t)

	stderr := captureTestStderr(t, func() {
		err := handleSessionDelete("does-not-exist")
		if err == nil {
			t.Fatal(`handleSessionDelete("does-not-exist") = nil, want an error for an unknown session`)
		}
		if got, want := err.Error(), "session not found: does-not-exist"; got != want {
			t.Errorf("handleSessionDelete() error = %q, want %q", got, want)
		}
	})

	if strings.Contains(stderr, "Session not found") {
		t.Errorf("stderr = %q, want no duplicate not-found line: the caller prints \"Error: <err>\"", stderr)
	}
}

// TestResolveContinueSession_ReturnsGlobalLatest guards the --continue
// resolution rule: pick the most recently updated session overall, regardless
// of which project directory it was started in — even when the working
// directory belongs to a different project. Project-scoped resume is
// --continue-project's job.
func TestResolveContinueSession_ReturnsGlobalLatest(t *testing.T) {
	tmp := injectSessionDir(t)

	// os.Getwd needs real directories, so the "projects" live inside the temp area.
	projA := filepath.Join(tmp, "proj-a")
	projB := filepath.Join(tmp, "proj-b")
	if err := os.MkdirAll(projA, 0700); err != nil {
		t.Fatalf("creating proj-a: %v", err)
	}
	if err := os.MkdirAll(projB, 0700); err != nil {
		t.Fatalf("creating proj-b: %v", err)
	}

	_, metaA1 := writeTestSession(t, tmp, "session-20250101-100000", projA)
	_, metaA2 := writeTestSession(t, tmp, "session-20250102-100000", projA)
	_, metaB1 := writeTestSession(t, tmp, "session-20250103-100000", projB)

	// The helper writes all three back-to-back; pin the meta mtimes so the
	// ordering is deterministic. The /proj-b session is the global newest.
	base := time.Now().Add(-time.Hour)
	for i, metaPath := range []string{metaA1, metaA2, metaB1} {
		at := base.Add(time.Duration(i) * time.Hour)
		if err := os.Chtimes(metaPath, at, at); err != nil {
			t.Fatalf("Chtimes(%s): %v", metaPath, err)
		}
	}

	// Run from proj-a even though the newest session belongs to proj-b:
	// --continue must ignore the current directory entirely.
	t.Chdir(projA)

	meta, err := resolveContinueSession()
	if err != nil {
		t.Fatalf("resolveContinueSession(): %v", err)
	}
	if meta == nil {
		t.Fatal("resolveContinueSession() returned nil, want the globally newest session")
	}
	if meta.ID != "session-20250103-100000" {
		t.Errorf("resolveContinueSession() = %q, want session-20250103-100000 (globally newest session, regardless of directory)", meta.ID)
	}
}

// TestResolveContinueSession_NoMatchReturnsNil guards the empty case: with no
// saved sessions at all, --continue resolves to (nil, nil) rather than an
// error.
func TestResolveContinueSession_NoMatchReturnsNil(t *testing.T) {
	injectSessionDir(t)

	empty := t.TempDir()
	t.Chdir(empty)

	meta, err := resolveContinueSession()
	if err != nil {
		t.Fatalf("resolveContinueSession(): %v", err)
	}
	if meta != nil {
		t.Fatalf("resolveContinueSession() = %+v, want nil when no sessions exist", meta)
	}
}

func TestDeriveEffectiveSessionID(t *testing.T) {
	tests := []struct {
		name        string
		historyPath string
		want        string
	}{
		{
			name:        "plain session history file",
			historyPath: "session-20260815-123456.json",
			want:        "session-20260815-123456",
		},
		{
			name:        "full path uses base name",
			historyPath: "/tmp/sessions/session-abc.json",
			want:        "session-abc",
		},
		{
			name:        "parent directory reference",
			historyPath: "..",
			want:        "",
		},
		{
			name:        "full path ending in parent directory",
			historyPath: "/some/dir/..",
			want:        "",
		},
		{
			name:        "current directory reference",
			historyPath: ".",
			want:        "",
		},
		{
			name:        "json suffix only",
			historyPath: ".json",
			want:        "",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := deriveEffectiveSessionID(tt.historyPath); got != tt.want {
				t.Errorf("deriveEffectiveSessionID(%q) = %q, want %q", tt.historyPath, got, tt.want)
			}
		})
	}
}

func TestRegisterSpawnToolPointsBashAtSpawnTool(t *testing.T) {
	enabledTools := map[string]bool{"bash": true, "read_file": true}
	for _, tc := range []struct {
		batch bool
		want  string
	}{{false, "spawn_subagent"}, {true, "spawn_subagents"}} {
		c := client.NewClient(client.Config{BaseURL: "http://localhost:0"})
		sess, _, _ := buildRegistries(c, "", nil, "", false, enabledTools, nil, nil, nil, false)
		registerSpawnTool(sess, true, false, tc.batch, tool.SpawnSubagentTool{}, tool.SpawnSubagentsTool{})
		sh, ok := sess.Registry.Get("bash").(*tool.ShellTool)
		if !ok {
			t.Fatalf("batch=%v: bash not registered as *tool.ShellTool", tc.batch)
		}
		if sh.SpawnTool != tc.want {
			t.Errorf("batch=%v: SpawnTool = %q, want %q", tc.batch, sh.SpawnTool, tc.want)
		}
	}

	// Subagents off: no spawn tool, so no delegation hint.
	c := client.NewClient(client.Config{BaseURL: "http://localhost:0"})
	sess, _, _ := buildRegistries(c, "", nil, "", false, enabledTools, nil, nil, nil, false)
	registerSpawnTool(sess, false, false, false, tool.SpawnSubagentTool{}, tool.SpawnSubagentsTool{})
	if sh, ok := sess.Registry.Get("bash").(*tool.ShellTool); !ok || sh.SpawnTool != "" {
		t.Errorf("expected bash without SpawnTool when subagents are off, got %+v", sh)
	}
}

func TestInjectSubagentsSection(t *testing.T) {
	roster := "- `coder` (async): Writes code.\n- `researcher` (async): Reads code."
	section := "## Available Subagents\n" + roster
	tests := []struct {
		name    string
		prompt  string
		enabled bool
		want    string
	}{
		{"built-in placeholder replaced in place", "A\n\n${{SUBAGENTS}}\n\nB", true, "A\n\n" + section + "\n\nB"},
		{"custom prompt gets it appended", "You are a helpful assistant.", true, "You are a helpful assistant.\n\n" + section + "\n"},
		{"custom prompt trailing newlines trimmed", "Hi\n\n\n", true, "Hi\n\n" + section + "\n"},
		{"empty prompt", "", true, section + "\n"},
		{"disabled removes placeholder", "A\n\n${{SUBAGENTS}}\n\nB", false, "A\n\n\n\nB"},
		{"disabled leaves custom prompt alone", "You are a helpful assistant.", false, "You are a helpful assistant."},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := injectSubagentsSection(tt.prompt, roster, tt.enabled); got != tt.want {
				t.Fatalf("got %q, want %q", got, tt.want)
			}
		})
	}
}

func TestValidateSuppressThinkingWords(t *testing.T) {
	tests := []struct {
		name                  string
		suppressThinkingWords bool
		orchestratorModel     string
		subagentModel         string
		appConfig             *appconfig.Config
		wantErr               bool
	}{
		{
			name:                  "flag disabled with different models is allowed",
			suppressThinkingWords: false,
			orchestratorModel:     "model-a",
			subagentModel:         "model-b",
			appConfig:             nil,
			wantErr:               false,
		},
		{
			name:                  "flag enabled with same model and no config is allowed",
			suppressThinkingWords: true,
			orchestratorModel:     "model-a",
			subagentModel:         "model-a",
			appConfig:             nil,
			wantErr:               false,
		},
		{
			name:                  "flag enabled with different default subagent model fails",
			suppressThinkingWords: true,
			orchestratorModel:     "model-a",
			subagentModel:         "model-b",
			appConfig:             nil,
			wantErr:               true,
		},
		{
			name:                  "flag enabled with differing per-agent model fails",
			suppressThinkingWords: true,
			orchestratorModel:     "model-a",
			subagentModel:         "model-a",
			appConfig: &appconfig.Config{
				Models: []appconfig.ModelSetting{
					{ID: "coder-model", Model: "model-c"},
				},
				AgentModels: map[string]string{
					"coder": "coder-model",
				},
			},
			wantErr: true,
		},
		{
			name:                  "flag enabled with matching per-agent model succeeds",
			suppressThinkingWords: true,
			orchestratorModel:     "model-a",
			subagentModel:         "model-a",
			appConfig: &appconfig.Config{
				Models: []appconfig.ModelSetting{
					{ID: "coder-model", Model: "model-a"},
				},
				AgentModels: map[string]string{
					"coder": "coder-model",
				},
			},
			wantErr: false,
		},
		{
			// Regression for #167: agent_models-only setups leave the
			// default subagent model unset, but no subagent uses it.
			name:                  "flag enabled with every subagent routed to the orchestrator model ignores unset default",
			suppressThinkingWords: true,
			orchestratorModel:     "model-a",
			subagentModel:         "",
			appConfig:             allSubagentsRoutedConfig("model-a"),
			wantErr:               false,
		},
		{
			name:                  "flag enabled with every subagent routed to another model fails",
			suppressThinkingWords: true,
			orchestratorModel:     "model-a",
			subagentModel:         "",
			appConfig:             allSubagentsRoutedConfig("model-b"),
			wantErr:               true,
		},
		{
			name:                  "flag enabled with an unrouted subagent still checks the default model",
			suppressThinkingWords: true,
			orchestratorModel:     "model-a",
			subagentModel:         "",
			appConfig: &appconfig.Config{
				Models: []appconfig.ModelSetting{
					{ID: "coder-model", Model: "model-a"},
				},
				AgentModels: map[string]string{
					"coder": "coder-model",
				},
			},
			wantErr: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := validateSuppressThinkingWords(tt.suppressThinkingWords, tt.orchestratorModel, tt.subagentModel, tt.appConfig, nil)
			if (err != nil) != tt.wantErr {
				t.Errorf("validateSuppressThinkingWords() error = %v, wantErr %v", err, tt.wantErr)
			}
		})
	}

	t.Run("custom subagent frontmatter model mismatch fails", func(t *testing.T) {
		reg := subagent.NewRegistry([]subagent.Spec{
			{Name: "reviewer", Description: "Reviews", Model: "fast", SystemPrompt: "Review"},
		}, nil)
		cfg := &appconfig.Config{
			Models: []appconfig.ModelSetting{
				{ID: "fast", Model: "model-b"},
			},
		}
		if err := validateSuppressThinkingWords(true, "model-a", "model-a", cfg, reg); err == nil {
			t.Errorf("expected mismatch error for custom subagent frontmatter model")
		}
	})
}

// allSubagentsRoutedConfig routes the orchestrator and every built-in
// subagent through agent_models to model, as in an agent_models-only setup.
func allSubagentsRoutedConfig(model string) *appconfig.Config {
	cfg := &appconfig.Config{
		Models:      []appconfig.ModelSetting{{ID: "routed", Model: model}},
		AgentModels: map[string]string{"orchestrator": "routed"},
	}
	builtIns, _ := subagent.BuiltInSpecs()
	for _, sub := range builtIns {
		cfg.AgentModels[sub.Name] = "routed"
	}
	return cfg
}

func TestRoutedSubagentGetsSubagentBias(t *testing.T) {
	tests := []struct {
		name                  string
		routedModel           string
		defaultSubagentModel  string
		orchestratorModel     string
		suppressThinkingWords bool
		want                  bool
	}{
		{"matches default subagent model", "model-a", "model-a", "model-b", false, true},
		{"differs from default subagent model without suppression", "model-a", "", "model-a", false, false},
		{"agent_models-only setup with suppression gets the bias", "model-a", "", "model-a", true, true},
		{"different model with suppression gets no bias", "model-c", "", "model-a", true, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := routedSubagentGetsSubagentBias(tt.routedModel, tt.defaultSubagentModel, tt.orchestratorModel, tt.suppressThinkingWords)
			if got != tt.want {
				t.Errorf("routedSubagentGetsSubagentBias() = %v, want %v", got, tt.want)
			}
		})
	}
}

// sandboxUserConfigDir points the user-level config dir (and therefore the
// user-level skills dir pathutil.LateSkillsDir) at an empty temp dir so skill
// discovery does not depend on the machine the tests run on.
func sandboxUserConfigDir(t *testing.T) string {
	t.Helper()
	tmp := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", tmp)
	t.Setenv("APPDATA", tmp)
	if runtime.GOOS != "windows" {
		t.Setenv("HOME", tmp)
	}
	return tmp
}

func TestPlannerLimitOrchestratorRegistryHasNoBuiltinTools(t *testing.T) {
	sandboxUserConfigDir(t)

	enabledTools := map[string]bool{
		"read_file":                 true,
		"search_content":            true,
		"find_files":                true,
		"bash":                      true,
		"write_file":                true,
		"target_edit":               true,
		"write_implementation_plan": true,
		"create_todos":              true,
		"list_todos":                true,
		"finish_todo":               true,
	}

	c := client.NewClient(client.Config{BaseURL: "http://localhost:0"})
	sess, _, _ := buildRegistries(c, "", nil, "", false, enabledTools, map[string]common.ExternalTool{}, nil, nil, true)
	registerSpawnTool(sess, false, true, false, tool.SpawnSubagentTool{}, tool.SpawnSubagentsTool{})

	plannerTools := []string{"write_implementation_plan", "create_todos", "list_todos", "finish_todo"}
	for _, registered := range sess.Registry.All() {
		name := registered.Name()
		isPlannerTool := false
		for _, toolName := range plannerTools {
			if name == toolName {
				isPlannerTool = true
			}
		}
		if name != "activate_skill" && name != "skill_read_reference" && name != "spawn_subagent" && !isPlannerTool {
			t.Errorf("tool %q must not be registered for the planner-limited orchestrator", name)
		}
	}
	for _, toolName := range plannerTools {
		if sess.Registry.Get(toolName) == nil {
			t.Errorf("planner tool %q must be registered for the planner-limited orchestrator", toolName)
		}
	}

	if len(discoveredSkillTools(t)) > 0 {
		for _, name := range []string{"activate_skill", "skill_read_reference"} {
			if sess.Registry.Get(name) == nil {
				t.Errorf("skill tool %q must be registered for the planner-limited orchestrator", name)
			}
		}
	}
}

type fakeTool struct {
	name   string
	output string
}

func (f fakeTool) Name() string                { return f.name }
func (f fakeTool) Description() string         { return "fake tool" }
func (f fakeTool) Parameters() json.RawMessage { return json.RawMessage(`{"type":"object"}`) }
func (f fakeTool) Execute(ctx context.Context, args json.RawMessage) (string, error) {
	return f.output, nil
}
func (f fakeTool) RequiresConfirmation(args json.RawMessage) bool { return false }
func (f fakeTool) CallString(args json.RawMessage) string         { return "" }

// ToolSource mirrors mcp.ToolAdapter: fakeTool stands in for MCP tools, which
// subagent allowlists match through the `mcp:` origin.
func (f fakeTool) ToolSource() string { return "mcp" }

func discoveredSkillTools(t *testing.T) map[string]bool {
	t.Helper()
	skillDirs := []string{}
	if userSkillsDir, err := pathutil.LateSkillsDir(); err == nil {
		skillDirs = append(skillDirs, userSkillsDir)
	}
	skillDirs = append(skillDirs, pathutil.LateProjectSkillsDir())
	skills, _ := skill.DiscoverSkills(skillDirs)
	if len(skills) == 0 {
		return nil
	}
	return map[string]bool{"activate_skill": true, "skill_read_reference": true}
}

func assertExactToolSet(t *testing.T, reg *tool.Registry, expected map[string]bool) {
	t.Helper()
	for _, tl := range reg.All() {
		if !expected[tl.Name()] {
			t.Errorf("tool %q must not be registered", tl.Name())
		}
	}
	for name := range expected {
		if reg.Get(name) == nil {
			t.Errorf("tool %q must be registered", name)
		}
	}
}

func writeTestSkill(t *testing.T, projectDir, name, script string) {
	t.Helper()
	skillDir := filepath.Join(projectDir, ".late", "skills", name)
	if err := os.MkdirAll(filepath.Join(skillDir, "scripts"), 0755); err != nil {
		t.Fatalf("MkdirAll(%s): %v", filepath.Join(skillDir, "scripts"), err)
	}
	skillFile := filepath.Join(skillDir, "SKILL.md")
	content := fmt.Sprintf("---\nname: %s\ndescription: test skill\n---\nSkill %s instructions.\n", name, name)
	if err := os.WriteFile(skillFile, []byte(content), 0644); err != nil {
		t.Fatalf("WriteFile(%s): %v", skillFile, err)
	}
	scriptPath := filepath.Join(skillDir, "scripts", script)
	if err := os.WriteFile(scriptPath, []byte("#!/bin/sh\necho "+name+"_ran\n"), 0755); err != nil {
		t.Fatalf("WriteFile(%s): %v", scriptPath, err)
	}
}

func TestPlannerLimitOrchestratorRegistryExactToolSet(t *testing.T) {
	sandboxUserConfigDir(t)

	enabledTools := map[string]bool{
		"read_file":                 true,
		"search_content":            true,
		"find_files":                true,
		"bash":                      true,
		"write_file":                true,
		"target_edit":               true,
		"write_implementation_plan": true,
		"create_todos":              true,
		"list_todos":                true,
		"finish_todo":               true,
	}

	c := client.NewClient(client.Config{BaseURL: "http://localhost:0"})
	sess, _, _ := buildRegistries(c, "", nil, "", false, enabledTools, map[string]common.ExternalTool{}, nil, nil, true)
	registerSpawnTool(sess, false, true, false, tool.SpawnSubagentTool{}, tool.SpawnSubagentsTool{})

	expected := map[string]bool{
		"write_implementation_plan": true,
		"create_todos":              true,
		"list_todos":                true,
		"finish_todo":               true,
		"spawn_subagent":            true,
	}
	for name := range discoveredSkillTools(t) {
		expected[name] = true
	}
	assertExactToolSet(t, sess.Registry, expected)

	for _, tl := range sess.Registry.All() {
		switch tl.(type) {
		case *mcp.ToolAdapter, tool.ExternalBinaryTool, pluginInlineTool:
			t.Errorf("tool %q of type %T must not be registered for the planner-limited orchestrator", tl.Name(), tl)
		}
	}
}

func TestPlannerLimitOrchestratorHiddenToolsUnreachable(t *testing.T) {
	sandboxUserConfigDir(t)

	enabledTools := map[string]bool{
		"bash":                      true,
		"write_file":                true,
		"target_edit":               true,
		"write_implementation_plan": true,
	}

	c := client.NewClient(client.Config{BaseURL: "http://localhost:0"})
	sess, subagentRegistry, _ := buildRegistries(c, "", nil, "", false, enabledTools, map[string]common.ExternalTool{},
		[]tool.Tool{fakeTool{name: "graph-rag__list_files", output: "mcp_ok"}},
		[]pluginInlineTool{{name: "plugin_inline", runner: func(ctx context.Context, call client.ToolCall) (string, error) { return "inline_ok", nil }}},
		true)
	registerSpawnTool(sess, false, true, false, tool.SpawnSubagentTool{}, tool.SpawnSubagentsTool{})
	// Registered directly on the subagent registry (rather than via enabledExternalTools) to exercise the direct-registration path with an explicit binary path in planner mode.
	subagentRegistry.Register(tool.NewExternalBinaryTool("external_binary", "/bin/true", "external binary"))

	ctx := context.Background()
	if _, err := subagentRegistry.Get("external_binary").Execute(ctx, json.RawMessage(`{}`)); err != nil {
		t.Fatalf("external tool registered only in the subagent registry failed to execute: %v", err)
	}

	hiddenToolNames := []string{"bash", "write_file", "target_edit", "external_binary", "plugin_inline", "graph-rag__list_files"}
	for _, name := range hiddenToolNames {
		if sess.Registry.Get(name) != nil {
			t.Fatalf("tool %q must not be in the planner-limited orchestrator registry", name)
		}
		if _, err := sess.ExecuteTool(ctx, client.ToolCall{
			ID:       "call_1",
			Function: client.FunctionCall{Name: name, Arguments: `{}`},
		}); err == nil {
			t.Fatalf("tool %q must not be executable from the planner-limited orchestrator session", name)
		}
	}
}

func TestPlannerLimitForcesSpawnSubagentWhenSubagentsDisabled(t *testing.T) {
	c := client.NewClient(client.Config{BaseURL: "http://localhost:0"})
	sess := session.New(c, "", nil, "", false)
	registerSpawnTool(sess, false, true, false, tool.SpawnSubagentTool{}, tool.SpawnSubagentsTool{})

	if sess.Registry.Get("spawn_subagent") == nil {
		t.Fatal("spawn_subagent must be registered for the planner-limited orchestrator even when --enable-subagents is off")
	}
	spawnDef := false
	for _, def := range sess.GetToolDefinitions() {
		if def.Function.Name == "spawn_subagent" {
			spawnDef = true
		}
	}
	if !spawnDef {
		t.Fatal("spawn_subagent must be advertised in the planner-limited orchestrator tool definitions even when --enable-subagents is off")
	}

	sessBatch := session.New(c, "", nil, "", false)
	registerSpawnTool(sessBatch, false, true, true, tool.SpawnSubagentTool{}, tool.SpawnSubagentsTool{})
	if sessBatch.Registry.Get("spawn_subagents") == nil {
		t.Fatal("spawn_subagents must be registered for the planner-limited orchestrator when batch spawning is enabled")
	}
}

func TestFlagOffOrchestratorAndSubagentToolSetsUnchanged(t *testing.T) {
	sandboxUserConfigDir(t)
	tmp := t.TempDir()
	t.Chdir(tmp)
	writeTestSkill(t, tmp, "deepskill", "run.sh")

	enabledTools := map[string]bool{
		"read_file":                 true,
		"search_content":            true,
		"find_files":                true,
		"bash":                      true,
		"write_file":                true,
		"target_edit":               true,
		"write_implementation_plan": true,
		"create_todos":              true,
		"list_todos":                true,
		"finish_todo":               true,
	}
	externalTools := map[string]common.ExternalTool{
		"external_binary": {Path: "/bin/true"},
	}
	inlineTool := pluginInlineTool{
		name:   "plugin_inline",
		runner: func(ctx context.Context, call client.ToolCall) (string, error) { return "inline_ok", nil },
	}

	c := client.NewClient(client.Config{BaseURL: "http://localhost:0"})
	sess, subagentRegistry, _ := buildRegistries(c, "", nil, "", false, enabledTools, externalTools, nil, []pluginInlineTool{inlineTool}, false)
	registerSpawnTool(sess, true, false, false, tool.SpawnSubagentTool{}, tool.SpawnSubagentsTool{})

	ctx := context.Background()
	if _, err := sess.ExecuteTool(ctx, client.ToolCall{
		ID:       "call_1",
		Function: client.FunctionCall{Name: "activate_skill", Arguments: `{"name":"deepskill"}`},
	}); err != nil {
		t.Fatalf("activate_skill: %v", err)
	}

	expectedRoot := map[string]bool{
		"read_file":                 true,
		"search_content":            true,
		"find_files":                true,
		"bash":                      true,
		"write_implementation_plan": true,
		"create_todos":              true,
		"list_todos":                true,
		"finish_todo":               true,
		"external_binary":           true,
		"plugin_inline":             true,
		"spawn_subagent":            true,
		"skill_deepskill_run_sh":    true,
	}
	for name := range discoveredSkillTools(t) {
		expectedRoot[name] = true
	}
	assertExactToolSet(t, sess.Registry, expectedRoot)

	mockSession := session.New(c, filepath.Join(tmp, "mock-session.json"), nil, "mock system prompt", true)
	parent := orchestrator.NewBaseOrchestrator(common.MainAgentID, mockSession, nil, 10)
	child, err := agent.NewSubagentOrchestrator(c, "test goal", nil, "coder", enabledTools, false, false, 10, "", false, parent, nil, subagentRegistry)
	if err != nil {
		t.Fatalf("NewSubagentOrchestrator: %v", err)
	}
	childBase, ok := child.(*orchestrator.BaseOrchestrator)
	if !ok {
		t.Fatalf("Expected BaseOrchestrator, got %T", child)
	}

	expectedChild := map[string]bool{
		"read_file":              true,
		"search_content":         true,
		"find_files":             true,
		"bash":                   true,
		"write_file":             true,
		"target_edit":            true,
		"external_binary":        true,
		"plugin_inline":          true,
		"skill_deepskill_run_sh": true,
	}
	for name := range discoveredSkillTools(t) {
		expectedChild[name] = true
	}
	assertExactToolSet(t, childBase.Registry(), expectedChild)
}

func TestPlannerLimitChildOfFilteredParentSeesAllInheritedTools(t *testing.T) {
	sandboxUserConfigDir(t)

	enabledTools := map[string]bool{
		"read_file":                 true,
		"search_content":            true,
		"find_files":                true,
		"bash":                      true,
		"write_file":                true,
		"target_edit":               true,
		"write_implementation_plan": true,
		"create_todos":              true,
		"list_todos":                true,
		"finish_todo":               true,
	}

	c := client.NewClient(client.Config{BaseURL: "http://localhost:0"})
	sess, subagentRegistry, _ := buildRegistries(c, "", nil, "", false, enabledTools, map[string]common.ExternalTool{
		"external_binary": {Path: "/bin/true"},
	}, []tool.Tool{fakeTool{name: "graph-rag__list_files", output: "mcp_ok"}}, []pluginInlineTool{{
		name:   "plugin_inline",
		runner: func(ctx context.Context, call client.ToolCall) (string, error) { return "inline_ok", nil },
	}}, true)
	registerSpawnTool(sess, false, true, false, tool.SpawnSubagentTool{}, tool.SpawnSubagentsTool{})

	for _, name := range []string{"external_binary", "plugin_inline", "graph-rag__list_files"} {
		if sess.Registry.Get(name) != nil {
			t.Fatalf("tool %q must not be in the planner-limited orchestrator registry", name)
		}
	}

	mockSession := session.New(c, filepath.Join(t.TempDir(), "mock-session.json"), nil, "mock system prompt", true)
	parent := orchestrator.NewBaseOrchestrator(common.MainAgentID, mockSession, nil, 10)
	child, err := agent.NewSubagentOrchestrator(c, "test goal", nil, "coder", enabledTools, false, false, 10, "", false, parent, nil, subagentRegistry)
	if err != nil {
		t.Fatalf("NewSubagentOrchestrator: %v", err)
	}
	childBase, ok := child.(*orchestrator.BaseOrchestrator)
	if !ok {
		t.Fatalf("Expected BaseOrchestrator, got %T", child)
	}
	childSess := childBase.Session()

	for _, name := range []string{"read_file", "search_content", "find_files", "bash", "write_file", "target_edit", "external_binary", "plugin_inline", "graph-rag__list_files"} {
		if childSess.Registry.Get(name) == nil {
			t.Fatalf("child of the filtered parent must see tool %q", name)
		}
	}

	ctx := context.Background()
	if _, err := childSess.ExecuteTool(ctx, client.ToolCall{
		ID:       "call_1",
		Function: client.FunctionCall{Name: "external_binary", Arguments: `{}`},
	}); err != nil {
		t.Fatalf("child must execute the inherited external tool: %v", err)
	}
	if out, err := childSess.ExecuteTool(ctx, client.ToolCall{
		ID:       "call_2",
		Function: client.FunctionCall{Name: "plugin_inline", Arguments: `{}`},
	}); err != nil {
		t.Fatalf("child must execute the inherited inline tool: %v", err)
	} else if out != "inline_ok" {
		t.Fatalf("inline tool output = %q, want inline_ok", out)
	}
	if out, err := childSess.ExecuteTool(ctx, client.ToolCall{
		ID:       "call_3",
		Function: client.FunctionCall{Name: "graph-rag__list_files", Arguments: `{}`},
	}); err != nil {
		t.Fatalf("child must execute the inherited MCP tool: %v", err)
	} else if out != "mcp_ok" {
		t.Fatalf("MCP tool output = %q, want mcp_ok", out)
	}
}

func TestPlannerLimitSkillActivationReachesSubagentRegistryAndChild(t *testing.T) {
	sandboxUserConfigDir(t)
	tmp := t.TempDir()
	t.Chdir(tmp)
	writeTestSkill(t, tmp, "deepskill", "run.sh")

	enabledTools := map[string]bool{
		"bash":                      true,
		"write_file":                true,
		"target_edit":               true,
		"write_implementation_plan": true,
		"create_todos":              true,
		"list_todos":                true,
		"finish_todo":               true,
	}

	c := client.NewClient(client.Config{BaseURL: "http://localhost:0"})
	sess, subagentRegistry, _ := buildRegistries(c, "", nil, "", false, enabledTools, map[string]common.ExternalTool{}, nil, nil, true)
	registerSpawnTool(sess, false, true, false, tool.SpawnSubagentTool{}, tool.SpawnSubagentsTool{})

	ctx := context.Background()
	if out, err := sess.ExecuteTool(ctx, client.ToolCall{
		ID:       "call_1",
		Function: client.FunctionCall{Name: "activate_skill", Arguments: `{"name":"deepskill"}`},
	}); err != nil {
		t.Fatalf("activate_skill: %v", err)
	} else if !strings.Contains(out, "activated") {
		t.Fatalf("activate_skill output = %q, want the skill activation message", out)
	}

	const scriptName = "skill_deepskill_run_sh"
	if sess.Registry.Get(scriptName) == nil {
		t.Fatalf("activated skill script %q must be in the orchestrator registry", scriptName)
	}
	if subagentRegistry.Get(scriptName) == nil {
		t.Fatalf("activated skill script %q must be in the subagent registry", scriptName)
	}
	if out, err := sess.ExecuteTool(ctx, client.ToolCall{
		ID:       "call_2",
		Function: client.FunctionCall{Name: scriptName, Arguments: `{}`},
	}); err != nil {
		t.Fatalf("orchestrator must execute the activated skill script: %v", err)
	} else if strings.TrimSpace(out) != "deepskill_ran" {
		t.Fatalf("skill script output = %q, want deepskill_ran", out)
	}

	mockSession := session.New(c, filepath.Join(tmp, "mock-session.json"), nil, "mock system prompt", true)
	parent := orchestrator.NewBaseOrchestrator(common.MainAgentID, mockSession, nil, 10)
	child, err := agent.NewSubagentOrchestrator(c, "test goal", nil, "coder", enabledTools, false, false, 10, "", false, parent, nil, subagentRegistry)
	if err != nil {
		t.Fatalf("NewSubagentOrchestrator: %v", err)
	}
	childBase, ok := child.(*orchestrator.BaseOrchestrator)
	if !ok {
		t.Fatalf("Expected BaseOrchestrator, got %T", child)
	}
	if childBase.Registry().Get(scriptName) == nil {
		t.Fatalf("child spawned after skill activation must inherit %q", scriptName)
	}
	if out, err := childBase.Session().ExecuteTool(ctx, client.ToolCall{
		ID:       "call_3",
		Function: client.FunctionCall{Name: scriptName, Arguments: `{}`},
	}); err != nil {
		t.Fatalf("child must execute the inherited skill script: %v", err)
	} else if strings.TrimSpace(out) != "deepskill_ran" {
		t.Fatalf("child skill script output = %q, want deepskill_ran", out)
	}
}

func TestBuildMiddlewares_SubagentInheritsPluginHooks(t *testing.T) {
	c := client.NewClient(client.Config{BaseURL: "http://localhost:9931"})
	parentSess := session.New(c, "", nil, "parent prompt", false)
	parent := orchestrator.NewBaseOrchestrator("parent", parentSess, nil, 10)

	child, err := agent.NewSubagentOrchestrator(c, "subagent goal", nil, "coder", map[string]bool{"bash": true}, false, false, 10, "", false, parent, nil, nil)
	if err != nil {
		t.Fatalf("NewSubagentOrchestrator: %v", err)
	}

	// 1. Without plugins: 1 middleware (TUI confirmation)
	mwsNoPlugin := buildMiddlewares(nil, nil, child.Registry())
	if len(mwsNoPlugin) != 1 {
		t.Fatalf("expected 1 middleware without plugins, got %d", len(mwsNoPlugin))
	}

	// 2. With plugins declaring onToolCall and onToolResult: 3 middlewares
	pm := plugin.NewPluginManager(t.TempDir())
	pm.Add(&plugin.InstalledPlugin{
		Name:    "test-plugin",
		Enabled: true,
		Path:    t.TempDir(),
		Late: &plugin.LateManifest{
			Hooks: &plugin.LateHooksManifest{
				OnToolCall:   []string{"hook.sh"},
				OnToolResult: []string{"hook.sh"},
			},
		},
	})

	mwsWithPlugin := buildMiddlewares(pm, nil, child.Registry())
	if len(mwsWithPlugin) != 3 {
		t.Fatalf("expected 3 middlewares with plugins (onToolCall + confirm + onToolResult), got %d", len(mwsWithPlugin))
	}

	// 3. SetMiddlewares on the child subagent orchestrator
	child.SetMiddlewares(mwsWithPlugin)
	if len(child.Middlewares()) != 3 {
		t.Fatalf("expected child to have 3 middlewares attached, got %d", len(child.Middlewares()))
	}
}

func TestRunBootstrap_DynamicLogitBias(t *testing.T) {
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/props":
			w.Header().Set("Content-Type", "application/json")
			json.NewEncoder(w).Encode(map[string]any{
				"default_generation_settings": map[string]any{
					"n_ctx": 4096,
				},
			})
		case "/tokenize":
			var req struct {
				Content string `json:"content"`
			}
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			if req.Content == " Wait" {
				json.NewEncoder(w).Encode(map[string]any{"tokens": []int{13428}})
			} else {
				json.NewEncoder(w).Encode(map[string]any{"tokens": []int{100, 200}})
			}
		default:
			http.NotFound(w, r)
		}
	}))
	defer ts.Close()

	explicitUser := map[string]int{"999": 50}
	explicitSub := map[string]int{"888": -50}

	c := client.NewClient(client.Config{
		BaseURL:   ts.URL,
		LogitBias: explicitUser,
	})
	subagentClient := client.NewClient(client.Config{
		BaseURL:   ts.URL,
		LogitBias: explicitSub,
	})

	sess := session.New(c, "", nil, "prompt", false)

	// Run bootstrap with suppressThinkingWords enabled
	bootstrapReady := make(chan struct{})
	runBootstrap(nil, nil, nil, c, subagentClient, sess, nil, nil, nil, nil, true, false, explicitUser, explicitSub, "", bootstrapReady)

	if !c.IsLlamaCPP() {
		t.Fatalf("expected c to be detected as llama.cpp")
	}

	cBiases := c.LogitBias()
	if cBiases["13428"] != -100 {
		t.Errorf("expected dynamic thinking bias 13428: -100 in c, got %v", cBiases["13428"])
	}
	if cBiases["999"] != 50 {
		t.Errorf("expected explicit user bias 999: 50 in c, got %v", cBiases["999"])
	}

	subBiases := subagentClient.LogitBias()
	if subBiases["13428"] != -100 {
		t.Errorf("expected dynamic thinking bias 13428: -100 in subagentClient, got %v", subBiases["13428"])
	}
	if subBiases["888"] != -50 {
		t.Errorf("expected explicit subagent bias 888: -50 in subagentClient, got %v", subBiases["888"])
	}
	if _, ok := subBiases["999"]; ok {
		t.Errorf("user bias 999 bled into subagentClient: %v", subBiases)
	}
}

// TestPermissionFlagUsageRendersWithoutValueName guards the -h output of
// -ask-for-user-approval: its usage string must contain no back-quoted word,
// because flag.UnquoteUsage turns the first back-quoted word into the flag's
// value name and PrintDefaults would then render the boolean flag as taking
// an argument (e.g. "-ask-for-user-approval something"), wrongly implying the
// value is passed on the CLI.
func TestPermissionFlagUsageRendersWithoutValueName(t *testing.T) {
	// -ask-for-user-approval's usage string is the package-level
	// askForUserApprovalUsage const, single-sourced with the flag
	// registration in main().
	fs := flag.NewFlagSet("usage-test", flag.ContinueOnError)
	fs.Bool("ask-for-user-approval", false, askForUserApprovalUsage)
	if strings.ContainsRune(askForUserApprovalUsage, '`') {
		t.Fatalf("ask-for-user-approval usage must not contain backquotes (flag.UnquoteUsage would render the quoted word as the flag's value name): %q", askForUserApprovalUsage)
	}
	name, _ := flag.UnquoteUsage(fs.Lookup("ask-for-user-approval"))
	if name != "" {
		t.Errorf("expected no rendered value name for this boolean flag, got %q (help would show -ask-for-user-approval %s)", name, name)
	}
}

func TestOrchestratorPromptSingleVsBatchSections(t *testing.T) {
	raw, err := assets.PromptsFS.ReadFile("prompts/instruction-orchestrator.md")
	if err != nil {
		t.Fatalf("ReadFile(instruction-orchestrator.md) error = %v", err)
	}

	// Render with the same marker passes, in the same order, as main():
	// batch, single, planner, default, then ReplacePlaceholders. Like main(),
	// only ${{MAX_ASYNC_SUBAGENTS}} is substituted; ${{CWD}} may stay as-is.
	render := func(batch, planner bool) string {
		s := common.ApplyOptionalSection(string(raw), "batch", batch)
		s = common.ApplyOptionalSection(s, "single", !batch)
		s = common.ApplyOptionalSection(s, "planner", planner)
		s = common.ApplyOptionalSection(s, "default", !planner)
		return common.ReplacePlaceholders(s, map[string]string{
			"${{MAX_ASYNC_SUBAGENTS}}": "4",
		})
	}

	leakedMarkers := []string{
		"<!-- batch -->", "<!-- /batch -->",
		"<!-- single -->", "<!-- /single -->",
		"<!-- planner -->", "<!-- /planner -->",
		"<!-- default -->", "<!-- /default -->",
	}
	defaultVariants := []string{
		"Perform targeted file reads, directory listings, and searches to verify",
		"make sure to read it first",
		"after potentially reading an `AGENTS.md`",
	}
	plannerVariants := []string{
		"You have no direct file, shell, search, or external/MCP tool access",
		"because you cannot read files yourself",
	}

	for _, c := range []struct {
		name    string
		batch   bool
		planner bool
	}{
		{name: "batch/default", batch: true, planner: false},
		{name: "batch/planner", batch: true, planner: true},
		{name: "single/default", batch: false, planner: false},
		{name: "single/planner", batch: false, planner: true},
	} {
		prompt := render(c.batch, c.planner)

		for _, marker := range leakedMarkers {
			if strings.Contains(prompt, marker) {
				t.Errorf("%s prompt leaked section marker %q", c.name, marker)
			}
		}
		if strings.Contains(prompt, "## Planner Mode") {
			t.Errorf("%s prompt must not contain %q (the appended tail section is gone)", c.name, "## Planner Mode")
		}

		if c.batch {
			if !strings.Contains(prompt, "`spawn_subagents`") {
				t.Errorf("%s prompt missing `spawn_subagents`", c.name)
			}
			if strings.Contains(prompt, "`spawn_subagent`") {
				t.Errorf("%s prompt must not mention singular `spawn_subagent`", c.name)
			}
			if strings.Contains(prompt, "batch_spawn_subagents") {
				t.Errorf("%s prompt must not mention legacy batch_spawn_subagents", c.name)
			}
		} else {
			if !strings.Contains(prompt, "`spawn_subagent`") {
				t.Errorf("%s prompt missing `spawn_subagent`", c.name)
			}
			if strings.Contains(prompt, "`spawn_subagents`") {
				t.Errorf("%s prompt must not mention `spawn_subagents`", c.name)
			}
		}

		wantDefault := !c.planner
		for _, variant := range defaultVariants {
			if strings.Contains(prompt, variant) != wantDefault {
				t.Errorf("%s prompt: contains %q = %v, want %v", c.name, variant, strings.Contains(prompt, variant), wantDefault)
			}
		}
		for _, variant := range plannerVariants {
			if strings.Contains(prompt, variant) == wantDefault {
				t.Errorf("%s prompt: contains %q = %v, want %v", c.name, variant, strings.Contains(prompt, variant), !wantDefault)
			}
		}
	}
}

func registryShellTool(t *testing.T, reg *tool.Registry) *tool.ShellTool {
	t.Helper()
	tl := reg.Get("bash")
	if tl == nil {
		return nil
	}
	shell, ok := tl.(*tool.ShellTool)
	if !ok {
		t.Fatalf("registered tool %q is %T, want *tool.ShellTool", tl.Name(), tl)
	}
	return shell
}

func TestSubagentRegistryShellToolRoleSubagent(t *testing.T) {
	sandboxUserConfigDir(t)
	enabledTools := map[string]bool{
		"read_file":                 true,
		"bash":                      true,
		"write_file":                true,
		"target_edit":               true,
		"write_implementation_plan": true,
		"create_todos":              true,
		"list_todos":                true,
		"finish_todo":               true,
	}

	for _, limitPlanner := range []bool{true, false} {
		c := client.NewClient(client.Config{BaseURL: "http://localhost:0"})
		sess, subagentRegistry, _ := buildRegistries(c, "", nil, "", false, enabledTools, map[string]common.ExternalTool{}, nil, nil, limitPlanner)
		registerSpawnTool(sess, false, limitPlanner, false, tool.SpawnSubagentTool{}, tool.SpawnSubagentsTool{})

		if shell := registryShellTool(t, subagentRegistry); shell != nil {
			if shell.Role != "Subagent" {
				t.Errorf("subagent registry shell tool role = %q, want Subagent", shell.Role)
			}
			desc := shell.Description()
			if !strings.Contains(desc, "as Subagent") {
				t.Errorf("subagent registry shell tool description = %q, want it to contain %q", desc, "as Subagent")
			}
			if strings.Contains(desc, "as Orchestrator") {
				t.Errorf("subagent registry shell tool description = %q, want no %q", desc, "as Orchestrator")
			}
		}

		if limitPlanner {
			continue
		}

		shell := registryShellTool(t, sess.Registry)
		if shell == nil {
			t.Fatal("orchestrator session registry must register the shell tool when bash is enabled")
		}
		if shell.Role != "Orchestrator" {
			t.Errorf("orchestrator session shell tool role = %q, want Orchestrator", shell.Role)
		}
	}
}

// TestBuildRegistriesReadFileDescriptionFollowsVision guards the last wiring
// seam of the vision probe: buildRegistries must hand read_file a live
// capability probe in BOTH registries main() publishes — the orchestrator
// session registry (probed through the session's client, so a /model switch
// is honoured) and the shared subagent registry (probed through the root
// client, since that registry has no session of its own). There is no /props
// server behind BaseURL, so EnableImages is the only vision input: the
// true/false rows cannot both pass vacuously.
func TestBuildRegistriesReadFileDescriptionFollowsVision(t *testing.T) {
	// Assert on the cap-bearing substring, derived from the constant, so a
	// wording tweak in one place does not freeze the full sentence in three
	// packages.
	wantSub := fmt.Sprintf("up to %d images", common.MaxImagesPerSession)

	cases := []struct {
		name         string
		enableImages bool
	}{
		{name: "vision enabled", enableImages: true},
		{name: "vision disabled", enableImages: false},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			sandboxUserConfigDir(t)

			c := client.NewClient(client.Config{BaseURL: "http://localhost:0", EnableImages: tc.enableImages})
			if got := c.SupportsVision(); got != tc.enableImages {
				t.Fatalf("fixture client SupportsVision() = %v, want %v", got, tc.enableImages)
			}

			sess, subagentRegistry, _ := buildRegistries(
				c,
				filepath.Join(t.TempDir(), "session-x.json"),
				nil,  // history
				"",   // systemPrompt
				true, // useTools
				map[string]bool{"read_file": true},
				nil, // enabledExternalTools
				nil, // mcpTools
				nil, // inlineTools
				false,
			)

			registries := []struct {
				name string
				reg  *tool.Registry
			}{
				{"orchestrator session registry", sess.Registry},
				{"shared subagent registry", subagentRegistry},
			}
			for _, r := range registries {
				readFile := r.reg.Get("read_file")
				if readFile == nil {
					t.Fatalf("%s: expected read_file to be registered", r.name)
				}
				desc := readFile.Description()
				if got := strings.Contains(desc, wantSub); got != tc.enableImages {
					t.Errorf("%s: read_file description contains the image cap substring %q = %v, want %v (description: %q)", r.name, wantSub, got, tc.enableImages, desc)
				}
			}
		})
	}
}
