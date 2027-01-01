package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"late/internal/client"
	"late/internal/common"
	"late/internal/orchestrator"
	"late/internal/session"
	"late/internal/subagent"
	"late/internal/tool"
)

// TestNewSubagentOrchestratorWithGemmaThinking verifies that the gemmaThinking
// parameter correctly prepends the <|think|> token to the system prompt
func TestNewSubagentOrchestratorWithGemmaThinking(t *testing.T) {
	// Create a mock client
	cfg := client.Config{BaseURL: "http://localhost:9931"}
	c := client.NewClient(cfg)

	// Create a mock parent session. Spawning a subagent reserves the parent's
	// next child sequence via NextChildID → UpdateSubagentSeq, which persists
	// the parent's .meta.json sidecar into the sessions dir — redirect the
	// sessions dir to a temp dir so nothing lands in the real user dir.
	tmp := t.TempDir()
	setSessionDirForTest(t, tmp)

	mockHistoryPath := filepath.Join(tmp, "mock-session.json")
	mockHistory := []client.ChatMessage{}
	mockSession := session.New(c, mockHistoryPath, mockHistory, "mock system prompt", true)
	parent := orchestrator.NewBaseOrchestrator("parent", mockSession, nil, 100)

	// Test with gemmaThinking = true
	enabledTools := map[string]bool{"bash": true}
	child, err := NewSubagentOrchestrator(
		c,
		"test goal",
		[]string{},
		"coder",
		enabledTools,
		false, // injectCWD
		true,  // gemmaThinking
		100,   // maxTurns
		"",    // parentSessionID
		false, // saveSubagentHistory
		parent,
		nil, // messenger
		nil, // subagentRegistry
	)

	if err != nil {
		t.Fatalf("Failed to create subagent orchestrator: %v", err)
	}

	// Get the session from the child orchestrator
	childBase, ok := child.(*orchestrator.BaseOrchestrator)
	if !ok {
		t.Fatalf("Expected BaseOrchestrator, got %T", child)
	}

	sess := childBase.Session()

	// Check that the system prompt has the <|think|> prefix
	systemPrompt := sess.SystemPrompt()
	if !strings.HasPrefix(systemPrompt, "<|think|>") {
		t.Errorf("Expected system prompt to start with '<|think|>', got: %s", systemPrompt[:min(50, len(systemPrompt))]+"...")
	}

	// Test with gemmaThinking = false
	child2, err := NewSubagentOrchestrator(
		c,
		"test goal",
		[]string{},
		"coder",
		enabledTools,
		false, // injectCWD
		false, // gemmaThinking
		100,   // maxTurns
		"",    // parentSessionID
		false, // saveSubagentHistory
		parent,
		nil, // messenger
		nil, // subagentRegistry
	)

	if err != nil {
		t.Fatalf("Failed to create subagent orchestrator: %v", err)
	}

	childBase2, ok := child2.(*orchestrator.BaseOrchestrator)
	if !ok {
		t.Fatalf("Expected BaseOrchestrator, got %T", child2)
	}

	sess2 := childBase2.Session()

	// Check that the system prompt does NOT have the <|think|> prefix
	systemPrompt2 := sess2.SystemPrompt()
	if strings.HasPrefix(systemPrompt2, "<|think|>") {
		t.Errorf("Expected system prompt NOT to start with '<|think|>', got: %s", systemPrompt2[:min(50, len(systemPrompt2))]+"...")
	}
}

