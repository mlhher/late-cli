package tui

import (
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"testing"
	"unsafe"

	"late/internal/client"

	tea "charm.land/bubbletea/v2"
)

// useFakeEditor points $EDITOR at a /bin/sh script that overwrites the file
// passed to it with "edited prompt", standing in for an interactive editor.
func useFakeEditor(t *testing.T) {
	t.Helper()
	scriptPath := filepath.Join(t.TempDir(), "fake-editor.sh")
	script := "#!/bin/sh\nprintf 'edited prompt' > \"$1\"\n"
	if err := os.WriteFile(scriptPath, []byte(script), 0o755); err != nil {
		t.Fatalf("write fake editor script: %v", err)
	}
	t.Setenv("EDITOR", scriptPath)
}

// pressKeyForCommand sends a key press to the model and returns the command
// Update produced.
func pressKeyForCommand(m *Model, k tea.Key) tea.Cmd {
	updated, cmd := m.Update(tea.KeyPressMsg(k))
	*m = updated.(Model)
	return cmd
}

// feedMessageToModel delivers a message to the model.
func feedMessageToModel(m *Model, msg tea.Msg) {
	updated, _ := m.Update(msg)
	*m = updated.(Model)
}

// bubbleteaExecParts unwraps the editor process and completion callback that
// tea.ExecProcess packs into bubbletea's unexported execMsg.
func bubbleteaExecParts(msg tea.Msg) (tea.ExecCommand, tea.ExecCallback, bool) {
	messageValue := reflect.ValueOf(msg)
	if messageValue.Kind() != reflect.Struct {
		return nil, nil, false
	}
	addressableCopy := reflect.New(messageValue.Type())
	addressableCopy.Elem().Set(messageValue)
	commandField := addressableCopy.Elem().FieldByName("cmd")
	callbackField := addressableCopy.Elem().FieldByName("fn")
	if !commandField.IsValid() || !callbackField.IsValid() {
		return nil, nil, false
	}
	executable, commandOK := reflect.NewAt(commandField.Type(), unsafe.Pointer(commandField.UnsafeAddr())).
		Elem().Interface().(tea.ExecCommand)
	callback, callbackOK := reflect.NewAt(callbackField.Type(), unsafe.Pointer(callbackField.UnsafeAddr())).
		Elem().Interface().(tea.ExecCallback)
	return executable, callback, commandOK && callbackOK
}

// finishEditorRun executes the editor process and hands its outcome to the
// completion callback, exactly like the bubbletea runtime does.
func finishEditorRun(t *testing.T, executable tea.ExecCommand, callback tea.ExecCallback) tea.Msg {
	t.Helper()
	if err := executable.Run(); err != nil {
		t.Fatalf("fake editor failed to run: %v", err)
	}
	return callback(nil)
}

// runEditorCommand runs the editor process wrapped in command and returns the
// completion message bubbletea would deliver to Update. tea.ExecProcess only
// defers execution to a running Program, so headless tests unpack the wrapped
// command themselves. present() may bundle the editor command with the
// transcript frame tick in a BatchMsg; non-editor members are skipped.
func runEditorCommand(t *testing.T, command tea.Cmd) tea.Msg {
	t.Helper()
	if command == nil {
		t.Fatal("compose flow returned no editor command")
	}
	result := command()
	if batch, isBatch := result.(tea.BatchMsg); isBatch {
		for _, member := range batch {
			executable, callback, ok := bubbleteaExecParts(member())
			if !ok {
				continue
			}
			return finishEditorRun(t, executable, callback)
		}
		t.Fatal("command batch contained no editor process")
	}
	executable, callback, ok := bubbleteaExecParts(result)
	if !ok {
		t.Fatalf("command produced %T, not a bubbletea exec message", result)
	}
	return finishEditorRun(t, executable, callback)
}

