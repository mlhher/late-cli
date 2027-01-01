package tui

import (
	"context"
	"errors"
	"fmt"
	"late/internal/client"
	"late/internal/common"
	"late/internal/config"
	"late/internal/git"
	"math/rand/v2"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"charm.land/bubbles/v2/spinner"
	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"
)

// StreamMsg is the TUI-wrapper for session stream events
type StreamMsg struct {
	Result common.StreamResult
	Err    error
	Done   bool
}

type clearToastMsg struct{}

const messageHookIndicatorDelay = 400 * time.Millisecond

type composeFinishedMsg struct {
	content string
	err     error
}

type rewindComposeFinishedMsg struct {
	index   int
	content string
	err     error
}

// pluginCommandResultMsg carries the outcome of an asynchronously executed
// plugin slash-command handler. Handlers run off the TUI update loop (a
// slow plugin script must not freeze input and rendering), so the result
// is delivered back as a message.
type pluginCommandResultMsg struct {
	cmd     string // the full input as typed (for plain-prompt fall-through)
	name    string // the slash command name
	output  string
	handled bool
	err     error
}

// messageHookResultMsg carries the outcome of asynchronously running a
// plugin's onMessageSend hooks (PluginManager.HookedMessage). Each hook
// script runs off the TUI update loop — a slow or misbehaving script must
// not freeze input and rendering for up to hookTimeout per hook — so the
// (possibly transformed) message is delivered back as a message and the
// actual submission happens once it arrives. See submitMessage.
type messageHookResultMsg struct {
	target        common.Orchestrator // the agent that was focused when Enter was pressed
	attachedFiles []string
	draft         string // original editor text, for restoration if Submit fails
	input         string // expandedInput, pre-hook (for input-history dedup)
	submitted     string // post-hook text to actually submit
}

// StartPromptMsg submits a prompt as soon as the TUI is ready.
type StartPromptMsg string

// Update handles one message and then lets the info bar's turn timer see
// whether any agent is busy, so it starts and freezes on the exact update in
// which the work begins or ends.
func (m Model) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	next, cmd := m.update(msg)
	if nm, ok := next.(Model); ok {
		nm.turn.observe(nm.hasActiveAgent(), time.Now())
		return nm.autoOpenTodoPane(), cmd
	}
	return next, cmd
}

// autoOpenTodoPane opens the todos pane the first time the orchestrator has
// todos, when the pane is armed (show-todo-pane unset) and the terminal is
// wide enough. If the terminal is too narrow it stays armed, so widening the
// window later opens it. Opening reflows the transcript to the narrower
// width, exactly like /todos.
func (m Model) autoOpenTodoPane() Model {
	if !m.TodoPaneAuto || m.ShowTodoPane || m.Width < 85 || len(m.todoItems()) == 0 {
		return m
	}
	m.TodoPaneAuto = false
	m.ShowTodoPane = true
	m.TodoPaneFocused = false
	m.TodoScrollOffset = 0
	for _, s := range m.AgentStates {
		s.RenderedHistory = nil
	}
	m.updateLayout()
	m.updateViewport()
	m.screenDirty = true
	return m
}

func (m Model) update(msg tea.Msg) (tea.Model, tea.Cmd) {
	switch event := msg.(type) {
	case transcriptFrameMsg:
		return m.transcriptFrame()
	case transcriptRenderedMsg:
		m.applyTranscript(event)
		return m.present(nil)
	case tea.ModeReportMsg:
		// bubbletea switches its renderer to grapheme widths when the
		// terminal reports mode 2027 in any of these states (tea.go); follow
		// it so layout and renderer keep measuring alike.
		if event.Mode == ansi.ModeUnicodeCore {
			m.graphemeWidth = event.Value == ansi.ModeReset || event.Value == ansi.ModeSet || event.Value == ansi.ModePermanentlySet
			return m.present(nil)
		}
	case OrchestratorEventMsg:
		if _, ok := event.Event.(common.ContentEvent); ok {
			updated, cmd := m.updateChat(msg)
			return updated.present(cmd)
		}
	}
	if m.MessageMenu != nil {
		handled, redraw, cmd := m.handleMessageMenu(msg)
		if handled && !redraw {
			return m, cmd
		}
		if handled {
			return m.present(cmd)
		}
		m.screenDirty = true // the menu may have closed
	}
	if m.Mode == ViewChat && !m.EscConfirmPending && !m.ShowFilePicker {
		switch event := msg.(type) {
		case tea.KeyPressMsg:
			if m.ShowTodoPane && m.TodoPaneFocused {
				break // Let the todo pane handle its navigation keys below.
			}
			switch event.String() {
			case "pgup":
				m.scrollTranscript(-max(1, m.Viewport.Height()-2), 0)
				return m.present(nil)
			case "pgdown":
				m.scrollTranscript(max(1, m.Viewport.Height()-2), 0)
				return m.present(nil)
			case "shift+home":
				m.scrollTranscript(0, -1)
				return m.present(nil)
			case "shift+end":
				m.scrollTranscript(0, 1)
				return m.present(nil)
			case "home", "end":
				if m.Input.Value() == "" {
					edge := 1
					if event.String() == "home" {
						edge = -1
					}
					m.scrollTranscript(0, edge)
					return m.present(nil)
				}
			}
		case tea.MouseWheelMsg:
			mouse := event.Mouse()
			if m.ShowTodoPane && mouse.X >= m.Width-todoPaneWidth && mouse.Y >= 0 && mouse.Y < m.Viewport.Height() {
				break // Route wheel events over the pane to its scroll handler.
			}
			if event.Mouse().Y >= 0 && event.Mouse().Y < m.Viewport.Height() {
				switch event.Mouse().Button {
				case tea.MouseWheelUp:
					m.scrollTranscript(-2, 0)
				case tea.MouseWheelDown:
					m.scrollTranscript(2, 0)
				}
			}
			return m.present(nil)
		}
	}
	oldHeight := m.Input.Height()
	oldShowAuto := m.ShowAutocomplete
	oldAutoH := m.autocompleteHeight()
	oldMode := m.Mode

	newModel, cmd := m.updateInternal(msg)

	if newModel.Input.Height() != oldHeight || newModel.ShowAutocomplete != oldShowAuto || newModel.autocompleteHeight() != oldAutoH || newModel.Mode != oldMode {
		newModel.updateLayout()
	}
	return newModel.present(cmd)
}