// TestNewSubagentOrchestratorGemmaThinkingWithCWD verifies that gemmaThinking
// works correctly together with injectCWD
func TestNewSubagentOrchestratorGemmaThinkingWithCWD(t *testing.T) {
	cfg := client.Config{BaseURL: "http://localhost:9931"}
	c := client.NewClient(cfg)

	// Spawning a subagent persists the parent's .meta.json sidecar (see
	// TestNewSubagentOrchestratorWithGemmaThinking) — redirect the sessions
	// dir to a temp dir.
	tmp := t.TempDir()
	setSessionDirForTest(t, tmp)

	// Create a mock parent session
	mockHistoryPath := filepath.Join(tmp, "mock-session.json")
	mockHistory := []client.ChatMessage{}
	mockSession := session.New(c, mockHistoryPath, mockHistory, "mock system prompt", true)
	parent := orchestrator.NewBaseOrchestrator("parent", mockSession, nil, 100)

	enabledTools := map[string]bool{"bash": true}
	child, err := NewSubagentOrchestrator(
		c,
		"test goal",
		[]string{},
		"coder",
		enabledTools,
		true,  // injectCWD
		true,  // gemmaThinking
		100,   // maxTurns
		"",    // parentSessionID
		false, // saveSubagentHistory
		parent,
		nil, // messenger
		nil, // subagentRegistry
	)

	if err != nil {
		t.Fatalf("Failed to create subagent orchestrator: %v", err)
	}

	childBase, ok := child.(*orchestrator.BaseOrchestrator)
	if !ok {
		t.Fatalf("Expected BaseOrchestrator, got %T", child)
	}

	sess := childBase.Session()
	systemPrompt := sess.SystemPrompt()

	// Verify <|think|> is at the very beginning
	if !strings.HasPrefix(systemPrompt, "<|think|>") {
		t.Errorf("Expected system prompt to start with '<|think|>'")
	}

	// Verify ${{CWD}} was replaced with actual CWD
	cwd, err := os.Getwd()
	if err != nil {
		t.Fatalf("Failed to get CWD: %v", err)
	}

	if !strings.Contains(systemPrompt, cwd) {
		t.Errorf("Expected system prompt to contain CWD '%s'", cwd)
	}
}

func min(a, b int) int {
	if a < b {
		return a
	}
	return b
}

// TestNewSubagentOrchestratorID verifies that the created subagent ID contains its agent type
func TestNewSubagentOrchestratorID(t *testing.T) {
	// Spawning a subagent persists the parent's .meta.json sidecar (see
	// TestNewSubagentOrchestratorWithGemmaThinking) — redirect the sessions
	// dir to a temp dir.
	tmp := t.TempDir()
	setSessionDirForTest(t, tmp)

	cfg := client.Config{BaseURL: "http://localhost:9931"}
	c := client.NewClient(cfg)
	mockSession := session.New(c, filepath.Join(tmp, "mock-session.json"), []client.ChatMessage{}, "mock system prompt", true)
	parent := orchestrator.NewBaseOrchestrator("parent", mockSession, nil, 100)

	child, err := NewSubagentOrchestrator(
		c,
		"test goal",
		[]string{},
		"coder",
		map[string]bool{"bash": true},
		false,
		false,
		100,
		"",
		false,
		parent,
		nil,
		nil,
	)
	if err != nil {
		t.Fatalf("Failed to create subagent: %v", err)
	}

	if !strings.Contains(child.ID(), "coder") {
		t.Errorf("Expected child ID to contain 'coder', got %s", child.ID())
	}
}

// TestNewSubagentOrchestrator_ConcurrentSpawn is the FR2 regression test:
// concurrent spawns against a shared parent must never mint duplicate child IDs.
func TestNewSubagentOrchestrator_ConcurrentSpawn(t *testing.T) {
	// Each spawn persists the parent's .meta.json sidecar (see
	// TestNewSubagentOrchestratorWithGemmaThinking) — 16 concurrent spawns
	// would hammer the real sessions dir without the redirect.
	tmp := t.TempDir()
	setSessionDirForTest(t, tmp)

	cfg := client.Config{BaseURL: "http://localhost:9931"}
	c := client.NewClient(cfg)

	// Create a shared mock parent session and orchestrator
	mockSession := session.New(c, filepath.Join(tmp, "mock-session.json"), []client.ChatMessage{}, "mock system prompt", true)
	parent := orchestrator.NewBaseOrchestrator("parent", mockSession, nil, 10)

	const numSpawn = 16
	var wg sync.WaitGroup
	var mu sync.Mutex
	ids := make([]string, 0, numSpawn)

	for i := 0; i < numSpawn; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()

			child, err := NewSubagentOrchestrator(
				c,
				"goal",
				nil,
				"researcher",
				map[string]bool{}, // enabledTools
				false,             // injectCWD
				false,             // gemmaThinking
				10,                // maxTurns
				"",                // parentSessionID
				false,             // saveSubagentHistory
				parent,
				nil, // messenger
				nil, // subagentRegistry
			)
			if err != nil {
				t.Errorf("Failed to create subagent orchestrator: %v", err)
				return
			}

			mu.Lock()
			ids = append(ids, child.ID())
			mu.Unlock()
		}()
	}
	wg.Wait()

	if len(ids) != numSpawn {
		t.Fatalf("Expected %d spawned orchestrators, got %d", numSpawn, len(ids))
	}

	// Assert all IDs are unique (no collisions)
	seen := make(map[string]bool, numSpawn)
	for _, id := range ids {
		if seen[id] {
			t.Errorf("Duplicate child ID minted by concurrent spawns: %s", id)
		}
		seen[id] = true
	}

	if n := len(parent.Children()); n != numSpawn {
		t.Errorf("Expected parent to have %d children, got %d", numSpawn, n)
	}
}