func TestRewindCompose_DispatchOpensComposeRewind(t *testing.T) {
	m, _ := menuTestModel(t)
	m.Input.SetValue("/rewind-compose")
	pressKeyForCommand(m, tea.Key{Code: tea.KeyEnter})

	if m.Mode != ViewRewind {
		t.Fatalf("mode = %v, want ViewRewind", m.Mode)
	}
	if !m.RewindCompose {
		t.Fatal("RewindCompose stayed false")
	}
	if m.RewindIndex != len(m.RewindEntries)-1 {
		t.Fatalf("RewindIndex = %d, want %d", m.RewindIndex, len(m.RewindEntries)-1)
	}
	wantEntries := []RewindEntry{
		{Index: 0, Content: "first prompt"},
		{Index: 2, Content: "second prompt"},
	}
	if len(m.RewindEntries) != len(wantEntries) {
		t.Fatalf("entries = %+v, want %+v", m.RewindEntries, wantEntries)
	}
	for i, want := range wantEntries {
		if m.RewindEntries[i] != want {
			t.Errorf("entry %d = %+v, want %+v", i, m.RewindEntries[i], want)
		}
	}
}

func TestRewindCompose_DispatchWaitsForIdleAgent(t *testing.T) {
	m, _ := menuTestModel(t)
	m.GetAgentState(m.Focused.ID()).State = StateThinking
	m.Input.SetValue("/rewind-compose")
	pressKeyForCommand(m, tea.Key{Code: tea.KeyEnter})

	if !m.ToastWarning || m.ToastMessage != "wait until the agent is idle to rewind" {
		t.Fatalf("toast = (%q, warning=%v), want the idle warning", m.ToastMessage, m.ToastWarning)
	}
	if m.Mode != ViewChat {
		t.Fatalf("mode = %v, want ViewChat", m.Mode)
	}
	if len(m.RewindEntries) != 0 {
		t.Fatalf("rewind entries were built while busy: %+v", m.RewindEntries)
	}
}

func TestRewindCompose_DispatchWithoutUserMessages(t *testing.T) {
	m, orch := menuTestModel(t)
	orch.history = []client.ChatMessage{{Role: "assistant", Content: client.TextContent("nothing to rewind")}}
	m.Input.SetValue("/rewind-compose")
	pressKeyForCommand(m, tea.Key{Code: tea.KeyEnter})

	if m.ToastWarning || m.ToastMessage != "no messages to rewind to" {
		t.Fatalf("toast = (%q, warning=%v), want the empty-history toast", m.ToastMessage, m.ToastWarning)
	}
	if m.Mode != ViewChat {
		t.Fatalf("mode = %v, want ViewChat", m.Mode)
	}
	if len(m.RewindEntries) != 0 {
		t.Fatalf("rewind entries = %+v, want none", m.RewindEntries)
	}
}

func TestRewindCompose_PickerEnterOpensEditorWithoutRewinding(t *testing.T) {
	m, orch := menuTestModel(t)
	m.Input.SetValue("/rewind-compose")
	pressKeyForCommand(m, tea.Key{Code: tea.KeyEnter})
	if m.Mode != ViewRewind || !m.RewindCompose {
		t.Fatalf("precondition: mode = %v, RewindCompose = %v", m.Mode, m.RewindCompose)
	}

	editorCommand := pressKeyForCommand(m, tea.Key{Code: tea.KeyEnter})
	if editorCommand == nil {
		t.Fatal("picker Enter in compose mode returned no editor command")
	}
	if len(orch.rewound) != 0 {
		t.Fatalf("rewound = %v, want none before the editor closes", orch.rewound)
	}
	if m.Mode != ViewRewind {
		t.Fatalf("mode = %v, want ViewRewind while the editor is open", m.Mode)
	}
}