func (m Model) updateInternal(msg tea.Msg) (Model, tea.Cmd) {
	if prompt, ok := msg.(StartPromptMsg); ok {
		m.Input.SetValue(string(prompt))
		m.Input.CursorEnd()
		return m, func() tea.Msg {
			return tea.KeyPressMsg(tea.Key{Code: tea.KeyEnter})
		}
	}

	// Key releases carry no action anywhere in this UI: every key handler
	// below dispatches on tea.KeyMsg — implemented by BOTH KeyPressMsg and
	// KeyReleaseMsg — via String(), and a release carries the same String()
	// as its press. On terminals that report release events (kitty keyboard
	// protocol), unfiltered releases re-trigger whichever handler runs next:
	// double-scrolling the todo pane, rewind, and commit-log views, and —
	// worst — the esc release lands while EscConfirmPending is set (the
	// chat-mode swallow further below is gated on !EscConfirmPending) and
	// instantly cancels the "esc again to confirm" prompt before it can be
	// answered. Nothing consumes KeyReleaseMsg, so drop it before any
	// KeyMsg dispatch.
	if _, ok := msg.(tea.KeyReleaseMsg); ok {
		return m, nil
	}

	if _, ok := msg.(clearToastMsg); ok {
		// Stale expiry tick: toasts overlap often (hook diagnostics fire in
		// bursts, and some guidance toasts stay up for 8s), and a tea.Tick
		// scheduled by the PREVIOUS toast can land while a NEWER toast is
		// still alive. Clearing unconditionally let that old tick kill the
		// new toast early. Every toast-set rewrites ToastExpireTime, so while
		// "now" is still before that expiry, the arriving tick cannot be the
		// one the current toast scheduled — ignore it; the current toast
		// owns its own clear tick.
		if m.ToastMessage != "" && time.Now().UnixMilli() < m.ToastExpireTime {
			return m, nil
		}
		m.ToastMessage = ""
		m.ToastWarning = false
		m.updateViewport()
		return m, nil
	}

	var (
		tiCmd tea.Cmd
		vpCmd tea.Cmd
	)

	// Global Key Handling (Ctrl+C, Ctrl+D)
	if msg, ok := msg.(tea.KeyMsg); ok {
		if msg.String() == "ctrl+c" {
			return m, tea.Quit
		}
		if msg.String() == "ctrl+d" {
			if m.Mode == ViewChat && m.Input.Value() != "" {
				m.QuitArmedUntil = 0
			} else {
				now := time.Now().UnixMilli()
				if now < m.QuitArmedUntil {
					return m, tea.Quit
				}
				m.QuitArmedUntil = now + 2000
				m.ToastMessage = "Press Ctrl+D again to exit"
				m.ToastWarning = false
				m.ToastExpireTime = now + 2000
				m.updateViewport()
				return m, tea.Tick(2*time.Second, func(t time.Time) tea.Msg {
					return clearToastMsg{}
				})
			}
		} else {
			m.QuitArmedUntil = 0
		}
		if msg.String() == "ctrl+o" {
			if m.RunningPluginAction != "" {
				return m, nil
			}
			m.ShowFilePicker = !m.ShowFilePicker
			if m.ShowFilePicker {
				m.Mode = ViewFilePicker
			} else {
				m.Mode = ViewChat
			}
			return m, m.FilePicker.Init()
		}
		if msg.String() == "ctrl+x" {
			if m.RunningPluginAction != "" {
				return m, nil
			}
			m.AttachedFiles = nil
			return m, nil
		}
		if msg.String() == "ctrl+h" {
			if m.Mode == ViewHelp {
				m.Mode = ViewChat
			} else {
				m.Mode = ViewHelp
			}
			focusedState := m.GetAgentState(m.Focused.ID())
			focusedState.RenderedHistory = nil // Force re-render of history on toggle back
			m.updateLayout()
			return m, nil
		}
		if msg.String() == "ctrl+t" && m.ShowTodoPane && m.Mode == ViewChat {
			m.TodoPaneFocused = !m.TodoPaneFocused
			return m, nil
		}
		if msg.String() == "ctrl+r" && m.Mode == ViewChat && !m.EscConfirmPending && !m.ShowFilePicker {
			m.ShowToolOutput = !m.ShowToolOutput
			for _, s := range m.AgentStates {
				s.ToggledTools = nil
			}
			m.ToastMessage = "tool output collapsed"
			if m.ShowToolOutput {
				m.ToastMessage = "tool output expanded"
			}
			m.ToastWarning = false
			m.ToastExpireTime = time.Now().UnixMilli() + 2000
			m.updateViewport()
			return m, tea.Tick(2*time.Second, func(t time.Time) tea.Msg {
				return clearToastMsg{}
			})
		}
	}
	if _, ok := msg.(tea.PasteMsg); ok && m.RunningPluginAction != "" {
		return m, nil
	}

	// Window Sizing
	if msg, ok := msg.(tea.WindowSizeMsg); ok {
		if msg.Width == m.Width && msg.Height == m.Height {
			return m, nil
		}
		widthChanged := m.Width != msg.Width
		m.Width = msg.Width
		m.Height = msg.Height
		if widthChanged {
			for _, s := range m.AgentStates {
				s.RenderedHistory = nil
				s.CachedWidth = -1
			}
		}
		m.updateLayout()
	}

	// The todo pane has its own focus so its navigation keys never interfere
	// with typing in the chat input.
	if m.ShowTodoPane && m.Mode == ViewChat {
		if keyMsg, ok := msg.(tea.KeyMsg); ok && m.TodoPaneFocused {
			pageSize := max(1, m.Viewport.Height()-3)
			maxOffset := m.todoMaxScrollOffset(m.Viewport.Height())
			switch keyMsg.String() {
			case "esc", "ctrl+t":
				m.TodoPaneFocused = false
				return m, nil
			case "up", "k":
				m.TodoScrollOffset = max(0, m.TodoScrollOffset-1)
				return m, nil
			case "down", "j":
				m.TodoScrollOffset = min(maxOffset, m.TodoScrollOffset+1)
				return m, nil
			case "pgup":
				m.TodoScrollOffset = max(0, m.TodoScrollOffset-pageSize)
				return m, nil
			case "pgdown":
				m.TodoScrollOffset = min(maxOffset, m.TodoScrollOffset+pageSize)
				return m, nil
			case "home", "g":
				m.TodoScrollOffset = 0
				return m, nil
			case "end", "G":
				m.TodoScrollOffset = maxOffset
				return m, nil
			}
			// Typing must never be silently trapped while the pane holds
			// focus: the first printable, non-nav key releases focus and —
			// with no early return — falls through below so the same key
			// reaches the chat input. j/k/g/G stay nav keys while focused
			// (the switch above consumed them); every other printable
			// character both unfocuses and types. bubbletea v2 populates
			// Key.Text only for printable characters (the exact bytes the
			// textarea inserts), so esc/ctrl/alt/pgup-style keystrokes never
			// match here and keep the pane focused. Combining/dead-key
			// sequences deliver multi-rune Text ("e"+U+0301 in one event) —
			// any printable rune in it is typing, so release on the first.
			if press, ok := keyMsg.(tea.KeyPressMsg); ok &&
				press.Mod&(tea.ModCtrl|tea.ModAlt|tea.ModMeta|tea.ModHyper|tea.ModSuper) == 0 {
				for _, r := range press.Text {
					if !unicode.IsControl(r) {
						m.TodoPaneFocused = false
						break
					}
				}
			}
		}

		if wheelMsg, ok := msg.(tea.MouseWheelMsg); ok {
			mouse := wheelMsg.Mouse()
			if mouse.X >= m.Width-todoPaneWidth && mouse.Y >= 0 && mouse.Y < m.Viewport.Height() {
				maxOffset := m.todoMaxScrollOffset(m.Viewport.Height())
				if mouse.Button == tea.MouseWheelUp {
					m.TodoScrollOffset = max(0, m.TodoScrollOffset-3)
				} else if mouse.Button == tea.MouseWheelDown {
					m.TodoScrollOffset = min(maxOffset, m.TodoScrollOffset+3)
				}
				return m, nil
			}
		}

		if clickMsg, ok := msg.(tea.MouseClickMsg); ok {
			mouse := clickMsg.Mouse()
			// A left click outside the pane releases its focus but must not
			// eat the click: no early return, so the click keeps its normal
			// downstream work (transcript selection/copy, input placement).
			if mouse.Button == tea.MouseLeft &&
				m.TodoPaneFocused &&
				mouse.X < m.Width-todoPaneWidth {
				m.TodoPaneFocused = false
			}
			if mouse.Button == tea.MouseLeft &&
				mouse.X >= m.Width-todoPaneWidth &&
				mouse.Y >= 0 && mouse.Y < m.Viewport.Height() {
				m.TodoPaneFocused = true
				return m, nil
			}
		}
	}

	// Internal Messages
	if msg, ok := msg.(SetMessengerMsg); ok {
		m.Messenger = msg.Messenger
		return m, nil
	}
	if msg, ok := msg.(composeFinishedMsg); ok {
		if msg.err != nil {
			m.Err = msg.err
			return m, nil
		}
		m.Input.SetValue(msg.content)
		m.Input.CursorEnd()
		return m, nil
	}
	if msg, ok := msg.(rewindComposeFinishedMsg); ok {
		if msg.err != nil {
			m.Err = msg.err
			return m, nil
		}
		return m, m.rewindTo(msg.index, msg.content)
	}
	if msg, ok := msg.(PluginChangeMsg); ok {
		m.SetPluginCommands(msg.Commands)
		m.SetThemes(msg.Themes)
		// Re-register plugin-provided tools (MCP adapters + inline tools):
		// removed or disabled plugins stop advertising their tools, new or
		// re-enabled plugins' tools become callable. Done here in the
		// update loop so the registry map is only touched from one place.
		for _, reg := range m.PluginToolRegistries {
			for _, name := range msg.RemovedTools {
				reg.Unregister(name)
			}
			for _, t := range msg.AddedTools {
				reg.Register(t)
			}
		}
		if msg.HasRootToolDiff {
			if m.RootPluginToolRegistry != nil {
				for _, name := range msg.RootRemovedTools {
					m.RootPluginToolRegistry.Unregister(name)
				}
				for _, t := range msg.RootAddedTools {
					m.RootPluginToolRegistry.Register(t)
				}
			}
			if m.OnDeferredMCPPrompt != nil {
				m.OnDeferredMCPPrompt(msg.DeferredMCPPrompt)
			}
		}
		m.ShowAutocomplete = false
		// If the theme picker was open against a stale list, re-clamp the
		// cursor so the user doesn't see an out-of-range index.
		if m.ThemeIndex >= len(m.ThemeEntries) {
			m.ThemeIndex = len(m.ThemeEntries) - 1
		}
		if m.ThemeIndex < 0 {
			m.ThemeIndex = 0
		}
		if m.SelectedTheme != "" && m.SelectedTheme != "default" && m.FindTheme(m.SelectedTheme) == nil {
			_ = m.ApplyTheme(&DefaultThemeEntry)
		}
		// Force viewport refresh so help text and status bar update
		m.updateViewport()
		return m, nil
	}
	if msg, ok := msg.(pluginCommandResultMsg); ok {
		m.RunningPluginAction = ""
		m.RunningPluginActionVisibleAfter = time.Time{}
		if !msg.handled {
			// The plugin registered the name but has no handler (legacy
			// plain-prompt dispatch) — submit the input as a normal prompt.
			return m.submitMessage(msg.cmd)
		}
		// Capture in input history (avoid consecutive duplicates).
		if len(m.InputHistory) == 0 || m.InputHistory[len(m.InputHistory)-1] != msg.cmd {
			m.InputHistory = append(m.InputHistory, msg.cmd)
		}
		m.HistoryIndex = -1
		m.HistoryWorking = ""

		// Reset input box.
		m.Input.Reset()
		m.Input.SetValue("")

		// Toast UX for handler output.
		if msg.err != nil {
			m.ToastMessage = fmt.Sprintf("error executing %s: %v", msg.name, msg.err)
		} else if msg.output != "" {
			firstLine := strings.SplitN(strings.TrimSpace(msg.output), "\n", 2)[0]
			m.ToastMessage = fmt.Sprintf("executed %s: %s", msg.name, firstLine)
			if len(m.ToastMessage) > 80 {
				m.ToastMessage = m.ToastMessage[:77] + "..."
			}
		} else {
			m.ToastMessage = fmt.Sprintf("%s executed", msg.name)
		}
		m.ToastExpireTime = time.Now().UnixMilli() + 3000
		clearCmd := tea.Tick(3*time.Second, func(t time.Time) tea.Msg {
			return clearToastMsg{}
		})
		m.updateViewport()
		return m, clearCmd
	}
	if msg, ok := msg.(messageHookResultMsg); ok {
		m.RunningPluginAction = ""
		m.RunningPluginActionVisibleAfter = time.Time{}
		if err := msg.target.Submit(msg.submitted, msg.attachedFiles); err != nil {
			// Submission did not take ownership of the snapshotted draft, so
			// restore it exactly as the user entered it and return its files.
			m.Input.SetValue(msg.draft)
			m.Input.CursorEnd()
			m.AttachedFiles = append([]string(nil), msg.attachedFiles...)
			m.Err = err
			m.updateViewport()
			return m, nil
		}
		m = m.finishSubmit(msg.target, msg.input)
		return m, nil
	}

	if msg, ok := msg.(fileIndexLoadedMsg); ok {
		m.fileIdxLoading = false
		if msg.root == m.projectRoot() {
			m.fileIdx = newFileIndex(msg.root, msg.files)
			m.updateAutocomplete()
		}
		return m, nil
	}

	// Tab and Enter complete the highlighted @file instead of moving the
	// selection or submitting. Enter on an already-complete path still sends.
	if key, ok := msg.(tea.KeyMsg); ok && m.ShowAutocomplete && m.AutocompleteKind == autocompleteFile && m.RunningPluginAction == "" {
		switch key.String() {
		case "tab":
			return m.acceptFileCompletion(), nil
		case "enter":
			if query, _, ok := m.fileToken(); ok && m.AutocompleteIndex < len(m.AutocompleteItems) &&
				m.AutocompleteItems[m.AutocompleteIndex].Name != "@"+quoteIfSpaced(query) {
				return m.acceptFileCompletion(), nil
			}
		}
	}

	// Snapshot state before updateChat processes the key and potentially changes it
	var stateBefore ValidationState
	escBefore := false
	wasAtExactStart := false
	wasAtExactEnd := false
	wasAtTopRow := false
	wasAtBottomRow := false
	if _, ok := msg.(tea.KeyMsg); ok {
		stateBefore = m.GetAgentState(m.Focused.ID()).State
		escBefore = m.EscConfirmPending
		wasAtExactStart = m.isAtExactInputStart()
		wasAtExactEnd = m.isAtExactInputEnd()
		wasAtTopRow = m.isAtTopRow()
		wasAtBottomRow = m.isAtBottomRow()
	}

	// Main Chat Update Logic
	newM, cmd := m.updateChat(msg)
	m = newM

	// Filter key events that were consumed by updateChat during confirmation
	forwardToInput := true
	if m.RunningPluginAction != "" {
		forwardToInput = false
	}

	if pasteMsg, ok := msg.(tea.PasteMsg); ok {
		if isBinary([]byte(pasteMsg.Content)) {
			forwardToInput = false
		} else {
			text := pasteMsg.Content
			lineCount := strings.Count(text, "\n") + 1
			if lineCount > 3 {
				placeholder := m.newPasteToken(lineCount, text)
				m.Input.InsertString(placeholder)

				m.ToastMessage = fmt.Sprintf("pasted %d lines (%d chars)", lineCount, len(text))
				m.ToastWarning = false
				m.ToastExpireTime = time.Now().UnixMilli() + 2500

				forwardToInput = false
			}
		}
	}

	if keyMsg, ok := msg.(tea.KeyMsg); ok {
		switch keyMsg.String() {
		case "y", "Y", "n", "N", "s", "S", "p", "P", "g", "G":
			if escBefore || (stateBefore == StateConfirmTool && m.Input.Value() == "") {
				forwardToInput = false
			}
		case "up":
			if m.Mode == ViewChat {
				if m.ShowAutocomplete || wasAtExactStart {
					forwardToInput = false
				} else if wasAtTopRow {
					m.Input.SetCursorColumn(0)
					forwardToInput = false
				}
			} else {
				forwardToInput = false
			}
		case "down":
			if m.Mode == ViewChat {
				if m.ShowAutocomplete || wasAtExactEnd {
					forwardToInput = false
				} else if wasAtBottomRow {
					m.Input.CursorEnd()
					forwardToInput = false
				}
			} else {
				forwardToInput = false
			}
		}
	}

	if m.Mode == ViewModelPicker || m.Mode == ViewRewind || m.Mode == ViewCommitLog || m.Mode == ViewHelp || m.Mode == ViewSubagents {
		forwardToInput = false
	}

	// Update Sub-models
	if forwardToInput {
		m.Input, tiCmd = m.Input.Update(msg)
	}

	// Update autocomplete state whenever the input changes
	m.updateAutocomplete()
	var fileIdxCmd tea.Cmd
	if m.fileIndexNeeded() {
		m.fileIdxLoading = true
		fileIdxCmd = loadFileIndexCmd(m.projectRoot())
	}

	// Detect large pastes (input grew by > 50 chars in one update cycle)
	currentLen := len(m.Input.Value())
	if currentLen-m.lastInputLen > 50 && m.lastInputLen > 0 {
		pastedText := m.Input.Value()[m.lastInputLen:]
		if isBinary([]byte(pastedText)) {
			m.Input.SetValue(m.Input.Value()[:m.lastInputLen])
			m.Input.CursorEnd()
			currentLen = len(m.Input.Value())
		} else {
			lineCount := strings.Count(pastedText, "\n") + 1
			charCount := currentLen - m.lastInputLen
			if lineCount > 3 {
				placeholder := m.newPasteToken(lineCount, pastedText)

				beforePaste := m.Input.Value()[:m.lastInputLen]
				m.Input.SetValue(beforePaste + placeholder)
				m.Input.CursorEnd()

				m.ToastMessage = fmt.Sprintf("pasted %d lines (%d chars)", lineCount, charCount)
				m.ToastWarning = false
				m.ToastExpireTime = time.Now().UnixMilli() + 2500
				clearCmd := tea.Tick(2500*time.Millisecond, func(t time.Time) tea.Msg {
					return clearToastMsg{}
				})
				m.lastInputLen = len(m.Input.Value())
				return m, clearCmd
			}
		}
	}
	m.lastInputLen = currentLen

	var spCmd tea.Cmd
	m.Spinner, spCmd = m.Spinner.Update(msg)

	// Only forward key/mouse events to viewport when the user is NOT typing.
	// The viewport has default keybindings (g, G, space, j, k, d, u, pgup, pgdn)
	// that conflict with textarea input and cause chat messages to shift.
	// Forward key events to viewport selectively to prevent conflict with typing
	var forwardToViewport bool
	switch msg := msg.(type) {
	case tea.KeyMsg:
		switch msg.String() {
		case "pgup", "pgdown", "home", "end":
			forwardToViewport = true
		default:
			// Never forward character keys to the viewport to prevent conflicts with textarea input.
			// The viewport binds keys like space, j, k, d, u which cause shifting if typed.
			forwardToViewport = false
		}
	case tea.MouseWheelMsg:
		// Wheel events forwarded to viewport for scroll handling.
		// Bubbletea v2 dispatches these as a distinct type from MouseMsg.
		forwardToViewport = true
	case tea.MouseMsg:
		forwardToViewport = true
		if clickMsg, ok := msg.(tea.MouseClickMsg); ok {
			mouseMsg := clickMsg.Mouse()
			if mouseMsg.Button == tea.MouseLeft {
				if mouseMsg.Y >= 0 && mouseMsg.Y < m.Viewport.Height() {
					// A click on a finished tool call's row expands or collapses it.
					if m.Mode == ViewChat && !m.EscConfirmPending && !m.ShowFilePicker && !m.overTodoPane(mouseMsg.X) {
						s := m.GetAgentState(m.Focused.ID())
						if id, ok := s.Transcript.toolRows[s.Transcript.offset+mouseMsg.Y]; ok {
							m.toggleToolDetail(s, id)
							return m, nil
						}
					}
					// A double click on a message opens its action popup; a
					// single click does nothing, so stray clicks never pop it.
					now := time.Now().UnixMilli()
					double := now-m.lastClickAt < doubleClickMillis && m.lastClickX == mouseMsg.X && m.lastClickY == mouseMsg.Y
					if double {
						m.lastClickAt = 0 // a third click starts over
					} else {
						m.lastClickX, m.lastClickY, m.lastClickAt = mouseMsg.X, mouseMsg.Y, now
					}
					if double && m.transcriptInteractive() && !m.overTodoPane(mouseMsg.X) && m.openMessageMenu(mouseMsg.X, mouseMsg.Y) {
						return m, nil
					}
				}
			}
		}
	case spinner.TickMsg:
		// Only the status animation changes; transcript rows remain cached.
		forwardToViewport = false
	default:
		forwardToViewport = true
	}

	if forwardToViewport {
		m.Viewport, vpCmd = m.Viewport.Update(msg)
	}

	var fpCmd tea.Cmd
	if m.ShowFilePicker {
		m.FilePicker, fpCmd = m.FilePicker.Update(msg)
		if didSelect, file := m.FilePicker.DidSelectFile(msg); didSelect {
			info, err := os.Stat(file)
			if err == nil && info.IsDir() {
				// Should not happen with DirAllowed=false, but good for safety.
				// If we got here, it means we don't want to close the picker yet.
				return m, fpCmd
			}

			// Content-based validation for image support
			data, err := os.ReadFile(file)
			if err != nil {
				m.Err = fmt.Errorf("failed to read file: %w", err)
			} else {
				mimeType := http.DetectContentType(data)
				isImage := strings.HasPrefix(mimeType, "image/")
				if isImage && !m.Focused.SupportsVision() {
					focusedState := m.GetAgentState(m.Focused.ID())
					focusedState.StatusText = "Images not supported by current model"
				} else {
					m.AttachedFiles = append(m.AttachedFiles, file)
					m.ShowFilePicker = false
					m.Mode = ViewChat
					// Show toast with just the filename
					fname := filepath.Base(file)
					m.ToastMessage = "attached " + fname
					m.ToastWarning = false
					m.ToastExpireTime = time.Now().UnixMilli() + 2500
					clearCmd := tea.Tick(2500*time.Millisecond, func(t time.Time) tea.Msg {
						return clearToastMsg{}
					})
					return m, tea.Batch(fpCmd, clearCmd)
				}
			}
			m.ShowFilePicker = false
			m.Mode = ViewChat
		}
	}

	return m, tea.Batch(cmd, tiCmd, vpCmd, spCmd, fpCmd, fileIdxCmd)
}