// setSessionDirForTest points session.SessionDir at dir for the duration of
// the test, restoring the previous value on cleanup.
func setSessionDirForTest(t *testing.T, dir string) {
	t.Helper()
	oldDir := session.SessionDir
	session.SessionDir = func() (string, error) { return dir, nil }
	t.Cleanup(func() { session.SessionDir = oldDir })
}

// walkRegularFiles returns the paths of all regular files under root.
func walkRegularFiles(t *testing.T, root string) []string {
	t.Helper()
	var files []string
	err := filepath.Walk(root, func(path string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		if info.Mode().IsRegular() {
			files = append(files, path)
		}
		return nil
	})
	if err != nil {
		t.Fatalf("Failed to walk %s: %v", root, err)
	}
	return files
}

// TestNewSubagentOrchestrator_PersistsWhenOptedIn verifies that with
// saveSubagentHistory=true the subagent's initial goal message is persisted to
// <SessionDir()>/<parentSessionID>/subagents/<childID>.json, and that subagent
// sessions never write a .meta.json sidecar.
func TestNewSubagentOrchestrator_PersistsWhenOptedIn(t *testing.T) {
	tmp := t.TempDir()
	setSessionDirForTest(t, tmp)

	cfg := client.Config{BaseURL: "http://localhost:9931"}
	c := client.NewClient(cfg)

	mockSession := session.New(c, "/tmp/mock-session.json", []client.ChatMessage{}, "mock system prompt", true)
	parent := orchestrator.NewBaseOrchestrator("parent", mockSession, nil, 10)

	const goal = "persist me"
	_, err := NewSubagentOrchestrator(
		c,
		goal,
		[]string{},
		"researcher",
		map[string]bool{}, // enabledTools
		false,             // injectCWD
		false,             // gemmaThinking
		10,                // maxTurns
		"session-test",    // parentSessionID
		true,              // saveSubagentHistory
		parent,
		nil, // messenger
		nil, // subagentRegistry
	)
	if err != nil {
		t.Fatalf("Failed to create subagent orchestrator: %v", err)
	}

	historyPath := filepath.Join(tmp, "session-test", "subagents", "researcher-subagent-0.json")
	if _, err := os.Stat(historyPath); err != nil {
		t.Fatalf("Expected subagent history file %s to exist: %v", historyPath, err)
	}

	data, err := os.ReadFile(historyPath)
	if err != nil {
		t.Fatalf("Failed to read subagent history file: %v", err)
	}

	var msgs []client.ChatMessage
	if err := json.Unmarshal(data, &msgs); err != nil {
		t.Fatalf("Failed to unmarshal subagent history file: %v", err)
	}
	if len(msgs) < 1 {
		t.Fatalf("Expected at least 1 message in subagent history, got %d", len(msgs))
	}

	foundGoal := false
	for _, msg := range msgs {
		if strings.Contains(msg.Content.String(), goal) {
			foundGoal = true
			break
		}
	}
	if !foundGoal {
		t.Errorf("Expected a message containing goal %q, got %d messages", goal, len(msgs))
	}
	if strings.HasSuffix(msgs[0].Content.String(), "\n") {
		t.Errorf("Initial goal message should not have trailing newlines, got: %q", msgs[0].Content.String())
	}

	// The parent sequence reservation writes its root metadata sidecar. Subagent
	// sessions themselves must never write nested .meta.json sidecars.
	rootMetaPath := filepath.Join(tmp, "mock-session.meta.json")
	for _, f := range walkRegularFiles(t, tmp) {
		if strings.HasSuffix(f, ".meta.json") && f != rootMetaPath {
			t.Errorf("Unexpected .meta.json file written by subagent session: %s", f)
		}
	}
}