func TestRewindCompose_FinishedMessageRewindsWithEditedContent(t *testing.T) {
	m, orch := menuTestModel(t)
	m.Input.SetValue("/rewind-compose")
	pressKeyForCommand(m, tea.Key{Code: tea.KeyEnter})

	feedMessageToModel(m, rewindComposeFinishedMsg{index: 2, content: "edited prompt"})

	if len(orch.rewound) != 1 || orch.rewound[0] != 2 {
		t.Fatalf("rewound = %v, want [2]", orch.rewound)
	}
	if got := m.Input.Value(); got != "edited prompt" {
		t.Fatalf("input = %q, want %q", got, "edited prompt")
	}
	if m.Mode != ViewChat {
		t.Fatalf("mode = %v, want ViewChat", m.Mode)
	}
	if len(m.RewindEntries) != 0 {
		t.Fatalf("rewind entries = %+v, want cleared", m.RewindEntries)
	}
	if len(orch.history) != 2 {
		t.Fatalf("history length = %d, want 2 after truncation", len(orch.history))
	}
}

func TestRewindCompose_FinishedMessageErrorKeepsRewindView(t *testing.T) {
	m, orch := menuTestModel(t)
	m.Input.SetValue("/rewind-compose")
	pressKeyForCommand(m, tea.Key{Code: tea.KeyEnter})

	editorFailure := errors.New("editor exited before saving")
	feedMessageToModel(m, rewindComposeFinishedMsg{err: editorFailure})

	if m.Err == nil || !errors.Is(m.Err, editorFailure) {
		t.Fatalf("m.Err = %v, want %v", m.Err, editorFailure)
	}
	if len(orch.rewound) != 0 {
		t.Fatalf("rewound = %v, want none after an editor failure", orch.rewound)
	}
	if m.Mode != ViewRewind {
		t.Fatalf("mode = %v, want ViewRewind after an editor failure", m.Mode)
	}
}

func TestRewindCompose_EndToEndEditorRewind(t *testing.T) {
	useFakeEditor(t)
	m, orch := menuTestModel(t)

	m.Input.SetValue("/rewind-compose")
	pressKeyForCommand(m, tea.Key{Code: tea.KeyEnter})
	if m.Mode != ViewRewind || !m.RewindCompose {
		t.Fatalf("precondition: mode = %v, RewindCompose = %v", m.Mode, m.RewindCompose)
	}

	editorCommand := pressKeyForCommand(m, tea.Key{Code: tea.KeyEnter})
	completion := runEditorCommand(t, editorCommand)
	feedMessageToModel(m, completion)

	if len(orch.rewound) != 1 || orch.rewound[0] != 2 {
		t.Fatalf("rewound = %v, want [2]", orch.rewound)
	}
	if len(orch.history) != 2 {
		t.Fatalf("history length = %d, want 2 after truncation", len(orch.history))
	}
	if got := m.Input.Value(); got != "edited prompt" {
		t.Fatalf("input = %q, want %q", got, "edited prompt")
	}
	if m.Mode != ViewChat {
		t.Fatalf("mode = %v, want ViewChat", m.Mode)
	}
	if len(m.RewindEntries) != 0 {
		t.Fatalf("rewind entries = %+v, want cleared", m.RewindEntries)
	}
}

func TestRewindCompose_ComposeRegression(t *testing.T) {
	useFakeEditor(t)
	m, orch := menuTestModel(t)

	m.Input.SetValue("/compose original")
	composeCommand := pressKeyForCommand(m, tea.Key{Code: tea.KeyEnter})
	if composeCommand == nil {
		t.Fatal("/compose returned no editor command")
	}
	if got := m.Input.Value(); got != "" {
		t.Fatalf("input = %q while the editor is open, want cleared", got)
	}

	completion := runEditorCommand(t, composeCommand)
	feedMessageToModel(m, completion)

	if got := m.Input.Value(); got != "edited prompt" {
		t.Fatalf("input = %q, want %q", got, "edited prompt")
	}
	if m.Mode != ViewChat {
		t.Fatalf("mode = %v, want ViewChat unchanged", m.Mode)
	}
	if len(orch.rewound) != 0 {
		t.Fatalf("rewound = %v, want none", orch.rewound)
	}
	if len(orch.history) != 3 {
		t.Fatalf("history length = %d, want the untouched 3", len(orch.history))
	}
	if len(m.RewindEntries) != 0 {
		t.Fatalf("rewind entries = %+v, want none", m.RewindEntries)
	}
}