// composeInEditor stages text in a temp file and opens it in the user's
// editor ($EDITOR, falling back to "vi"). done builds the completion
// message: it receives (err, "") when the editor process fails or the file
// cannot be read back, and (nil, content) with the file's contents trailing
// CR/LF stripped on success. The temp file is removed when the editor exits.
// Returns (nil, err) when the temp file cannot be created or written, so no
// editor is launched against a missing file.
func composeInEditor(text string, done func(error, string) tea.Msg) (tea.Cmd, error) {
	tempFile, err := os.CreateTemp("", "late-compose-*.md")
	if err != nil {
		return nil, err
	}

	if text != "" {
		if _, err := tempFile.Write([]byte(text)); err != nil {
			tempFile.Close()
			os.Remove(tempFile.Name())
			return nil, err
		}
	}
	tempFile.Close()

	editor := os.Getenv("EDITOR")
	if editor == "" {
		editor = "vi"
	}

	c := exec.Command(editor, tempFile.Name())

	return tea.ExecProcess(c, func(err error) tea.Msg {
		defer os.Remove(tempFile.Name())
		if err != nil {
			return done(err, "")
		}
		data, err := os.ReadFile(tempFile.Name())
		if err != nil {
			return done(err, "")
		}
		return done(nil, strings.TrimRight(string(data), "\r\n"))
	}), nil
}

// rewindEntriesFromHistory builds the rewind picker's entries from a
// conversation history: one entry per user message, indexed by its position
// in the history. Messages whose content is empty in both UI and raw form
// and that carry no attached files are skipped.
func rewindEntriesFromHistory(history []client.ChatMessage) []RewindEntry {
	var entries []RewindEntry
	for idx, msg := range history {
		if msg.Role == "user" {
			content := strings.TrimSpace(msg.Content.UIString())
			if content == "" {
				content = strings.TrimSpace(msg.Content.String())
			}
			if content == "" && len(msg.AttachedFiles) == 0 {
				continue
			}
			entries = append(entries, RewindEntry{
				Index:   idx,
				Content: content,
			})
		}
	}
	return entries
}