// TestNewSubagentOrchestrator_RejectsUnsafeParentSessionID verifies that an
// unsafe parentSessionID (e.g. "..") is rejected at history path resolution
// before anything is written to the session directory (defense in depth;
// Phase 2 makes this unreachable from production).
func TestNewSubagentOrchestrator_RejectsUnsafeParentSessionID(t *testing.T) {
	tmp := t.TempDir()
	setSessionDirForTest(t, tmp)

	cfg := client.Config{BaseURL: "http://localhost:9931"}
	c := client.NewClient(cfg)

	mockSession := session.New(c, "/tmp/mock-session.json", []client.ChatMessage{}, "mock system prompt", true)
	parent := orchestrator.NewBaseOrchestrator("parent", mockSession, nil, 10)

	const goal = "persist me"
	_, err := NewSubagentOrchestrator(
		c,
		goal,
		[]string{},
		"coder",
		map[string]bool{}, // enabledTools
		false,             // injectCWD
		false,             // gemmaThinking
		10,                // maxTurns
		"..",              // parentSessionID
		true,              // saveSubagentHistory
		parent,
		nil, // messenger
		nil, // subagentRegistry
	)
	if err == nil {
		t.Fatalf("Expected error for unsafe parentSessionID, got nil")
	}
	if !strings.Contains(err.Error(), "failed to resolve subagent history path") {
		t.Errorf("Expected error to contain %q, got: %v", "failed to resolve subagent history path", err)
	}

	entries, err := os.ReadDir(tmp)
	if err != nil {
		t.Fatalf("Failed to read temp sessions dir: %v", err)
	}
	if len(entries) != 0 {
		t.Errorf("Expected zero entries in temp sessions dir, got %d: %v", len(entries), entries)
	}
}

// TestNewSubagentOrchestrator_InMemoryByDefault verifies that with
// saveSubagentHistory=false the subagent session is fully in-memory: nothing
// (not even a directory artifact) is written to the session directory.
func TestNewSubagentOrchestrator_InMemoryByDefault(t *testing.T) {
	tmp := t.TempDir()
	setSessionDirForTest(t, tmp)

	cfg := client.Config{BaseURL: "http://localhost:9931"}
	c := client.NewClient(cfg)

	mockSession := session.New(c, "/tmp/mock-session.json", []client.ChatMessage{}, "mock system prompt", true)
	parent := orchestrator.NewBaseOrchestrator("parent", mockSession, nil, 10)

	_, err := NewSubagentOrchestrator(
		c,
		"test goal",
		[]string{},
		"researcher",
		map[string]bool{}, // enabledTools
		false,             // injectCWD
		false,             // gemmaThinking
		10,                // maxTurns
		"session-test",    // parentSessionID
		false,             // saveSubagentHistory
		parent,
		nil, // messenger
		nil, // subagentRegistry
	)
	if err != nil {
		t.Fatalf("Failed to create subagent orchestrator: %v", err)
	}

	rootMetaPath := filepath.Join(tmp, "mock-session.meta.json")
	for _, f := range walkRegularFiles(t, tmp) {
		if f != rootMetaPath {
			t.Errorf("Expected only root metadata when saveSubagentHistory=false, found: %s", f)
		}
	}
}

// TestNewSubagentOrchestrator_SecondSpawnGetsNextID verifies that two spawns
// against the same parent mint distinct child IDs, producing two separate
// history files (no overwrite/collision).
func TestNewSubagentOrchestrator_SecondSpawnGetsNextID(t *testing.T) {
	tmp := t.TempDir()
	setSessionDirForTest(t, tmp)

	cfg := client.Config{BaseURL: "http://localhost:9931"}
	c := client.NewClient(cfg)

	mockSession := session.New(c, "/tmp/mock-session.json", []client.ChatMessage{}, "mock system prompt", true)
	parent := orchestrator.NewBaseOrchestrator("parent", mockSession, nil, 10)

	const goal = "persist me"
	spawn := func() {
		_, err := NewSubagentOrchestrator(
			c,
			goal,
			[]string{},
			"researcher",
			map[string]bool{}, // enabledTools
			false,             // injectCWD
			false,             // gemmaThinking
			10,                // maxTurns
			"session-test",    // parentSessionID
			true,              // saveSubagentHistory
			parent,
			nil, // messenger
			nil, // subagentRegistry
		)
		if err != nil {
			t.Fatalf("Failed to create subagent orchestrator: %v", err)
		}
	}

	spawn()
	spawn()

	subagentsDir := filepath.Join(tmp, "session-test", "subagents")
	for _, name := range []string{"researcher-subagent-0.json", "researcher-subagent-1.json"} {
		p := filepath.Join(subagentsDir, name)
		if _, err := os.Stat(p); err != nil {
			t.Errorf("Expected subagent history file %s to exist: %v", p, err)
		}
	}
}

func TestNewSubagentOrchestrator_ResumedParentUsesNextHistoryPath(t *testing.T) {
	tmp := t.TempDir()
	setSessionDirForTest(t, tmp)

	c := client.NewClient(client.Config{BaseURL: "http://localhost:9931"})
	historyPath := filepath.Join(tmp, "session-test.json")
	saveHistories := true
	parentSession := session.New(c, historyPath, nil, "mock system prompt", true)
	parentSession.SetSubagentMetadata(0, &saveHistories)
	parent := orchestrator.NewBaseOrchestrator("parent", parentSession, nil, 10)

	first, err := NewSubagentOrchestrator(c, "first goal", nil, "researcher", map[string]bool{}, false, false, 10, "session-test", true, parent, nil, nil)
	if err != nil {
		t.Fatalf("first NewSubagentOrchestrator() error = %v", err)
	}
	if first.ID() != "researcher-subagent-0" {
		t.Fatalf("first child ID = %q, want researcher-subagent-0", first.ID())
	}

	firstHistoryPath := filepath.Join(tmp, "session-test", "subagents", "researcher-subagent-0.json")
	firstHistory, err := os.ReadFile(firstHistoryPath)
	if err != nil {
		t.Fatalf("ReadFile(first child history) error = %v", err)
	}

	meta, err := session.LoadSessionMeta("session-test")
	if err != nil {
		t.Fatalf("LoadSessionMeta() error = %v", err)
	}
	resumedSession := session.New(c, historyPath, nil, "mock system prompt", true)
	resumedSession.SetSubagentMetadata(meta.SubagentSeq, meta.SaveSubagentHistories)
	resumedParent := orchestrator.NewBaseOrchestrator("parent", resumedSession, nil, 10)

	second, err := NewSubagentOrchestrator(c, "second goal", nil, "coder", map[string]bool{}, false, false, 10, "session-test", true, resumedParent, nil, nil)
	if err != nil {
		t.Fatalf("resumed NewSubagentOrchestrator() error = %v", err)
	}
	if second.ID() != "coder-subagent-1" {
		t.Errorf("resumed child ID = %q, want coder-subagent-1", second.ID())
	}
	if _, err := os.Stat(filepath.Join(tmp, "session-test", "subagents", "coder-subagent-1.json")); err != nil {
		t.Errorf("second child history was not created: %v", err)
	}
	updatedFirstHistory, err := os.ReadFile(firstHistoryPath)
	if err != nil {
		t.Fatalf("ReadFile(first child history after resume) error = %v", err)
	}
	if string(updatedFirstHistory) != string(firstHistory) {
		t.Error("resumed child creation overwrote the original child history")
	}
}

// TestSubagentRegistryHasNoTodoTools verifies that a spawned subagent NEVER
// receives todo tools in its registry, even when enabledTools includes them.
func TestSubagentRegistryHasNoTodoTools(t *testing.T) {
	// Spawning a subagent persists the parent's .meta.json sidecar (see
	// TestNewSubagentOrchestratorWithGemmaThinking) — redirect the sessions
	// dir to a temp dir.
	tmp := t.TempDir()
	setSessionDirForTest(t, tmp)

	cfg := client.Config{BaseURL: "http://localhost:9931"}
	c := client.NewClient(cfg)

	mockSession := session.New(c, filepath.Join(tmp, "mock-session.json"), []client.ChatMessage{}, "mock system prompt", true)
	parent := orchestrator.NewBaseOrchestrator("parent", mockSession, nil, 100)

	enabledTools := map[string]bool{
		"read_file":    true,
		"create_todos": true,
		"list_todos":   true,
		"finish_todo":  true,
	}

	child, err := NewSubagentOrchestrator(
		c,
		"test goal",
		[]string{},
		"coder",
		enabledTools,
		false,
		false,
		100,
		"",
		false,
		parent,
		nil,
		nil,
	)
	if err != nil {
		t.Fatalf("Failed to create subagent orchestrator: %v", err)
	}

	childBase, ok := child.(*orchestrator.BaseOrchestrator)
	if !ok {
		t.Fatalf("Expected BaseOrchestrator, got %T", child)
	}

	sess := childBase.Session()

	if sess.Registry.Get("create_todos") != nil {
		t.Fatalf("expected subagent registry to NOT contain create_todos")
	}
	if sess.Registry.Get("list_todos") != nil {
		t.Fatalf("expected subagent registry to NOT contain list_todos")
	}
	if sess.Registry.Get("finish_todo") != nil {
		t.Fatalf("expected subagent registry to NOT contain finish_todo")
	}
	if sess.Registry.Get("read_file") == nil {
		t.Fatalf("expected subagent registry to contain read_file")
	}
}