func (m Model) updateChat(msg tea.Msg) (Model, tea.Cmd) {
	switch msg := msg.(type) {
	case tea.KeyMsg:
		focusedState := m.GetAgentState(m.Focused.ID())

		// Theme selector view key handling
		if m.Mode == ViewThemes {
			switch msg.String() {
			case "up", "k":
				if len(m.ThemeEntries) > 0 {
					m.ThemeIndex = max(0, m.ThemeIndex-1)
					m.updateViewport()
				}
				return m, nil
			case "down", "j":
				if len(m.ThemeEntries) > 0 {
					m.ThemeIndex = min(len(m.ThemeEntries)-1, m.ThemeIndex+1)
					m.updateViewport()
				}
				return m, nil
			case "enter":
				if info := m.FindThemeByIndex(m.ThemeIndex); info != nil {
					if err := m.ApplyTheme(info); err != nil {
						m.ToastMessage = "theme apply failed: " + err.Error()
						m.ToastExpireTime = time.Now().UnixMilli() + 4000
					} else {
						m.ToastMessage = "theme applied: " + info.ThemeName
						m.ToastExpireTime = time.Now().UnixMilli() + 3000
						if m.AppConfig != nil {
							m.AppConfig.Theme = info.ID
							if err := config.SaveConfig(m.AppConfig); err != nil {
								// The theme IS applied for this session, but a
								// degraded config (config.json existed but could
								// not be read/parsed) makes SaveConfig refuse to
								// overwrite it: say so instead of silently
								// dropping the user's choice on the next start.
								focusedState.StatusText = "settings changed but won't persist: " + err.Error()
							}
						}
					}
					clearCmd := tea.Tick(4*time.Second, func(t time.Time) tea.Msg {
						return clearToastMsg{}
					})
					m.Mode = ViewChat
					m.updateViewport()
					return m, clearCmd
				}
				return m, nil
			case "esc", "q":
				m.Mode = ViewChat
				m.updateViewport()
				return m, nil
			}
			return m, nil
		}

		// Subagents inspector view key handling
		if m.Mode == ViewSubagents {
			if m.SubagentDetail {
				switch msg.String() {
				case "esc", "enter", "backspace", "left", "q":
					m.SubagentDetail = false
					m.Viewport.GotoTop()
					m.updateViewport()
					m.ensureSubagentRowVisible()
					return m, nil
				case "up", "k":
					m.Viewport.SetYOffset(max(0, m.Viewport.YOffset()-1))
					return m, nil
				case "down", "j":
					m.Viewport.SetYOffset(m.Viewport.YOffset() + 1)
					return m, nil
				case "pgup", "b":
					m.Viewport.PageUp()
					return m, nil
				case "pgdown", " ", "f":
					m.Viewport.PageDown()
					return m, nil
				}
				return m, nil
			}
			switch msg.String() {
			case "up", "k":
				if len(m.SubagentEntries) > 0 {
					m.SubagentIndex = max(0, m.SubagentIndex-1)
					m.updateViewport()
					m.ensureSubagentRowVisible()
				}
				return m, nil
			case "down", "j":
				if len(m.SubagentEntries) > 0 {
					m.SubagentIndex = min(len(m.SubagentEntries)-1, m.SubagentIndex+1)
					m.updateViewport()
					m.ensureSubagentRowVisible()
				}
				return m, nil
			case "enter", "right":
				if len(m.SubagentEntries) > 0 {
					m.SubagentDetail = true
					m.Viewport.GotoTop()
					m.updateViewport()
				}
				return m, nil
			case "esc", "q":
				m.Mode = ViewChat
				focusedState.RenderedHistory = nil
				m.updateViewport()
				return m, nil
			}
			return m, nil
		}

		// Model picker view key handling
		if m.Mode == ViewModelPicker {
			switch msg.String() {
			case "up":
				m.ModelPickerAgentIndex = max(0, m.ModelPickerAgentIndex-1)
				m.updateViewport()
				m.ensureModelPickerRowVisible()
				return m, nil
			case "down":
				m.ModelPickerAgentIndex = min(len(m.ModelPickerAgents)-1, m.ModelPickerAgentIndex+1)
				m.updateViewport()
				m.ensureModelPickerRowVisible()
				return m, nil
			case "left":
				if len(m.ModelPickerAgents) > 0 && len(m.ModelPickerModels) > 0 {
					activeAgent := m.ModelPickerAgents[m.ModelPickerAgentIndex]
					currentSel := m.ModelPickerAgentSelections[activeAgent]
					newSel := max(0, currentSel-1)
					m.ModelPickerAgentSelections[activeAgent] = newSel
					m.updateViewport()
				}
				return m, nil
			case "right":
				if len(m.ModelPickerAgents) > 0 && len(m.ModelPickerModels) > 0 {
					activeAgent := m.ModelPickerAgents[m.ModelPickerAgentIndex]
					currentSel := m.ModelPickerAgentSelections[activeAgent]
					newSel := min(len(m.ModelPickerModels)-1, currentSel+1)
					m.ModelPickerAgentSelections[activeAgent] = newSel
					m.updateViewport()
				}
				return m, nil
			case "enter":
				if m.hasActiveAgent() {
					m.ToastMessage = "Models can be changed when all agents are idle"
					m.ToastWarning = true
					m.ToastExpireTime = time.Now().UnixMilli() + 3000
					clearCmd := tea.Tick(3*time.Second, func(t time.Time) tea.Msg {
						return clearToastMsg{}
					})
					return m, clearCmd
				}

				var applyModelCmd tea.Cmd

				// Save choices to AppConfig
				if m.AppConfig != nil {
					stagedConfig := *m.AppConfig
					stagedConfig.AgentModels = make(map[string]string, len(m.AppConfig.AgentModels))
					for agent, modelRef := range m.AppConfig.AgentModels {
						stagedConfig.AgentModels[agent] = modelRef
					}
					for _, agent := range m.ModelPickerAgents {
						selIdx := m.ModelPickerAgentSelections[agent]
						modelRef := m.ModelPickerModels[selIdx]
						if modelRef == "default" {
							delete(stagedConfig.AgentModels, agent)
						} else {
							stagedConfig.AgentModels[agent] = modelRef
						}
					}
					// Write config to disk
					if err := config.SaveConfig(&stagedConfig); err != nil {
						m.Err = fmt.Errorf("failed to save config: %w", err)
						return m, nil
					}
					m.AppConfig.AgentModels = stagedConfig.AgentModels

					// Update ModelName and SubagentInfo dynamically
					if setting, ok := m.AppConfig.GetModelForAgent("orchestrator"); ok {
						m.ModelName = setting.Model
						if m.ApplyOrchestratorModel != nil {
							applyModelCmd = m.ApplyOrchestratorModel(setting)
						}
					} else {
						resolvedOpenAIConfig := config.ResolveOpenAISettings(m.AppConfig)
						m.ModelName = resolvedOpenAIConfig.Model
						if m.ApplyOrchestratorModel != nil {
							applyModelCmd = m.ApplyOrchestratorModel(config.ModelSetting{
								URL:   resolvedOpenAIConfig.BaseURL,
								Key:   resolvedOpenAIConfig.APIKey,
								Model: resolvedOpenAIConfig.Model,
							})
						}
					}

					m.SubagentInfo = m.FormatSubagentInfo()
				}

				m.ToastMessage = "agent models updated"
				m.ToastWarning = false
				m.ToastExpireTime = time.Now().UnixMilli() + 3000
				clearCmd := tea.Tick(3*time.Second, func(t time.Time) tea.Msg {
					return clearToastMsg{}
				})

				m.Mode = ViewChat
				focusedState.RenderedHistory = nil
				m.updateLayout()
				m.updateViewport()
				return m, tea.Batch(clearCmd, applyModelCmd)

			case "esc":
				m.Mode = ViewChat
				focusedState.RenderedHistory = nil
				m.updateLayout()
				m.updateViewport()
				return m, nil
			}
			return m, nil
		}

		// Rewind view key handling
		if m.Mode == ViewRewind {
			switch msg.String() {
			case "up":
				m.RewindIndex = max(0, m.RewindIndex-1)
				m.updateViewport()
				m.Viewport.SetYOffset(max(0, 2+m.RewindIndex*2-m.Viewport.Height()/2))
				return m, nil
			case "down":
				m.RewindIndex = min(len(m.RewindEntries)-1, m.RewindIndex+1)
				m.updateViewport()
				m.Viewport.SetYOffset(max(0, 2+m.RewindIndex*2-m.Viewport.Height()/2))
				return m, nil
			case "enter":
				if m.RewindIndex >= 0 && m.RewindIndex < len(m.RewindEntries) {
					entry := m.RewindEntries[m.RewindIndex]
					if m.RewindCompose {
						cmd, err := composeInEditor(entry.Content, func(err error, content string) tea.Msg {
							return rewindComposeFinishedMsg{index: entry.Index, content: content, err: err}
						})
						if err != nil {
							m.Err = err
							return m, nil
						}
						return m, cmd
					}
					return m, m.rewindTo(entry.Index, entry.Content)
				}
				return m, nil
			case "esc":
				m.Mode = ViewChat
				m.RewindEntries = nil
				focusedState.RenderedHistory = nil
				m.updateViewport()
				return m, nil
			}
			return m, nil
		}

		// Commit log view key handling
		if m.Mode == ViewCommitLog {
			if m.CommitDetail != "" {
				switch msg.String() {
				case "esc", "enter":
					m.CommitDetail = ""
					m.updateViewport()
					return m, nil
				case "up":
					m.Viewport.SetYOffset(m.Viewport.YOffset() - 1)
					return m, nil
				case "down":
					m.Viewport.SetYOffset(m.Viewport.YOffset() + 1)
					return m, nil
				}
				return m, nil
			}
			switch msg.String() {
			case "up":
				m.CommitIndex = max(0, m.CommitIndex-1)
				m.updateViewport()
				m.Viewport.SetYOffset(max(0, 2+m.CommitIndex*3-m.Viewport.Height()/2))
				return m, nil
			case "down":
				m.CommitIndex = min(len(m.CommitEntries)-1, m.CommitIndex+1)
				m.updateViewport()
				m.Viewport.SetYOffset(max(0, 2+m.CommitIndex*3-m.Viewport.Height()/2))
				return m, nil
			case "enter":
				if m.CommitIndex >= 0 && m.CommitIndex < len(m.CommitEntries) {
					detail, err := git.ShowCommit(m.CWD, m.CommitEntries[m.CommitIndex].Hash)
					if err != nil {
						m.Err = err
					} else {
						m.CommitDetail = detail
					}
					m.updateViewport()
				}
				return m, nil
			case "esc":
				// Let esc fall through to the esc handler below
				m.Mode = ViewChat
				m.CommitEntries = nil
				focusedState.RenderedHistory = nil
				m.updateViewport()
				return m, nil
			}
			return m, nil
		}

		// Esc confirmation handling
		if m.EscConfirmPending {
			switch msg.String() {
			case "y", "Y":
				m.EscConfirmPending = false
				focusedState := m.GetAgentState(m.Focused.ID())
				if focusedState.State == StateThinking || focusedState.State == StateStreaming || focusedState.State == StateStopping {
					m, _ = m.interruptFocusedAgent()
					if s := m.GetAgentState(m.Focused.ID()); s != nil {
						s.LastTotalContent = ""
					}
					m.updateViewport()
				} else {
					return m, tea.Quit
				}
				return m, nil
			case "n", "N", "esc":
				m.EscConfirmPending = false
				if s := m.GetAgentState(m.Focused.ID()); s != nil {
					s.LastTotalContent = ""
				}
				m.updateViewport()
				return m, nil
			}
		}

		// Autocomplete takes priority when active
		if m.ShowAutocomplete {
			switch msg.String() {
			case "up":
				m.AutocompleteIndex = max(0, m.AutocompleteIndex-1)
				return m, nil
			case "down":
				m.AutocompleteIndex = min(len(m.AutocompleteItems)-1, m.AutocompleteIndex+1)
				return m, nil
			case "tab":
				return m.acceptAutocomplete(), nil // fill in, don't submit
			case "enter":
				m = m.acceptAutocomplete()
				// Fall through to normal "enter" handling for submission
			case "esc":
				m.autocompleteDismissed = m.currentAutocompleteTrigger()
				m.closeAutocomplete()
				return m, nil
			}
		}

		switch msg.String() {
		case "esc", "ctrl+g":
			if msg.String() == "esc" {
				if m.ShowFilePicker {
					m.ShowFilePicker = false
					m.Mode = ViewChat
					return m, nil
				}
				if m.EscConfirmPending {
					m.EscConfirmPending = false
					m.updateViewport()
					return m, nil
				}
				if m.Mode == ViewCommitLog {
					if m.CommitDetail != "" {
						m.CommitDetail = ""
						m.updateViewport()
						return m, nil
					}
					m.Mode = ViewChat
					m.CommitEntries = nil
					focusedState.RenderedHistory = nil
					m.updateViewport()
					return m, nil
				}
				if m.Mode != ViewChat {
					m.Mode = ViewChat
					focusedState.RenderedHistory = nil
					m.updateViewport()
					return m, nil
				}
				// Main view Esc — always show confirmation
				m.escBgContent = m.Viewport.View()
				m.EscConfirmPending = true
				if s := m.GetAgentState(m.Focused.ID()); s != nil {
					s.LastTotalContent = ""
				}
				m.updateViewport()
				return m, nil
			}
			return m.interruptFocusedAgent()

		case "enter":
			if m.ShowFilePicker || m.RunningPluginAction != "" {
				return m, nil
			}
			m.ShowAutocomplete = false
			m.AutocompleteItems = nil
			m.AutocompleteIndex = 0

			input := m.Input.Value()
			if strings.TrimSpace(input) == "" {
				return m, nil
			}

			// Slash commands (trim spaces so autocomplete-added trailing space still works)
			cmd := strings.TrimSpace(input)
			if strings.HasPrefix(input, "/compose") {
				if input == "/compose" || strings.HasPrefix(input, "/compose ") {
					text := strings.TrimPrefix(input, "/compose")
					text = strings.TrimSpace(text)

					execCmd, err := composeInEditor(text, func(err error, content string) tea.Msg {
						return composeFinishedMsg{content: content, err: err}
					})
					if err != nil {
						m.Err = err
						return m, nil
					}

					m.Input.Reset()
					m.Input.SetValue("")
					m.ShowAutocomplete = false
					m.AutocompleteItems = nil
					m.AutocompleteIndex = 0

					return m, execCmd
				}
			}
			if cmd == "/quit" {
				return m, tea.Quit
			}
			if cmd == "/help" {
				m.Input.Reset()
				m.Input.SetValue("")
				m.Mode = ViewHelp
				focusedState.RenderedHistory = nil
				m.updateLayout()
				return m, nil
			}
			if cmd == "/todos" {
				m.Input.Reset()
				m.Input.SetValue("")
				if m.Width < 85 {
					m.ToastMessage = "Terminal too narrow for side pane (need >= 85 cols)"
					m.ToastWarning = true
					m.ToastExpireTime = time.Now().UnixMilli() + 3000
					clearCmd := tea.Tick(3*time.Second, func(t time.Time) tea.Msg {
						return clearToastMsg{}
					})
					m.updateViewport()
					return m, clearCmd
				}
				m.ShowTodoPane = !m.ShowTodoPane
				m.TodoPaneAuto = false // the user has taken control
				m.TodoPaneFocused = false
				m.TodoScrollOffset = 0
				for _, s := range m.AgentStates {
					s.RenderedHistory = nil
				}
				m.updateLayout()
				return m, nil
			}
			if cmd == "/infobar" {
				m.Input.Reset()
				m.Input.SetValue("")
				m.ShowInfoBar = !m.ShowInfoBar
				m.updateLayout()
				feedback := "info bar off"
				if m.ShowInfoBar {
					feedback = "info bar on"
				}
				// Persist best-effort, mirroring the theme-apply SaveConfig
				// call sites; a save failure keeps the view toggle but is
				// surfaced as status text.
				if m.AppConfig != nil {
					show := m.ShowInfoBar
					m.AppConfig.ShowInfoBar = &show
					if err := config.SaveConfig(m.AppConfig); err != nil {
						focusedState.StatusText = "failed to save info bar setting"
					}
				}
				m.ToastMessage = feedback
				m.ToastWarning = false
				m.ToastExpireTime = time.Now().UnixMilli() + 3000
				clearCmd := tea.Tick(3*time.Second, func(t time.Time) tea.Msg {
					return clearToastMsg{}
				})
				m.updateViewport()
				return m, clearCmd
			}
			if cmd == "/timestamps" {
				m.Input.Reset()
				m.Input.SetValue("")
				m.ShowTimestamps = !m.ShowTimestamps
				feedback := "timestamps off"
				if m.ShowTimestamps {
					feedback = "timestamps on"
				}
				// Persist best-effort, mirroring the theme-apply SaveConfig
				// call sites; a save failure keeps the view toggle but is
				// surfaced as status text.
				if m.AppConfig != nil {
					m.AppConfig.ShowTimestamps = m.ShowTimestamps
					if err := config.SaveConfig(m.AppConfig); err != nil {
						focusedState.StatusText = "failed to save timestamps setting"
					}
				}
				// The toggle changes how every cached block renders; mark
				// the transcript dirty. The render pass also discards the
				// block cache whenever the timestamps flag differs from
				// the state it was rendered with.
				m.refreshTranscript()
				m.ToastMessage = feedback
				m.ToastWarning = false
				m.ToastExpireTime = time.Now().UnixMilli() + 3000
				clearCmd := tea.Tick(3*time.Second, func(t time.Time) tea.Msg {
					return clearToastMsg{}
				})
				m.updateViewport()
				return m, clearCmd
			}
			if cmd == "/model" {
				m.Input.Reset()
				m.Input.SetValue("")
				if m.hasActiveAgent() {
					m.ToastMessage = "Models can be changed when all agents are idle"
					m.ToastWarning = true
					m.ToastExpireTime = time.Now().UnixMilli() + 3000
					clearCmd := tea.Tick(3*time.Second, func(t time.Time) tea.Msg {
						return clearToastMsg{}
					})
					m.updateViewport()
					return m, clearCmd
				}
				m.Mode = ViewModelPicker

				// Populate agent types
				m.ModelPickerAgents = append([]string{"orchestrator"}, m.subagentNames()...)

				// Populate stable model references.
				m.ModelPickerModels = []string{"default"}
				if m.AppConfig != nil {
					for _, model := range m.AppConfig.Models {
						m.ModelPickerModels = append(m.ModelPickerModels, model.Reference())
					}
				}

				m.ModelPickerAgentIndex = 0
				m.ModelPickerAgentSelections = make(map[string]int)

				// Load current selections
				for _, agentName := range m.ModelPickerAgents {
					selectedModelRef := ""
					if m.AppConfig != nil && m.AppConfig.AgentModels != nil {
						selectedModelRef = m.AppConfig.AgentModels[agentName]
					}
					foundIdx := 0 // default to 0 ("default")
					for idx, modelRef := range m.ModelPickerModels {
						if modelRef == selectedModelRef {
							foundIdx = idx
							break
						}
					}
					m.ModelPickerAgentSelections[agentName] = foundIdx
				}

				focusedState.RenderedHistory = nil
				m.Viewport.GotoTop()
				m.updateLayout()
				return m, nil
			}
			if cmd == "/new" {
				m.Input.Reset()
				m.Input.SetValue("")
				m.ShowAutocomplete = false
				m.AutocompleteItems = nil
				m.AutocompleteIndex = 0
				if err := m.Root.Reset(); err != nil {
					m.Err = fmt.Errorf("failed to start new conversation: %w", err)
					return m, nil
				}
				m.Focused = m.Root
				m.Pastes = make(map[string]string)
				for _, state := range m.AgentStates {
					state.Transcript = transcriptState{generation: state.Transcript.generation + 1}
					state.StreamingState = common.ContentEvent{}
					state.State = StateIdle
					state.RenderedHistory = nil
					state.CumulativeTokenCount = 0
					state.CachedHistoryLen = 0
					state.CachedHistoryTokens = 0
					state.LastTotalContent = ""
				}
				m.LastFocusedID = ""
				m.Viewport.GotoTop()
				m.updateLayout()
				m.ToastMessage = "new conversation started"
				m.ToastWarning = false
				m.ToastExpireTime = time.Now().UnixMilli() + 3000
				clearCmd := tea.Tick(3*time.Second, func(t time.Time) tea.Msg {
					return clearToastMsg{}
				})
				return m, clearCmd
			}
			if cmd == "/log" {
				m.Input.Reset()
				m.Input.SetValue("")
				entries, err := git.LogCommits(m.CWD, 30)
				if err != nil {
					m.Err = err
					return m, nil
				}
				m.CommitEntries = entries
				m.CommitIndex = 0
				m.CommitDetail = ""
				m.Mode = ViewCommitLog
				m.updateViewport()
				return m, nil
			}
			if cmd == "/rewind" {
				m.Input.Reset()
				m.Input.SetValue("")
				entries := rewindEntriesFromHistory(m.Focused.History())
				if len(entries) == 0 {
					m.ToastMessage = "no messages to rewind to"
					m.ToastWarning = false
					m.ToastExpireTime = time.Now().UnixMilli() + 3000
					clearCmd := tea.Tick(3*time.Second, func(t time.Time) tea.Msg {
						return clearToastMsg{}
					})
					m.updateViewport()
					return m, clearCmd
				}
				m.RewindEntries = entries
				m.RewindIndex = len(entries) - 1 // Default to last user message
				m.RewindCompose = false
				m.Mode = ViewRewind
				m.updateViewport()
				return m, nil
			}
			if cmd == "/rewind-compose" {
				m.Input.Reset()
				m.Input.SetValue("")
				if s := m.GetAgentState(m.Focused.ID()); s.State != StateIdle && s.State != StateContextWarning {
					return m, m.toast("wait until the agent is idle to rewind", true)
				}
				entries := rewindEntriesFromHistory(m.Focused.History())
				if len(entries) == 0 {
					m.ToastMessage = "no messages to rewind to"
					m.ToastWarning = false
					m.ToastExpireTime = time.Now().UnixMilli() + 3000
					clearCmd := tea.Tick(3*time.Second, func(t time.Time) tea.Msg {
						return clearToastMsg{}
					})
					m.updateViewport()
					return m, clearCmd
				}
				m.RewindEntries = entries
				m.RewindIndex = len(entries) - 1 // Default to last user message
				m.RewindCompose = true
				m.Mode = ViewRewind
				m.updateViewport()
				return m, nil
			}
			if cmd == "/subagents" {
				m.Input.Reset()
				m.Input.SetValue("")
				m.ShowAutocomplete = false
				m.AutocompleteItems = nil
				m.SubagentIndex = 0
				m.SubagentDetail = false
				m.Mode = ViewSubagents
				m.Viewport.GotoTop()
				m.updateViewport()
				return m, nil
			}
			// /themes [name] - list available plugin themes, or apply one.
			// "/themes" alone opens the picker; "/themes <name>" applies by
			// bare name or by namespaced ID. The "name" branch lives below.
			if cmd == "/themes" {
				m.Input.Reset()
				m.Input.SetValue("")
				if len(m.ThemeEntries) == 0 {
					m.ToastMessage = "no plugin themes installed"
					m.ToastExpireTime = time.Now().UnixMilli() + 3000
					clearCmd := tea.Tick(3*time.Second, func(t time.Time) tea.Msg {
						return clearToastMsg{}
					})
					m.updateViewport()
					return m, clearCmd
				}
				// Default the cursor to the currently active theme (or 0).
				m.ThemeIndex = 0
				for i, t := range m.ThemeEntries {
					if t.ID == m.SelectedTheme || (t.ID == "default" && (m.SelectedTheme == "" || m.SelectedTheme == "default")) {
						m.ThemeIndex = i
						break
					}
				}
				m.Mode = ViewThemes
				m.updateViewport()
				return m, nil
			}
			if strings.HasPrefix(cmd, "/themes ") {
				// User supplied a name; resolve and apply inline.
				name := strings.TrimSpace(strings.TrimPrefix(cmd, "/themes "))
				m.Input.Reset()
				m.Input.SetValue("")
				if name == "" {
					m.Mode = ViewThemes
					m.updateViewport()
					return m, nil
				}
				info := m.FindTheme(name)
				if info == nil {
					m.ToastMessage = "theme not found: " + name
					m.ToastExpireTime = time.Now().UnixMilli() + 3000
					clearCmd := tea.Tick(3*time.Second, func(t time.Time) tea.Msg {
						return clearToastMsg{}
					})
					m.updateViewport()
					return m, clearCmd
				}
				if err := m.ApplyTheme(info); err != nil {
					m.ToastMessage = "theme apply failed: " + err.Error()
					m.ToastExpireTime = time.Now().UnixMilli() + 4000
				} else {
					m.ToastMessage = "theme applied: " + info.ThemeName
					m.ToastExpireTime = time.Now().UnixMilli() + 3000
					if m.AppConfig != nil {
						m.AppConfig.Theme = info.ID
						if err := config.SaveConfig(m.AppConfig); err != nil {
							// The theme IS applied for this session, but a
							// degraded config (config.json existed but could
							// not be read/parsed) makes SaveConfig refuse to
							// overwrite it: say so instead of silently
							// dropping the user's choice on the next start.
							focusedState.StatusText = "settings changed but won't persist: " + err.Error()
						}
					}
				}
				clearCmd := tea.Tick(4*time.Second, func(t time.Time) tea.Msg {
					return clearToastMsg{}
				})
				m.updateViewport()
				return m, clearCmd
			}

			// Plugin command handler dispatch.
			//
			// If the input matches a registered plugin command AND a
			// CommandHandler is wired (see cmd/late/main.go), run the
			// handler ASYNCHRONOUSLY against the trailing args — a slow
			// plugin script must not freeze input and rendering. The
			// handler may:
			//   - return handled=true with non-empty output → toast
			//     "executed <name>: <first line>"; run ends here.
			//   - return handled=true with empty output  → silent toast.
			//   - return handled=true with err != nil    → error toast.
			//   - return handled=false                   → fall through to
			//     the legacy "dispatch as a plain prompt" path below
			//     (handled in pluginCommandResultMsg).
			if isPluginCmd(cmd, m.PluginCommands) && m.CommandHandler != nil {
				parts := strings.Fields(cmd)
				if len(parts) > 0 {
					name := parts[0]
					args := parts[1:]

					// Record in input history immediately
					if len(m.InputHistory) == 0 || m.InputHistory[len(m.InputHistory)-1] != cmd {
						m.InputHistory = append(m.InputHistory, cmd)
					}
					m.HistoryIndex = -1
					m.HistoryWorking = ""

					// Clear input box and dismiss autocomplete
					m.Input.Reset()
					m.Input.SetValue("")
					m.ShowAutocomplete = false
					m.AutocompleteItems = nil

					// Mark plugin command as running (displays animated ghost text & blocks input)
					m.RunningPluginAction = name
					m.RunningPluginActionVisibleAfter = time.Time{}

					return m, func() tea.Msg {
						output, handled, hErr := m.CommandHandler(context.Background(), name, args)
						return pluginCommandResultMsg{
							cmd:     cmd,
							name:    name,
							output:  output,
							handled: handled,
							err:     hErr,
						}
					}
				}
			}

			// Plugin-provided slash commands — check if the input is a registered plugin command
			if isPluginCmd(cmd, m.PluginCommands) {
				// Plugin commands without a handler are dispatched as regular
				// user prompts to the agent. The plugin's registered skills,
				// tools, and MCP servers handle the semantics.
				// Fall through to normal submission below.
			}

			// Run the full submit pipeline (preflight context warning,
			// attachment re-validation, paste expansion, plugin message
			// hooks, history, and orchestrator submission).
			return m.submitMessage(input)

		case "alt+enter":
			m.Input.InsertString("\n")
			return m, nil

		case "shift+home":
			m.Viewport.GotoTop()
			m.updateViewport()
			return m, nil

		case "shift+end":
			m.Viewport.GotoBottom()
			m.updateViewport()
			return m, nil

		case "home":
			if m.Input.Value() == "" {
				m.Viewport.GotoTop()
				m.updateViewport()
				return m, nil
			}
			return m, nil

		case "end":
			if m.Input.Value() == "" {
				m.Viewport.GotoBottom()
				m.updateViewport()
				return m, nil
			}
			return m, nil

		case "up":
			if m.Mode == ViewChat && m.isAtExactInputStart() {
				return m.navigateHistory(-1), nil
			}

		case "down":
			if m.Mode == ViewChat && m.isAtExactInputEnd() {
				return m.navigateHistory(1), nil
			}

		case "tab":
			// Allow focus switching regardless of agent state
			all := []common.Orchestrator{m.Root}
			for _, child := range m.Root.Children() {
				if !m.GetAgentState(child.ID()).Closed {
					all = append(all, child)
				}
			}

			idx := -1
			for i, a := range all {
				if a.ID() == m.Focused.ID() {
					idx = i
					break
				}
			}

			next := (idx + 1) % len(all)
			m.Focused = all[next]
			// Initialize state if missing
			m.GetAgentState(m.Focused.ID())
			m.updateViewport()
			return m, nil

		case "y", "Y":
			if focusedState.State == StateConfirmTool && focusedState.PendingConfirm != nil && m.Input.Value() == "" {
				focusedState.PendingConfirm.ResultCh <- "y"
				focusedState.PendingConfirm = nil
				focusedState.State = StateThinking
				m.updateViewport()
				return m, nil
			}

		case "n", "N":
			if focusedState.State == StateConfirmTool && focusedState.PendingConfirm != nil && m.Input.Value() == "" {
				focusedState.PendingConfirm.ResultCh <- "n"
				focusedState.PendingConfirm = nil
				focusedState.State = StateThinking
				m.updateViewport()
				return m, nil
			}

		case "s", "S", "p", "P", "g", "G":
			if focusedState.State == StateConfirmTool && focusedState.PendingConfirm != nil && m.Input.Value() == "" {
				focusedState.PendingConfirm.ResultCh <- msg.String()
				focusedState.PendingConfirm = nil
				focusedState.State = StateThinking
				m.updateViewport()
				return m, nil
			}

		}

	case McpStatusMsg:
		s := m.GetAgentState(m.Root.ID())
		if msg.Text == "" {
			s.StatusText = ""
			return m, nil
		}
		s.StatusText = msg.Text
		m.ToastMessage = msg.Text
		m.ToastWarning = msg.Warning
		m.ToastExpireTime = time.Now().UnixMilli() + 3000
		// The toast carries its own expiry above: schedule the clear tick
		// instead of clearing on the next loop iteration. The old
		// immediate-clear command erased the toast the moment Bubble Tea ran
		// the command — one rendered frame — making the toast invisible even
		// though the expiry was set for 3s.
		return m, tea.Tick(3*time.Second, func(t time.Time) tea.Msg {
			return clearToastMsg{}
		})

	case ToastMsg:
		m.ToastMessage = msg.Text
		m.ToastWarning = msg.Warning
		duration := msg.Duration
		if duration <= 0 {
			duration = 3 * time.Second
		}
		m.ToastExpireTime = time.Now().UnixMilli() + duration.Milliseconds()
		return m, tea.Tick(duration, func(t time.Time) tea.Msg {
			return clearToastMsg{}
		})

	case BootstrapStatusMsg:
		m.BootstrapStatus = msg.Text
		if msg.RefreshView {
			m.updateViewport()
		}
		if !msg.Active {
			m.ToastMessage = msg.Text
			m.ToastWarning = msg.Warning
			m.ToastExpireTime = time.Now().UnixMilli() + 3000
			m.BootstrapStatus = ""
			return m, tea.Tick(3*time.Second, func(t time.Time) tea.Msg {
				if msg.NextToast != nil {
					return *msg.NextToast
				}
				return clearToastMsg{}
			})
		}
		return m, nil

	case DiagnosticMsg:
		// Mid-session diagnostics (hook timeouts/errors, dropped-progress-
		// event notices) surface as a WARNING toast instead of raw stderr
		// writes, which would paint text over the alt-screen. A toast —
		// unlike a stderr line — cannot duplicate or displace the footer
		// status row. Empty text is ignored (nothing to report).
		if msg.Text == "" {
			return m, nil
		}
		text := msg.Text
		// The toast lives in the status bar; a long hook error must not
		// wrap or overflow it. Truncate to the terminal width with the
		// same ellipsis helper the bar itself uses at render time.
		if m.Width > 0 {
			text = m.truncateWithEllipsis(text, m.Width)
		}
		m.ToastMessage = text
		m.ToastWarning = true
		m.ToastExpireTime = time.Now().UnixMilli() + 6000
		m.updateViewport()
		return m, tea.Tick(6*time.Second, func(t time.Time) tea.Msg {
			return clearToastMsg{}
		})

	case OrchestratorEventMsg:
		s := m.GetAgentState(msg.Event.OrchestratorID())
		// restoredToast delivers the recovery toast through the existing
		// ToastMsg handler when the RecoveryEvent branch below reports that
		// the retried attempt actually produced a response; it is returned
		// after the event switch below.
		var restoredToast tea.Cmd
		// spawnedToast briefly announces a new subagent. It is a toast rather
		// than status text because the parent stays blocked on the subagent,
		// so status text would sit in the bar for the subagent's whole run.
		var spawnedToast tea.Cmd
		// contextExceededToastCmd surfaces the context-exhaustion guidance —
		// including the executor guard's compaction outcome ("auto-compacted
		// (saved ~N tokens), retrying" or the unavailable/failed wording) —
		// as a warning toast. No TUI-side compaction runs here: the
		// executor's guard already did (or could not do) the work.
		var contextExceededToastCmd tea.Cmd

		switch event := msg.Event.(type) {
		case common.ContentEvent:
			s.Perf.observe(event, time.Now())
			if isPrefillOnly(event) {
				// Only prompt-evaluation progress: nothing is streaming yet, so the
				// agent stays in its "thinking" state.
				return m, nil
			}
			if s.RetryVerb != "" {
				s.StatusText = ""
				switch s.RetryVerb {
				case retryVerbRejectedByAPI:
					restoredToast = func() tea.Msg {
						return ToastMsg{Text: "request accepted after retry", Duration: 2 * time.Second}
					}
				case retryVerbIncompleteReasoning:
					restoredToast = func() tea.Msg {
						return ToastMsg{Text: "response recovered after retry", Duration: 2 * time.Second}
					}
				default:
					restoredToast = func() tea.Msg {
						return ToastMsg{Text: "connection regained", Duration: 2 * time.Second}
					}
				}
				s.RetryVerb = ""
				s.StreamingStyledCache = ""
				s.StreamingChunkCount = 0
			}
			if strings.Contains(s.StatusText, "retry ") {
				s.StatusText = ""
			}
			s.StreamingState = event
			if s.State != StateConfirmTool {
				s.State = StateStreaming
			}
			s.Usage = event.Usage
			// Keep the previous count during deltas without provider usage.
			// Local tokenization runs only after the message is saved to history.
			if event.Usage.TotalTokens > 0 {
				s.CumulativeTokenCount = event.Usage.TotalTokens
				s.LastRealTokenCount = event.Usage.TotalTokens
				s.CachedHistoryLen = len(m.Focused.History())
			} else if event.Completed {
				orch := m.FindOrchestrator(event.ID)
				if orch == nil {
					orch = m.Focused
				}
				history := orch.History()
				s.CachedHistoryTokens = common.CalculateHistoryTokens(history, orch.SystemPrompt(), orch.ToolDefinitions())
				s.CachedHistoryLen = len(history)
				s.CumulativeTokenCount = s.CachedHistoryTokens
			}

			if event.Completed {
				s.Transcript.generation++
				s.Transcript.busy = false
			}
			s.Transcript.dirty = true
			// Presentation is coalesced by the frame clock.
			if event.ID == m.Focused.ID() {
				m.updateViewport()
			}
		case common.StatusEvent:
			switch event.Status {
			case "thinking":
				s.Perf.begin(time.Now())
				s.Transcript.generation++
				s.Transcript.busy = false
				if s.State != StateConfirmTool {
					s.State = StateThinking
				}
				// The agent is productive again: clear any error box pinned
				// by a previous failure. Recovery is announced by the
				// dedicated RecoveryEvent branch below (the orchestrator
				// emits it when the retried attempt actually succeeds), so
				// clearing the retry verb here is only a silent safety net
				// for a dropped RecoveryEvent — no toast.
				if s.Error != nil {
					s.Error = nil
				}
				s.RetryVerb = ""
				s.StatusText = "Working..."
				s.StreamingState = common.ContentEvent{ID: event.ID}
				// Clear streaming render cache for new turn
				s.StreamingStyledCache = ""
				s.StreamingChunkCount = 0
			case "closed":
				s.Perf.abort()
				s.State = StateIdle
				s.StatusText = "Closed"
				s.Closed = true
				// A turn that ended closed must not produce a recovery
				// toast on the next turn.
				s.RetryVerb = ""
				// If the focused agent closed, switch back to parent (if any) or root
				if event.ID == m.Focused.ID() && s.State == StateIdle {
					if m.Focused.Parent() != nil {
						m.Focused = m.Focused.Parent()
					} else {
						m.Focused = m.Root
					}
					m.updateViewport()
				}
			case "error":
				s.Perf.abort()
				s.State = StateIdle
				if event.Error != nil && event.Error.Error() == "image_unsupported" {
					s.StatusText = "Model does not support images"
					s.RenderedHistory = nil // Re-render to remove rolled-back message
				} else if event.Error != nil && event.Error.Error() == "image_unsupported_in_history" {
					// The offending image lives in a message the rollback
					// could not remove (a tool result), so the history still
					// holds it and every retry fails the same way: point the
					// user at /rewind or /new. Nothing was rolled back, so
					// RenderedHistory is kept (no re-render needed) and Error
					// stays nil so the transcript does not paint an error card.
					s.StatusText = "Model does not support images — use /rewind or /new to remove it from history"
				} else {
					s.StatusText = fmt.Sprintf("Error: %v", event.Error)
					s.Error = event.Error
					// Context exhaustion (Phase B): the executor's guard
					// already ran its compaction rounds before this event
					// surfaced, so nothing is recovered here — but the
					// error text carries the compaction outcome ("context
					// limit hit — auto-compacted (saved ~N tokens), …" or
					// the unavailable/failed wording) and the transcript
					// error branch renders the dedicated context-limit
					// card from it. Keep the warning toast for visibility.
					if errors.Is(event.Error, client.ErrContextExceeded) {
						eventError := event.Error
						contextExceededToastCmd = func() tea.Msg {
							return ToastMsg{
								Text:     eventError.Error(),
								Warning:  true,
								Duration: 8 * time.Second,
							}
						}
					}
				}
				// A turn that ended in error must not produce a recovery
				// toast on the next turn.
				s.RetryVerb = ""
				// We don't clear rendered history so user can see what happened
			default:
				s.State = StateIdle
				s.StatusText = "Ready"
				s.StreamingStyledCache = ""
				s.StreamingChunkCount = 0
			}
			if event.ID == m.Focused.ID() {
				m.updateViewport()
			}
		case common.RetryEvent:
			// A stream attempt failed and the executor is retrying after
			// event.Delay. The agent stays busy (the spinner keeps running)
			// while retaining the partial output so it does not abruptly vanish.
			s.Transcript.generation++
			s.Transcript.busy = false
			s.State = StateThinking
			// The failure class decides the verb: an HTTP 400 is the API
			// rejecting the request body, not a lost connection. Context
			// exhaustion is its own verb — the executor guard compacted
			// history and the retry is immediate (event.Delay 0); the
			// wrapped outcome ("… auto-compacted (saved ~N tokens) …")
			// replaces the generic backoff tail.
			retryVerb := retryVerbConnectionLost
			var retryStatusErr *client.StatusError
			if errors.Is(event.Err, client.ErrContextExceeded) {
				retryVerb = strings.TrimSpace(strings.TrimPrefix(event.Err.Error(), client.ContextExceededGuidance))
				s.StatusText = fmt.Sprintf("%s — retrying", retryVerb)
				s.StreamingStyledCache = ""
				s.StreamingChunkCount = 0
				s.RetryVerb = retryVerbContextCompacted
				if event.ID == m.Focused.ID() {
					m.updateViewport()
				}
				break
			}
			if errors.Is(event.Err, common.ErrIncompleteReasoningResponse) {
				retryVerb = retryVerbIncompleteReasoning
			} else if errors.As(event.Err, &retryStatusErr) && retryStatusErr.StatusCode == http.StatusBadRequest {
				retryVerb = retryVerbRejectedByAPI
			}
			// The status line is rendered once and never refreshed, so the
			// wording deliberately uses the past tense: "after Xs backoff"
			// is accurate once the wait completes, whereas "retrying in Xs"
			// would imply a live countdown that never ticks and could linger
			// on screen while the next attempt already streams.
			s.StatusText = fmt.Sprintf("%s — retry %d/%d after %s backoff", retryVerb, event.Attempt, event.MaxAttempts, event.Delay.Truncate(100*time.Millisecond))
			// Clear streaming render cache for the failed attempt
			s.StreamingStyledCache = ""
			s.StreamingChunkCount = 0
			s.RetryVerb = retryVerb
			if event.ID == m.Focused.ID() {
				m.updateViewport()
			}
		case common.RecoveryEvent:
			s.Perf.recovered(time.Now())
			// The retried attempt actually produced a response — announce it
			// immediately instead of guessing on the next turn's thinking
			// event (which may never come before content streams).
			s.Transcript.generation++
			s.State = StateThinking
			if s.RetryVerb != "" {
				s.StatusText = ""
				switch s.RetryVerb {
				case retryVerbRejectedByAPI:
					restoredToast = func() tea.Msg {
						return ToastMsg{Text: "request accepted after retry", Duration: 2 * time.Second}
					}
				case retryVerbIncompleteReasoning:
					restoredToast = func() tea.Msg {
						return ToastMsg{Text: "response recovered after retry", Duration: 2 * time.Second}
					}
				case retryVerbContextCompacted:
					restoredToast = func() tea.Msg {
						return ToastMsg{Text: "request accepted after context compaction", Duration: 2 * time.Second}
					}
				default:
					restoredToast = func() tea.Msg {
						return ToastMsg{Text: "connection regained", Duration: 2 * time.Second}
					}
				}
				s.RetryVerb = ""
			} else {
				// Recovery for an agent whose retry verb was already cleared
				// (e.g. a stop raced the recovery): keep the status clean.
				s.StatusText = ""
			}
			if event.ID == m.Focused.ID() {
				m.updateViewport()
			}
		case common.ChildAddedEvent:
			label := "subagent"
			switchedView := false
			if event.Child != nil {
				label = formatAgentBreadcrumb(event.Child.ID())
				if m.AutoSwitchViewOnSpawn {
					m.Focused = event.Child
					// Initialize state if missing, the same way the tab
					// handler does when it reaches this agent.
					m.GetAgentState(event.Child.ID())
					switchedView = true
				}
			}
			spawnedToast = func() tea.Msg {
				text := label + " spawned"
				if !switchedView {
					text += " · tab to view"
				}
				return ToastMsg{Text: text, Duration: 2 * time.Second}
			}
			m.updateViewport()
		case common.StopRequestedEvent:
			s.Perf.abort()
			s.Transcript.generation++
			s.Transcript.busy = false
			s.PendingStop = false
			s.State = StateIdle
			s.StatusText = "Stopped"
			// A turn that ended in a user stop must not produce a recovery
			// toast on the next turn.
			s.RetryVerb = ""
			s.RenderedHistory = nil
			s.StreamingStyledCache = ""
			s.StreamingChunkCount = 0
			if event.ID == m.Focused.ID() {
				m.updateViewport()
			}
		case common.MessageQueuedEvent:
			if event.ID == m.Focused.ID() {
				m.updateViewport()
			}
		}

		var eventCmds []tea.Cmd
		if restoredToast != nil {
			eventCmds = append(eventCmds, restoredToast)
		}
		if spawnedToast != nil {
			eventCmds = append(eventCmds, spawnedToast)
		}
		if contextExceededToastCmd != nil {
			eventCmds = append(eventCmds, contextExceededToastCmd)
		}
		if len(eventCmds) > 0 {
			return m, tea.Batch(eventCmds...)
		}

	case ConfirmRequestMsg:
		s := m.GetAgentState(msg.OrchestratorID)
		s.State = StateConfirmTool
		msg.preview = buildApprovalPreview(msg.ToolCall)
		s.PendingConfirm = &msg
		m.updateViewport()
		return m, nil

	}

	return m, nil
}

// submitMessage runs the full "user pressed Enter" pipeline for a message:
// preflight context warning, attachment re-validation, paste expansion,
// plugin message hooks (onMessageSend), input history, and orchestrator
// submission. Returns the model without submitting when the context is
// exhausted or the input was otherwise rejected.
func (m Model) submitMessage(input string) (Model, tea.Cmd) {
	focusedState := m.GetAgentState(m.Focused.ID())

	// Preflight context check
	maxTokens := m.Focused.MaxTokens()
	if focusedState.State == StateIdle && maxTokens > 0 && !focusedState.ContextWarningShown {
		// Use 10% safety margin (90% threshold)
		threshold := 0.9
		if float64(focusedState.CumulativeTokenCount) >= float64(maxTokens)*threshold {
			focusedState.State = StateContextWarning
			focusedState.ContextWarningShown = true
			m.updateViewport()
			return m, nil
		}
	}

	// Re-validate attachments in case the model changed since file selection
	if len(m.AttachedFiles) > 0 && !m.Focused.SupportsVision() {
		var filtered []string
		for _, f := range m.AttachedFiles {
			data, err := os.ReadFile(f)
			if err != nil {
				continue
			}
			mimeType := http.DetectContentType(data)
			if !strings.HasPrefix(mimeType, "image/") {
				filtered = append(filtered, f)
			}
		}
		if len(filtered) != len(m.AttachedFiles) {
			m.AttachedFiles = filtered
			focusedState.StatusText = "Images dropped: model no longer supports vision"
			return m, nil
		}
	}

	// Replace pasted placeholders with original content. Use a
	// single left-to-right pass so a paste whose content contains
	// another paste's placeholder token is never corrupted.
	expandedInput := expandPastes(input, m.Pastes)

	// While a tool approval is pending the agent is blocked on it, so a typed
	// reply cannot be queued for later: it is the user's answer. Deny the call
	// and hand the agent the reason instead of leaving the prompt unanswered.
	if focusedState.State == StateConfirmTool && focusedState.PendingConfirm != nil {
		return m.denyPendingWithReason(focusedState, expandedInput), nil
	}

	if m.MessageHook == nil {
		// No plugin onMessageSend hooks registered — submit synchronously,
		// unchanged from before hooks existed.
		if err := m.Focused.Submit(expandedInput, m.AttachedFiles); err != nil {
			m.Err = err
			return m, nil
		}
		return m.finishSubmit(m.Focused, expandedInput), nil
	}

	// A plugin registered onMessageSend hooks: each one runs an external
	// script, bounded by a 15s timeout apiece (internal/plugin/hooks.go).
	// Run them off the Bubble Tea update loop (Update() must return before
	// the program can process the next message or repaint) so a slow or
	// misbehaving hook can't freeze the Bubble Tea update loop. Snapshot and
	// clear the editor immediately, then lock it. The running indicator is
	// delayed so fast hooks do not flash it. If the eventual Submit fails, the
	// result handler restores this exact draft and its files.
	target := m.Focused
	attachedFiles := append([]string(nil), m.AttachedFiles...)
	hook := m.MessageHook
	m.Input.Reset()
	m.Input.SetValue("")
	m.AttachedFiles = nil
	m.ShowAutocomplete = false
	m.AutocompleteItems = nil
	m.RunningPluginAction = "message hooks"
	m.RunningPluginActionVisibleAfter = time.Now().Add(messageHookIndicatorDelay)
	m.updateViewport()
	return m, func() tea.Msg {
		return messageHookResultMsg{
			target:        target,
			attachedFiles: attachedFiles,
			draft:         input,
			input:         expandedInput,
			submitted:     applyMessageHook(hook, expandedInput),
		}
	}
}