func TestSubagentRegistryDoesNotInheritSpawnTools(t *testing.T) {
	tmp := t.TempDir()
	setSessionDirForTest(t, tmp)

	c := client.NewClient(client.Config{BaseURL: "http://localhost:9931"})
	mockSession := session.New(c, filepath.Join(tmp, "mock-session.json"), []client.ChatMessage{}, "mock system prompt", true)
	mockSession.Registry.Register(tool.SpawnSubagentTool{})
	mockSession.Registry.Register(tool.SpawnSubagentsTool{})
	parent := orchestrator.NewBaseOrchestrator(common.MainAgentID, mockSession, nil, 100)

	child, err := NewSubagentOrchestrator(
		c,
		"test goal",
		nil,
		"coder",
		map[string]bool{"read_file": true},
		false,
		false,
		100,
		"",
		false,
		parent,
		nil,
		nil,
	)
	if err != nil {
		t.Fatalf("Failed to create subagent orchestrator: %v", err)
	}

	childReg := child.Registry()
	for _, forbidden := range []string{"spawn_subagent", "spawn_subagents", "batch_spawn_subagents"} {
		if childReg.Get(forbidden) != nil {
			t.Fatalf("expected subagent registry NOT to contain %s", forbidden)
		}
	}
}

type stubOriginTool struct {
	name   string
	origin string
}

func (s stubOriginTool) Name() string                                             { return s.name }
func (s stubOriginTool) Description() string                                      { return s.name }
func (s stubOriginTool) Parameters() json.RawMessage                              { return json.RawMessage(`{"type":"object"}`) }
func (s stubOriginTool) Execute(context.Context, json.RawMessage) (string, error) { return "ok", nil }
func (s stubOriginTool) RequiresConfirmation(json.RawMessage) bool                { return false }
func (s stubOriginTool) CallString(json.RawMessage) string                        { return s.name }
func (s stubOriginTool) ToolSource() string                                       { return s.origin }