// denyPendingWithReason answers the focused agent's pending tool approval with
// a denial that carries the user's own words, and clears the editor.
func (m Model) denyPendingWithReason(state *AppState, reason string) Model {
	state.PendingConfirm.ResultCh <- denyReasonPrefix + reason
	state.PendingConfirm = nil
	state.State = StateThinking

	if len(m.InputHistory) == 0 || m.InputHistory[len(m.InputHistory)-1] != reason {
		m.InputHistory = append(m.InputHistory, reason)
	}
	m.Pastes = make(map[string]string)
	m.HistoryIndex = -1
	m.HistoryWorking = ""
	m.Input.Reset()
	m.Input.SetValue("")
	m.updateViewport()
	return m
}

// finishSubmit performs the bookkeeping that follows a successful
// target.Submit call: input-history append (deduped), paste/history-nav
// reset, input box clear, and the idle/context-warning -> thinking state
// transition. Shared by submitMessage's synchronous (no onMessageSend
// hooks) and async (messageHookResultMsg) paths so both leave the model
// in the same state. target is passed explicitly (rather than read from
// m.Focused) because the async path must target whichever agent was
// focused when Enter was pressed, even if focus has since changed.
func (m Model) finishSubmit(target common.Orchestrator, expandedInput string) Model {
	focusedState := m.GetAgentState(target.ID())

	// Save to input history (avoid consecutive duplicates)
	if len(m.InputHistory) == 0 || m.InputHistory[len(m.InputHistory)-1] != expandedInput {
		m.InputHistory = append(m.InputHistory, expandedInput)
	}
	m.Pastes = make(map[string]string)
	m.HistoryIndex = -1
	m.HistoryWorking = ""

	m.Input.Reset()
	m.Input.SetValue("")
	m.AttachedFiles = nil // Clear attachments after submit

	// Only update state to thinking if it was idle, else let it stay in its current busy state
	if focusedState.State == StateIdle || focusedState.State == StateContextWarning {
		focusedState.State = StateThinking
		focusedState.ContextWarningShown = false // Reset after successful submission
	}
	// Token count will be calculated in ContentEvent handler
	m.updateViewport()
	return m
}

func (m *Model) updateLayout() {
	if m.Width == 0 || m.Height == 0 {
		return
	}

	availableWidth := m.Width
	if m.ShowTodoPane && m.Width >= 85 {
		availableWidth = m.Width - todoPaneWidth
	} else if m.ShowTodoPane && m.Width < 85 {
		m.ShowTodoPane = false
		m.TodoPaneFocused = false
	}
	m.Input.SetWidth(m.Width - 2)

	oldWidth := m.Viewport.Width()
	m.Viewport.SetWidth(availableWidth)
	if oldWidth != availableWidth {
		for _, s := range m.AgentStates {
			s.RenderedHistory = nil
		}
	}
	// Reserve one extra footer row while the info bar is shown
	// (mirrors the StatusBarHeight reservation above).
	infoH := m.infoBarHeight()

	vHeight := m.Height - (m.Input.Height() + 1) - StatusBarHeight - AppPadding - infoH
	if m.Mode == ViewModelPicker {
		vHeight = m.Height - 3 - StatusBarHeight - AppPadding - infoH
	}

	// Reserve space for autocomplete dropdown
	autoH := m.autocompleteHeight()
	if autoH > 0 {
		vHeight -= autoH
	}

	if vHeight < 1 {
		vHeight = 1
	}
	m.Viewport.SetHeight(vHeight)
	m.TodoScrollOffset = min(m.TodoScrollOffset, m.todoMaxScrollOffset(vHeight))

	// Ensure file picker also respects the layout height to prevent pushing the status bar off-screen
	// We subtract StatusBarHeight. If we have a 2-line picker status bar, we subtract 3.
	// The info bar never renders while the picker is open, so infoBarHeight()
	// contributes nothing in that mode.
	fpHeight := m.Height - 3 - m.infoBarHeight()
	if fpHeight < 1 {
		fpHeight = 1
	}
	m.FilePicker.SetHeight(fpHeight)

	m.updateViewport()
}