func TestNewSubagentOrchestratorWithRegistry_StrictToolScoping(t *testing.T) {
	tmp := t.TempDir()
	setSessionDirForTest(t, tmp)

	c := client.NewClient(client.Config{BaseURL: "http://localhost:9931"})
	mockSession := session.New(c, filepath.Join(tmp, "mock-session.json"), []client.ChatMessage{}, "mock system prompt", true)

	// Register parent tools including bash (which reviewer must NOT inherit!), MCP, plugin, external.
	mockSession.Registry.Register(&tool.ShellTool{Role: "Orchestrator"})
	mockSession.Registry.Register(tool.NewReadFileTool())
	mockSession.Registry.Register(tool.WriteImplementationPlanTool{})
	mockSession.Registry.Register(stubOriginTool{name: "foo__query", origin: "mcp"})
	mockSession.Registry.Register(stubOriginTool{name: "bar__ping", origin: "mcp"})
	mockSession.Registry.Register(stubOriginTool{name: "demo__greet", origin: "plugin"})
	mockSession.Registry.Register(stubOriginTool{name: "gofmt", origin: "external"})

	parent := orchestrator.NewBaseOrchestrator(common.MainAgentID, mockSession, nil, 100)

	builtIns, err := subagent.BuiltInSpecs()
	if err != nil {
		t.Fatalf("BuiltInSpecs() error = %v", err)
	}
	specs := append(builtIns,
		subagent.Spec{
			Name:           "reviewer",
			Description:    "Reviews code",
			Tools:          []string{"read_file", "mcp:foo__*"},
			ToolsSpecified: true,
			SystemPrompt:   "Review carefully in ${{CWD}}.",
			Source:         subagent.SourceProject,
		},
		subagent.Spec{
			Name:           "pure-thinker",
			Description:    "No tools",
			Tools:          []string{},
			ToolsSpecified: true,
			SystemPrompt:   "Reason only.",
			Source:         subagent.SourceUser,
		},
		subagent.Spec{
			Name:            "wildcard-no-bash",
			Description:     "All except bash",
			Tools:           []string{"*"},
			ToolsSpecified:  true,
			DisallowedTools: []string{"bash"},
			SystemPrompt:    "No shell.",
			Source:          subagent.SourceUser,
		},
	)
	reg := subagent.NewRegistry(specs, nil)

	enabledTools := map[string]bool{
		"read_file":      true,
		"write_file":     true,
		"target_edit":    true,
		"bash":           true,
		"search_content": true,
		"find_files":     true,
	}

	t.Run("custom reviewer gets exact prompt and strictly scoped tools", func(t *testing.T) {
		child, err := NewSubagentOrchestratorWithRegistry(c, "audit diff", nil, "reviewer", enabledTools, true, false, 50, "", false, parent, nil, reg, mockSession.Registry)
		if err != nil {
			t.Fatalf("NewSubagentOrchestratorWithRegistry() error = %v", err)
		}
		if !strings.HasPrefix(child.ID(), "reviewer-subagent-") {
			t.Errorf("unexpected child ID %q", child.ID())
		}
		if strings.Contains(child.SystemPrompt(), "${{CWD}}") {
			t.Errorf("expected CWD placeholder to be replaced in %q", child.SystemPrompt())
		}

		childReg := child.Registry()
		if childReg.Get("read_file") == nil {
			t.Errorf("expected read_file")
		}
		if childReg.Get("foo__query") == nil {
			t.Errorf("expected mcp foo__query")
		}
		for _, denied := range []string{"bash", "write_file", "bar__ping", "demo__greet", "gofmt", "write_implementation_plan"} {
			if childReg.Get(denied) != nil {
				t.Errorf("reviewer must NOT have tool %q", denied)
			}
		}
	})

	t.Run("explicit empty tools yields zero tools", func(t *testing.T) {
		child, err := NewSubagentOrchestratorWithRegistry(c, "think", nil, "pure-thinker", enabledTools, false, false, 10, "", false, parent, nil, reg, mockSession.Registry)
		if err != nil {
			t.Fatalf("NewSubagentOrchestratorWithRegistry() error = %v", err)
		}
		if all := child.Registry().All(); len(all) != 0 {
			t.Errorf("expected 0 tools for pure-thinker, got %d", len(all))
		}
	})

	t.Run("disallowed_tools strips bash from wildcard", func(t *testing.T) {
		child, err := NewSubagentOrchestratorWithRegistry(c, "edit", nil, "wildcard-no-bash", enabledTools, false, false, 10, "", false, parent, nil, reg, mockSession.Registry)
		if err != nil {
			t.Fatalf("NewSubagentOrchestratorWithRegistry() error = %v", err)
		}
		if child.Registry().Get("bash") != nil {
			t.Errorf("expected bash to be stripped by disallowed_tools")
		}
		if child.Registry().Get("write_file") == nil || child.Registry().Get("foo__query") == nil || child.Registry().Get("gofmt") == nil {
			t.Errorf("expected non-disallowed tools to be available")
		}
	})

	t.Run("built-in coder inherits mcp, plugin, and external tools", func(t *testing.T) {
		child, err := NewSubagentOrchestratorWithRegistry(c, "code", nil, "coder", enabledTools, false, false, 10, "", false, parent, nil, reg, mockSession.Registry)
		if err != nil {
			t.Fatalf("NewSubagentOrchestratorWithRegistry() error = %v", err)
		}
		for _, want := range []string{"read_file", "write_file", "target_edit", "bash", "foo__query", "bar__ping", "demo__greet", "gofmt"} {
			if child.Registry().Get(want) == nil {
				t.Errorf("coder missing expected tool %q", want)
			}
		}
		if child.Registry().Get("write_implementation_plan") != nil {
			t.Errorf("coder must not inherit write_implementation_plan")
		}
	})
}

// newTestSubagentSession builds a subagent session through the real
// NewSubagentOrchestrator path and returns its session. enableImages drives the
// client's vision capability; parentSessionID and enabledTools are passed
// through.
//
// The sessions dir is a per-test t.TempDir pinned via setSessionDirForTest, and
// both it and the child ID minted by the orchestrator are returned alongside the
// session so callers can assert on the on-disk layout.
func newTestSubagentSession(t *testing.T, agentType string, enableImages bool, parentSessionID string, enabledTools map[string]bool) (sess *session.Session, c *client.Client, childID, sessionsDir string) {
	t.Helper()

	sessionsDir = t.TempDir()
	setSessionDirForTest(t, sessionsDir)

	// EnableImages is the vision override; with it false (and no /props server
	// behind BaseURL) the client reports no vision.
	c = client.NewClient(client.Config{BaseURL: "http://localhost:0", EnableImages: enableImages})
	mockSession := session.New(c, filepath.Join(sessionsDir, "mock-session.json"), []client.ChatMessage{}, "mock system prompt", true)
	parent := orchestrator.NewBaseOrchestrator("parent", mockSession, nil, 10)

	child, err := NewSubagentOrchestrator(
		c,
		"test goal",
		[]string{},
		agentType,
		enabledTools,
		false, // injectCWD
		false, // gemmaThinking
		10,    // maxTurns
		parentSessionID,
		false, // saveSubagentHistory
		parent,
		nil, // messenger
		nil, // subagentRegistry
	)
	if err != nil {
		t.Fatalf("Failed to create subagent orchestrator: %v", err)
	}

	childBase, ok := child.(*orchestrator.BaseOrchestrator)
	if !ok {
		t.Fatalf("Expected BaseOrchestrator, got %T", child)
	}
	return childBase.Session(), c, child.ID(), sessionsDir
}