// updateAutocomplete checks if the input looks like a slash command and updates
// the autocomplete dropdown items.
func (m *Model) updateAutocomplete() {
	// An @-mention at the cursor takes precedence: it can appear anywhere in
	// the prompt, while slash commands only exist at its very start.
	if m.updateFileAutocomplete() {
		return
	}

	input := m.Input.Value()

	// Only show autocomplete when input starts with "/" and has no space yet
	if strings.HasPrefix(input, "/") && !strings.Contains(input, " ") {
		if m.autocompleteDismissed == input {
			m.closeAutocomplete()
			return
		}
		m.autocompleteDismissed = ""
		prefix := strings.ToLower(input)
		var matches []CommandDef
		for _, cmd := range AvailableCommands {
			if strings.HasPrefix(strings.ToLower(cmd.Name), prefix) {
				matches = append(matches, cmd)
			}
		}
		// Plugin-provided commands (deduplicated against built-in commands)
		builtinSet := make(map[string]bool, len(AvailableCommands))
		for _, c := range AvailableCommands {
			builtinSet[strings.ToLower(c.Name)] = true
		}
		for _, cmd := range m.PluginCommands {
			if builtinSet[strings.ToLower(cmd)] {
				continue // skip plugin commands that shadow built-in commands
			}
			if strings.HasPrefix(strings.ToLower(cmd), prefix) {
				matches = append(matches, CommandDef{Name: cmd})
			}
		}
		if len(matches) > 0 {
			sort.Slice(matches, func(i, j int) bool {
				return strings.ToLower(matches[i].Name) < strings.ToLower(matches[j].Name)
			})
			if m.AutocompleteKind != autocompleteCommand {
				m.AutocompleteIndex = 0
				m.AutocompleteOffset = 0
			}
			m.ShowAutocomplete = true
			m.AutocompleteKind = autocompleteCommand
			m.AutocompleteItems = matches
			if m.AutocompleteIndex >= len(matches) {
				m.AutocompleteIndex = 0
				m.AutocompleteOffset = 0
			}
			return
		}
	}

	m.autocompleteDismissed = ""
	m.closeAutocomplete()
}

// currentAutocompleteTrigger identifies what the open dropdown is completing,
// so an esc can keep it closed until the user types something different.
func (m Model) currentAutocompleteTrigger() string {
	if query, _, ok := m.fileToken(); ok {
		return "@" + query
	}
	return m.Input.Value()
}

// acceptAutocomplete replaces the current input with the selected command.
func (m Model) acceptAutocomplete() Model {
	if m.AutocompleteKind == autocompleteFile {
		// Reached only when the mention is already complete (Enter on a
		// finished path): close the list and let the message be submitted.
		m.closeAutocomplete()
		return m
	}
	if m.AutocompleteIndex >= 0 && m.AutocompleteIndex < len(m.AutocompleteItems) {
		selected := m.AutocompleteItems[m.AutocompleteIndex].Name
		m.Input.SetValue(selected + " ")
		m.Input.CursorEnd()
	}
	m.ShowAutocomplete = false
	m.AutocompleteItems = nil
	m.AutocompleteIndex = 0
	m.AutocompleteOffset = 0
	return m
}

func (m Model) isAtExactInputStart() bool {
	if m.Input.Line() != 0 {
		return false
	}
	info := m.Input.LineInfo()
	if info.RowOffset != 0 {
		return false
	}
	return m.Input.Column() == 0
}

func (m Model) isAtExactInputEnd() bool {
	if m.Input.Line() != m.Input.LineCount()-1 {
		return false
	}
	info := m.Input.LineInfo()
	if info.RowOffset != info.Height-1 {
		return false
	}
	lines := strings.Split(m.Input.Value(), "\n")
	lastLine := lines[len(lines)-1]
	return m.Input.Column() == utf8.RuneCountInString(lastLine)
}

func (m Model) isAtTopRow() bool {
	if m.Input.Line() != 0 {
		return false
	}
	return m.Input.LineInfo().RowOffset == 0
}

func (m Model) isAtBottomRow() bool {
	if m.Input.Line() != m.Input.LineCount()-1 {
		return false
	}
	info := m.Input.LineInfo()
	return info.RowOffset == info.Height-1
}

// navigateHistory navigates the input history by `dir` steps (+1 forward, -1 backward).
// When first entering history browsing, the current input is saved as the "working"
// buffer so it can be restored when the user navigates past the newest entry.
func (m Model) navigateHistory(dir int) Model {
	currentInput := m.Input.Value()
	historyLen := len(m.InputHistory)

	if historyLen == 0 {
		return m
	}

	if m.HistoryIndex == -1 {
		m.HistoryWorking = currentInput
		if dir < 0 {
			// First press of ↑: go to the newest (last) entry
			m.HistoryIndex = historyLen - 1
			m.Input.SetValue(m.InputHistory[m.HistoryIndex])
			m.Input.CursorEnd()
			return m
		}
		return m
	}

	newIndex := m.HistoryIndex + dir

	if newIndex < 0 {
		// Already at the oldest entry
		return m
	}

	if newIndex >= historyLen {
		// Past the newest entry: restore working buffer
		m.HistoryIndex = -1
		m.Input.SetValue(m.HistoryWorking)
		m.Input.CursorEnd()
		return m
	}

	m.HistoryIndex = newIndex
	m.Input.SetValue(m.InputHistory[newIndex])
	m.Input.CursorEnd()
	return m
}

func (m Model) interruptFocusedAgent() (Model, tea.Cmd) {
	drained := m.Focused.DrainQueuedMessages()
	if len(drained) > 0 {
		restored := strings.Join(drained, "\n")
		curr := m.Input.Value()
		if curr != "" {
			m.Input.SetValue(restored + "\n" + curr)
		} else {
			m.Input.SetValue(restored)
		}
		m.Input.CursorEnd()

		for i := len(drained) - 1; i >= 0; i-- {
			if len(m.InputHistory) > 0 && m.InputHistory[len(m.InputHistory)-1] == drained[i] {
				m.InputHistory = m.InputHistory[:len(m.InputHistory)-1]
			}
		}
	}

	focusedState := m.GetAgentState(m.Focused.ID())
	if focusedState.State == StateConfirmTool && focusedState.PendingConfirm != nil {
		focusedState.PendingConfirm.ResultCh <- "n"
		focusedState.PendingConfirm = nil
		focusedState.PendingStop = true
		focusedState.State = StateStopping
		focusedState.StatusText = "Stopping..."
		focusedState.TokenCount = 0
		m.Focused.Cancel()
		m.updateViewport()
		return m, nil
	}
	if focusedState.State == StateThinking || focusedState.State == StateStreaming || focusedState.State == StateStopping {
		focusedState.PendingStop = true
		focusedState.State = StateStopping
		focusedState.StatusText = "Stopping..."
		focusedState.TokenCount = 0
		m.Focused.Cancel()
		m.updateViewport()
		return m, nil
	}
	if len(drained) > 0 {
		m.updateViewport()
	}
	return m, nil
}

// newPasteToken returns a human-readable placeholder for a multi-line paste
// (e.g. "[Pasted #5 lines 9f3a2c]") with a unique, collision-resistant suffix,
// records the mapping in m.Pastes, and returns the token. The random suffix
// makes it practically impossible for pasted content to contain a placeholder
// string, which previously caused the submit-time expansion to clobber one
// paste with another ("paste-placeholder collision on submit").
func (m *Model) newPasteToken(lineCount int, text string) string {
	if m.Pastes == nil {
		m.Pastes = make(map[string]string)
	}
	base := fmt.Sprintf("[Pasted #%d lines", lineCount)
	token := fmt.Sprintf("%s %08x]", base, rand.Uint32())
	for counter := 2; ; counter++ {
		if _, exists := m.Pastes[token]; !exists {
			break
		}
		token = fmt.Sprintf("%s %08x-%d]", base, rand.Uint32(), counter)
	}
	m.Pastes[token] = text
	return token
}

// expandPastes replaces each paste placeholder token in input with its
// original content. It scans left-to-right and only expands tokens that
// appear literally in input, never re-scanning already-expanded content, so a
// paste whose content itself contains a placeholder token (or any text that
// looks like one) is left untouched.
func expandPastes(input string, pastes map[string]string) string {
	if len(pastes) == 0 {
		return input
	}
	var b strings.Builder
	b.Grow(len(input))
	i := 0
	for i < len(input) {
		expanded := false
		for ph, orig := range pastes {
			if strings.HasPrefix(input[i:], ph) {
				b.WriteString(orig)
				i += len(ph)
				expanded = true
				break
			}
		}
		if !expanded {
			b.WriteByte(input[i])
			i++
		}
	}
	return b.String()
}

// isBinary reports whether the given bytes look like binary rather than
// text that should be injected into the chat input.
//
// A paste is treated as binary when any of the following hold:
//   - it contains a NUL byte (definitive binary signal),
//   - it is not valid UTF-8 (images, gzip blobs, encodings, etc.),
//   - more than ~10% of its (non-multibyte) bytes are raw control
//     characters other than benign whitespace.
//
// The whole slice is validated for UTF-8 (cheap, allocation-free) so a
// truncated multibyte sequence at the 8 KiB sampling boundary cannot
// produce a false positive. Control-char scanning is bounded to the
// first 8 KiB for performance on very large pastes.
func isBinary(data []byte) bool {
	if len(data) == 0 {
		return false
	}

	// Valid UTF-8 text is never binary, regardless of length.
	if !utf8.Valid(data) {
		return true
	}

	limit := len(data)
	if limit > 8192 {
		limit = 8192
	}

	// NUL byte is a definitive binary signal.
	for i := 0; i < limit; i++ {
		if data[i] == 0 {
			return true
		}
	}

	// Count raw control bytes (excluding benign whitespace) to catch binary
	// blobs that happen to be valid UTF-8. Only ASCII-range bytes can be raw
	// control characters; multibyte UTF-8 bytes (>= 0x80) are left alone.
	control := 0
	for i := 0; i < limit; i++ {
		b := data[i]
		if b >= 0x80 {
			continue
		}
		switch b {
		case '\t', '\n', '\r', '\v', '\f', ' ':
			// Benign whitespace — not a binary signal.
		default:
			if b < 0x20 || b == 0x7f {
				control++
			}
		}
	}
	return float64(control)/float64(limit) > 0.10
}

// isPluginCmd checks whether the given input is a registered plugin command.
// The command name is matched on the first whitespace-separated field, so
// positional arguments are supported ("/lint file.go" matches "/lint").
func isPluginCmd(input string, pluginCmds []string) bool {
	input = strings.TrimSpace(input)
	fields := strings.Fields(input)
	if len(fields) == 0 {
		return false
	}
	cmd := fields[0]
	for _, pc := range pluginCmds {
		if cmd == pc {
			return true
		}
	}
	return false
}

// SetPluginCommands replaces the model's PluginCommands slice with the provided list.
// This is called from main.go after plugin discovery to register dynamic slash commands.
func (m *Model) SetPluginCommands(commands []string) {
	m.PluginCommands = make([]string, len(commands))
	copy(m.PluginCommands, commands)
}

// ListedPluginCommands returns the list of plugin-provided slash commands
// currently registered. Renamed from `PluginCommands()` to avoid shadowing
// the same-named field on the Model struct (Go would resolve the bare
// identifier inside the method body to the method itself, breaking
// `len(m.PluginCommands)` callers in update.go/view.go).
func (m *Model) ListedPluginCommands() []string {
	if len(m.PluginCommands) == 0 {
		return nil
	}
	result := make([]string, len(m.PluginCommands))
	copy(result, m.PluginCommands)
	return result
}