// TestSubagentSessionPinsImagesDirWithoutHistory verifies that a subagent whose
// history is not persisted (saveSubagentHistory=false, the default) still gets
// image storage when a parent session ID is known: the directory is pinned
// under the parent session's folder, so session.RemoveSessionFolder removes it
// together with the rest of the parent.
func TestSubagentSessionPinsImagesDirWithoutHistory(t *testing.T) {
	const parentSessionID = "session-20250101-120000"
	sess, _, childID, sessionsDir := newTestSubagentSession(t, "researcher", false, parentSessionID, map[string]bool{})

	dir, ok := sess.ImagesDir()
	if !ok {
		t.Fatalf("Expected ImagesDir() to report image storage for a subagent with a parent session ID")
	}

	// Never guess the child ID: take it from the orchestrator and cross-check
	// the layout from the returned path itself.
	want := filepath.Join(sessionsDir, parentSessionID, "subagents", childID, "images")
	if dir != want {
		t.Errorf("ImagesDir() = %q, want %q", dir, want)
	}
	if got := filepath.Base(filepath.Dir(dir)); got != childID {
		t.Errorf("child segment of images dir = %q, want %q (dir %q)", got, childID, dir)
	}
	if got := filepath.Base(filepath.Dir(filepath.Dir(dir))); got != "subagents" {
		t.Errorf("expected a %q segment in %q, got %q", "subagents", dir, got)
	}

	// The pinned directory is only a path: PutImage creates it on demand.
	if _, err := os.Stat(dir); err == nil {
		t.Errorf("Expected images dir %s NOT to exist on disk", dir)
	}
}

// TestSubagentSessionWithoutParentHasNoImagesDir verifies that an in-memory
// subagent session (no history path) with no parent session ID has no image
// storage at all, so image attachments are reported as a note instead of
// writing to an unrelated location.
func TestSubagentSessionWithoutParentHasNoImagesDir(t *testing.T) {
	sess, _, _, _ := newTestSubagentSession(t, "researcher", false, "", map[string]bool{})

	if dir, ok := sess.ImagesDir(); ok {
		t.Errorf("Expected no image storage without a parent session ID, got %q", dir)
	}
}

// TestSubagentReadFileDescriptionFollowsVision verifies that the subagent's
// built-in read_file advertises image reading only when the subagent client
// reports vision. This is the subagent counterpart of the main session's probe:
// subagents inherit read_file, so the tool block they send must match their own
// client's capability.
func TestSubagentReadFileDescriptionFollowsVision(t *testing.T) {
	// Assert on the cap-bearing substring, derived from the constant, so a
	// wording tweak in one place does not freeze the full sentence in three
	// packages.
	wantSub := fmt.Sprintf("up to %d images", common.MaxImagesPerSession)

	cases := []struct {
		name         string
		enableImages bool
	}{
		{name: "vision client advertises images", enableImages: true},
		{name: "non-vision client omits images", enableImages: false},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			sess, c, _, _ := newTestSubagentSession(t, "coder", tc.enableImages, "", map[string]bool{"read_file": true})
			if got := c.SupportsVision(); got != tc.enableImages {
				t.Fatalf("fixture client SupportsVision() = %v, want %v", got, tc.enableImages)
			}

			readFile := sess.Registry.Get("read_file")
			if readFile == nil {
				t.Fatalf("Expected the subagent registry to contain read_file")
			}
			desc := readFile.Description()
			if got := strings.Contains(desc, wantSub); got != tc.enableImages {
				t.Errorf("read_file description contains the image cap substring %q = %v, want %v (description: %q)", wantSub, got, tc.enableImages, desc)
			}
		})
	}
}
