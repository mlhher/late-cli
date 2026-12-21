package tui

import (
	"context"
	"fmt"
	"late/internal/client"
	"late/internal/common"
	"late/internal/config"
	"late/internal/git"
	"strings"
	"time"

	"charm.land/bubbles/v2/filepicker"
	"charm.land/bubbles/v2/spinner"
	"charm.land/bubbles/v2/textarea"
	"charm.land/bubbles/v2/viewport"
	tea "charm.land/bubbletea/v2"
	"charm.land/glamour/v2"
)

// ValidationState represents the current state of the TUI interaction.
type ValidationState int

const (
	StateIdle ValidationState = iota
	StateThinking
	StateStreaming
	StateConfirmTool
	StateConfirmSubagent
	StateStopping
	StateContextWarning
)

type ViewState int

const (
	ViewChat ViewState = iota
	ViewHelp
	ViewDump
	ViewSubagent
	ViewFilePicker
	ViewCommitLog
	ViewRewind
	ViewThemes
	ViewModelPicker
	ViewSubagents
)

// Fixed layout heights
const (
	StatusBarHeight = 2
	AppPadding      = 0
	// InfoBarHeight is the extra footer row reserved when the info bar is
	// shown (toggled via /infobar). The info bar is a borderless single
	// line rendered below the status bar.
	InfoBarHeight = 1
)

// CommandDef defines a slash command and its description.
type CommandDef struct {
	Name        string
	Description string
}

// AvailableCommands lists all slash commands available in the TUI.
var AvailableCommands = []CommandDef{
	{Name: "/compose", Description: "Compose a message with an editor"},
	{Name: "/help", Description: "Show help and shortcuts"},
	{Name: "/infobar", Description: "Toggle the info bar"},
	{Name: "/log", Description: "View git commit log"},
	{Name: "/model", Description: "Select AI model for agents"},
	{Name: "/new", Description: "Start fresh conversation"},
	{Name: "/quit", Description: "Exit the application"},
	{Name: "/rewind", Description: "Rewind conversation history"},
	{Name: "/rewind-compose", Description: "Rewind to a prompt and edit it in $EDITOR"},
	{Name: "/subagents", Description: "Inspect loaded subagents"},
	{Name: "/themes", Description: "List and switch themes"},
	{Name: "/timestamps", Description: "Toggle message timestamps"},
	{Name: "/todos", Description: "Toggle live todo progress pane"},
}

// ThemeEntry is a TUI-side view of a plugin-provided theme. It contains
// only the fields needed to render the picker and rebuild a glamour
// renderer at runtime. We keep this struct local to the TUI (rather than
// importing plugin.ThemeInfo directly) to preserve the package layering.
type ThemeEntry struct {
	ID         string         // "<pluginname>:<themename>"
	PluginName string         // plugin that owns the theme
	ThemeName  string         // bare theme name (matches the JSON "name" field)
	Glamour    map[string]any // glamour style overrides, merged into base LateTheme
}

// SubagentEntry is a TUI-side view of a loaded subagent definition used by
// /subagents, /model, and info-bar model resolution without coupling tui to subagent.
type SubagentEntry struct {
	Name            string
	Description     string
	Source          string
	SourcePath      string
	Async           bool
	MaxTurns        int
	Model           string
	Tools           []string
	ToolsSpecified  bool
	DisallowedTools []string
	SystemPrompt    string
	BuiltIn         bool
}

// RenderBlock represents the line bounds of a rendered block in the viewport.
type RenderBlock struct {
	MessageIndex int    // -1 if active/streaming content
	Content      string // raw copyable content
	StartLine    int
	EndLine      int
}

// Retry failure-class verbs, stored in AppState.RetryVerb by the
// common.RetryEvent branch (the same verb the retry status line computes) so
// the recovery toast can match the class of the failure that was retried.
const (
	retryVerbConnectionLost      = "connection lost"
	retryVerbRejectedByAPI       = "request rejected by the API"
	retryVerbIncompleteReasoning = "model stopped during reasoning"
	retryVerbContextCompacted    = "context limit hit — history auto-compacted, retrying"
)

// RewindEntry represents a user message that can be rewound to.
type RewindEntry struct {
	Index   int
	Content string
}

// AppState tracks the interactive state of a single orchestrator.
type AppState struct {
	Transcript           transcriptState
	State                ValidationState
	StreamingState       common.ContentEvent
	PendingConfirm       *ConfirmRequestMsg
	StatusText           string
	RenderedHistory      []string // Cache for rendered messages
	Closed               bool     // Whether the agent has finished its task
	PendingStop          bool     // Whether a stop has been requested
	TokenCount           int      // Estimated token count for current streaming content
	CumulativeTokenCount int      // Total tokens accumulated across entire session (all messages)
	Usage                client.Usage
	Perf                 perfState // inference speed of the current or last model call
	LastRenderTime       int64     // Unix milliseconds of the last render during streaming

	// Streaming render cache: paragraph-chunked incremental rendering
	StreamingStyledCache string // Fully assembled + styled output of all completed paragraphs
	StreamingChunkCount  int    // Number of complete source paragraphs already rendered

	// History token cache
	CachedHistoryTokens int // Cached total token count for completed history
	CachedHistoryLen    int // History length when tokens were last computed
	LastRealTokenCount  int // Last ground-truth token count from the API usage data

	// Performance caches
	LastStreamingContent string   // To avoid re-splitting if content hasn't changed
	LastChunks           []string // Cached result of splitMarkdownChunks
	LastTail             string   // Cached result of splitMarkdownChunks
	LastTotalContent     string   // To avoid redundant Viewport.SetContent calls
	CachedHistoryLines   []string // Completed history, split once for windowed streaming
	CachedHistoryBlocks  []RenderBlock
	CachedHistoryHashes  []uint64 // Content identity for same-length history mutations
	CachedWidth          int      // Viewport width at which history was rendered
	StreamingWindow      bool     // Viewport currently contains only the recent history window
	StreamingWindowStart int      // Full-history line represented by viewport line zero

	RenderBlocks []RenderBlock // Line ranges of rendered blocks

	ContextWarningShown bool // Whether the preflight context warning has been shown for the current input
	Error               error

	// RetryVerb records the failure class of the retry an agent is in:
	// retryVerbConnectionLost ("connection lost") for infra failures or
	// retryVerbRejectedByAPI ("request rejected by the API") for HTTP 400s.
	// It is set by common.RetryEvent and cleared by the next "thinking"
	// status as a silent safety net; recovery is announced separately by
	// the dedicated RecoveryEvent. Empty means the agent is not retrying.
	RetryVerb string

	// ToggledTools holds the tool calls whose expansion differs from the
	// global ShowToolOutput setting; a click on a call's row flips its entry.
	ToggledTools map[string]bool
}

type Model struct {
	cachedScreen   tea.View
	screenReady    bool
	screenDirty    bool
	framePending   bool
	lastFrame      time.Time
	Mode           ViewState
	Input          textarea.Model
	Viewport       viewport.Model
	Err            error
	Width          int
	Height         int
	Renderer       *glamour.TermRenderer
	InspectingTool bool
	LazyHistory    bool // When true, startup renders only the visible tail of history and defers older messages

	// Unified Orchestration
	Root    common.Orchestrator
	Focused common.Orchestrator

	// PluginToolRegistries receives the raw MCP/inline tool diff carried by
	// PluginChangeMsg (e.g. the subagent tool registry, plus the root session
	// registry when RootPluginToolRegistry is not separated for deferred MCP).
	PluginToolRegistries []*common.ToolRegistry

	// RootPluginToolRegistry, when set, receives the root-partitioned tool diff
	// (direct small MCP servers + mcp_search/mcp_call + inline tools) separately
	// from the full raw subagent registry in PluginToolRegistries.
	RootPluginToolRegistry *common.ToolRegistry

	// OnDeferredMCPPrompt updates the root session's deferred MCP prompt index
	// when PluginChangeMsg carries a root tool diff.
	OnDeferredMCPPrompt func(string)

	// Per-Orchestrator states
	AgentStates map[string]*AppState

	// AutoSwitchViewOnSpawn focuses a newly spawned subagent's view on
	// ChildAddedEvent, so the user does not press TAB to switch manually.
	// The reverse direction is always on regardless of this flag: when the
	// focused agent closes, focus returns to its parent (or the root).
	// Set once from cmd/late/main.go after NewModel.
	AutoSwitchViewOnSpawn bool

	// Messenger for async tasks
	Messenger Messenger

	// Active spinner animation
	Spinner spinner.Model

	// File Picker
	FilePicker       filepicker.Model
	AttachedFiles    []string
	ShowFilePicker   bool
	ShowTodoPane     bool
	TodoPaneAuto     bool // opens the pane once todos exist; any manual /todos toggle disarms it
	TodoPaneFocused  bool
	TodoScrollOffset int

	// Info bar (toggled via /infobar, persisted as config show-info-bar).
	// A view-level setting, not per-agent. PermissionMode is the resolved
	// config.PermissionMode* value, set once from cmd/late/main.go. turn
	// times the current or last user turn across all agents.
	ShowInfoBar    bool
	PermissionMode string
	turn           *turnTimer

	// Timestamps (toggled via /timestamps, persisted as config
	// show-timestamps). A view-level setting, not per-agent: when set,
	// every rendered transcript block that carries a message timestamp is
	// prefixed with its [HH:MM:SS] render of the recorded receive time.
	ShowTimestamps bool

	// VTECompat applies sanitizeVTE to every frame: the workaround for VTE
	// terminals painting their profile background after style resets.
	// Resolved from --vte-compat / LATE_VTE_COMPAT / config vte-compat in
	// cmd/late; NewModel defaults it on.
	VTECompat bool

	// graphemeWidth mirrors the renderer's width method: true once the
	// terminal confirmed Unicode mode 2027 (bubbletea then measures by
	// grapheme cluster, like lipgloss), false while it measures by wcwidth,
	// its default. See cellwidth.go.
	graphemeWidth bool

	// Message popup (double-click a transcript message) & Toast tracking
	MessageMenu     *messageMenu
	lastClickX      int
	lastClickY      int
	lastClickAt     int64 // unix ms of the last left click, 0 after a double click
	ToastMessage    string
	ToastExpireTime int64
	ToastWarning    bool
	QuitArmedUntil  int64
	BootstrapStatus string

	// Model and config info (set from main.go after creation)
	ModelName            string // Active model name
	SubagentInfo         string // Subagent model/config description, empty if same as main
	DefaultSubagentModel string // Resolved default subagent model (from late_subagent_model / main fallback)
	CWD                  string // Current working directory, shown in status bar
	ShowCWD              bool   // Whether to show current working directory in status bar
	GitBranch            string // Current git branch name, if in a git repo

	// Subagent inspector & catalog
	SubagentEntries []SubagentEntry
	SubagentIndex   int
	SubagentDetail  bool

	// SafeMode is true when this run ignores every project-local `.late`
	// source: no project plugins, no project skills, no project MCP
	// servers, and no project-local approval allowlists. The status bar
	// advertises this for the whole session so the user always knows that
	// code from the current folder is not being executed.
	SafeMode bool

	// ShowToolOutput expands the detail of every finished tool call (ctrl+r).
	ShowToolOutput bool
	// reportCache holds Markdown-rendered subagent reports, which are costly to
	// rebuild on every transcript frame. It is keyed by theme, width and call.
	reportCache map[string]string

	// Configuration
	AppConfig              *config.Config
	ApplyOrchestratorModel func(config.ModelSetting) tea.Cmd

	// Model picker fields
	ModelPickerAgents          []string
	ModelPickerModels          []string
	ModelPickerAgentIndex      int
	ModelPickerAgentSelections map[string]int

	// Esc confirmation
	EscConfirmPending bool   // Show "are you sure?" when Esc pressed at main view
	escBgContent      string // Saved viewport content to show underneath the dialog

	// Paste detection
	lastInputLen int // Length of input after previous update, to detect pastes
	Pastes       map[string]string

	// Input history (ring buffer via slice)
	InputHistory   []string // Previously submitted prompts, oldest first
	HistoryIndex   int      // Current position: -1 = new input, 0 = oldest, len-1 = newest
	HistoryWorking string   // Temp save of current input when browsing history

	// Commit log view
	CommitEntries []git.CommitEntry
	CommitIndex   int
	CommitDetail  string // Full commit detail when viewing a single commit

	// Rewind view
	RewindEntries []RewindEntry
	RewindIndex   int
	RewindCompose bool // true when ViewRewind was opened via /rewind-compose (Enter edits in $EDITOR)

	// Slash-command autocomplete
	ShowAutocomplete   bool
	AutocompleteItems  []CommandDef
	AutocompleteIndex  int
	AutocompleteOffset int
	AutocompleteKind   autocompleteKind

	// @file completion state (see filecomplete.go).
	autocompleteQuery     string     // file query the open dropdown was ranked for
	autocompleteSig       string     // query + index generation, to skip redundant re-ranking
	autocompleteDismissed string     // trigger the user closed with esc; stays closed until it changes
	fileIdx               *fileIndex // project files for @ completion; nil until the first scan lands
	fileIdxLoading        bool

	// Plugin-provided slash commands (registered at startup from plugins)
	PluginCommands []string // each entry should include leading slash, e.g. "/query"

	// RunningPluginAction describes an asynchronous plugin action currently
	// executing, or is empty when none is running. While set, the input box
	// is locked. RunningPluginActionVisibleAfter can defer its animated status
	// text so short actions do not flash an indicator.
	RunningPluginAction             string
	RunningPluginActionVisibleAfter time.Time

	// Plugin-provided message hook. Set at startup from
	// (*PluginManager).HookedMessage. When nil, outgoing user messages are
	// sent through unchanged; otherwise submitMessage runs it
	// asynchronously (see messageHookResultMsg in update.go).
	MessageHook func(string) string

	// Plugin-provided slash-command handler. Set at startup from
	// (*PluginManager).HandleCommand. When nil, plugin commands fall
	// through to plain-prompt dispatch (legacy behavior).
	//
	// signature: (ctx, name, args) -> (output, handled, err)
	//   - handled=false → caller should submit the original input as a
	//     plain user prompt.
	//   - handled=true && err==nil → handler ran; output may be empty
	//     (silent command) or non-empty (display as toast preview).
	//   - handled=true && err!=nil → surface the error as a toast.
	CommandHandler func(ctx context.Context, name string, args []string) (string, bool, error)

	// SelectedTheme records the namespaced theme id currently in use
	// ("<pluginname>:<themename>"). Empty means the bundled LateTheme.
	SelectedTheme string

	// Theme selector view (Set /themes to enter)
	ThemeEntries []ThemeEntry // populated from plugins at startup
	ThemeIndex   int          // cursor in the theme list when ViewThemes is active

	// Performance caches
	cachedRenderer      *glamour.TermRenderer
	cachedRendererWidth int
	LastFocusedID       string // To detect context switches and force viewport refresh

	// activeThemeStyles is the glamour style JSON GetRenderer builds new
	// per-width renderers from. Set by ApplyTheme; nil means "use the
	// bundled LateTheme" (the default before any theme is applied).
	activeThemeStyles []byte
}

func (m *Model) GetAgentState(id string) *AppState {
	if m.AgentStates == nil {
		m.AgentStates = make(map[string]*AppState)
	}
	if s, ok := m.AgentStates[id]; ok {
		return s
	}
	s := &AppState{
		State:       StateIdle,
		StatusText:  "Ready",
		PendingStop: false,
	}
	m.AgentStates[id] = s
	return s
}

// infoBarHeight returns the number of extra footer rows the info bar
// occupies right now. It mirrors the status bar's own visibility rule: the
// bar is hidden while the file picker is open, so no row is reserved.
func (m *Model) infoBarHeight() int {
	if m.ShowInfoBar && !m.ShowFilePicker {
		return InfoBarHeight
	}
	return 0
}

func (m *Model) hasActiveAgent() bool {
	for _, state := range m.AgentStates {
		if state.State != StateIdle && state.State != StateContextWarning {
			return true
		}
	}
	return false
}

// Messenger is an interface for sending messages to the TUI (implemented by tea.Program)
type Messenger interface {
	Send(msg tea.Msg)
}

// SetMessengerMsg is sent to initialize the messenger in the model
type SetMessengerMsg struct {
	Messenger Messenger
}

// SetThemes replaces the plugin-provided theme catalog used by the
// /themes picker. Pass nil/empty to clear. The list is copied so the caller
// may reuse its own slice safely.
func (m *Model) SetThemes(themes []ThemeEntry) {
	if len(themes) == 0 {
		m.ThemeEntries = nil
		m.ThemeIndex = 0
		return
	}
	m.ThemeEntries = make([]ThemeEntry, len(themes))
	copy(m.ThemeEntries, themes)
	// Reset cursor; pickers start at the top.
	m.ThemeIndex = 0
}

// SetSubagents replaces the active subagent catalog surfaced by /subagents and /model.
func (m *Model) SetSubagents(entries []SubagentEntry) {
	if len(entries) == 0 {
		m.SubagentEntries = nil
		m.SubagentIndex = 0
		m.SubagentDetail = false
		return
	}
	copied := make([]SubagentEntry, len(entries))
	for i, e := range entries {
		if e.Tools != nil {
			t := make([]string, len(e.Tools))
			copy(t, e.Tools)
			e.Tools = t
		}
		if e.DisallowedTools != nil {
			d := make([]string, len(e.DisallowedTools))
			copy(d, e.DisallowedTools)
			e.DisallowedTools = d
		}
		copied[i] = e
	}
	m.SubagentEntries = copied
	m.SubagentIndex = 0
	m.SubagentDetail = false
}

func (m *Model) subagentNames() []string {
	if len(m.SubagentEntries) == 0 {
		return []string{"coder", "researcher"}
	}
	names := make([]string, len(m.SubagentEntries))
	for i, e := range m.SubagentEntries {
		names[i] = e.Name
	}
	return names
}

func (m *Model) findSubagentEntry(name string) (SubagentEntry, bool) {
	for _, e := range m.SubagentEntries {
		if e.Name == name {
			return e, true
		}
	}
	return SubagentEntry{}, false
}

func (m *Model) effectiveSubagentModel(name string) (modelName string, sourceNote string) {
	if m.AppConfig != nil {
		if setting, ok := m.AppConfig.GetModelForAgent(name); ok {
			return setting.Model, "agent_models"
		}
	}
	if entry, ok := m.findSubagentEntry(name); ok && entry.Model != "" {
		if m.AppConfig != nil {
			if setting, ok := m.AppConfig.GetModelByRef(entry.Model); ok {
				return setting.Model, "frontmatter"
			}
		}
		return entry.Model, "frontmatter"
	}
	if m.DefaultSubagentModel != "" {
		return m.DefaultSubagentModel, "default"
	}
	if m.AppConfig != nil {
		resolved := config.ResolveSubagentSettings(m.AppConfig, config.ResolveOpenAISettings(m.AppConfig))
		if resolved.Model != "" {
			return resolved.Model, "default"
		}
	}
	return "default", "default"
}

// FormatSubagentInfo produces the concise SubagentInfo display string from
// configured per-agent models, frontmatter models, or the default subagent model.
func (m *Model) FormatSubagentInfo() string {
	var routed []string
	for _, name := range m.subagentNames() {
		if m.AppConfig != nil {
			if setting, ok := m.AppConfig.GetModelForAgent(name); ok {
				routed = append(routed, fmt.Sprintf("%s:%s", name, setting.Model))
				continue
			}
		}
		if entry, ok := m.findSubagentEntry(name); ok && entry.Model != "" {
			modelLabel := entry.Model
			if m.AppConfig != nil {
				if setting, ok := m.AppConfig.GetModelByRef(entry.Model); ok {
					modelLabel = setting.Model
				}
			}
			routed = append(routed, fmt.Sprintf("%s:%s", name, modelLabel))
		}
	}
	if len(routed) > 0 {
		const maxListed = 3
		if len(routed) <= maxListed {
			return strings.Join(routed, ", ")
		}
		return fmt.Sprintf("%s (+%d more)", strings.Join(routed[:maxListed], ", "), len(routed)-maxListed)
	}
	if m.DefaultSubagentModel != "" {
		return m.DefaultSubagentModel
	}
	if m.AppConfig != nil {
		resolved := config.ResolveSubagentSettings(m.AppConfig, config.ResolveOpenAISettings(m.AppConfig))
		return resolved.Model
	}
	return ""
}

// FindTheme resolves a theme by ID ("plugin:theme") or bare name
// (case-insensitive). Returns nil if nothing matches. The active theme is
// preferred when its bare name is supplied.
func (m *Model) FindTheme(query string) *ThemeEntry {
	if query == "" {
		return nil
	}
	// 1. Exact ID match wins.
	for i := range m.ThemeEntries {
		if m.ThemeEntries[i].ID == query {
			return &m.ThemeEntries[i]
		}
	}
	// 2. "default" matches DefaultThemeEntry even if ThemeEntries is unpopulated.
	if strings.EqualFold(query, "default") {
		return &DefaultThemeEntry
	}
	if len(m.ThemeEntries) == 0 {
		return nil
	}
	// 3. Case-insensitive bare-name match.
	lc := strings.ToLower(query)
	var firstBareMatch *ThemeEntry
	for i := range m.ThemeEntries {
		if strings.EqualFold(m.ThemeEntries[i].ThemeName, query) {
			// Prefer the currently active theme if the user typed its name.
			if m.ThemeEntries[i].ID == m.SelectedTheme {
				return &m.ThemeEntries[i]
			}
			if firstBareMatch == nil {
				firstBareMatch = &m.ThemeEntries[i]
			}
		}
	}
	if firstBareMatch != nil {
		return firstBareMatch
	}
	// 3. Last-ditch: case-insensitive ID match.
	for i := range m.ThemeEntries {
		if strings.EqualFold(m.ThemeEntries[i].ID, query) || strings.EqualFold(m.ThemeEntries[i].ID, lc) {
			return &m.ThemeEntries[i]
		}
	}
	return nil
}

// FindThemeByID returns the theme at the given list index, or nil if the
// index is out of range. Convenience accessor for the picker view.
func (m *Model) FindThemeByIndex(i int) *ThemeEntry {
	if i < 0 || i >= len(m.ThemeEntries) {
		return nil
	}
	return &m.ThemeEntries[i]
}

// PluginChangeMsg is sent when plugin tools, commands, or themes change.
// Commands carries the updated list of plugin-provided slash commands.
// Themes carries the updated list of plugin-provided themes for the /themes
// picker so the TUI can refresh without restarting Late.
//
// RemovedTools lists every tool name the previous refresh registered
// (MCP adapters + inline plugin tools); AddedTools is the current set.
// The TUI update loop unregisters the former and registers the latter so
// a removed or disabled plugin stops advertising its tools immediately,
// and a newly installed plugin's tools become callable.
type PluginChangeMsg struct {
	Commands          []string
	Themes            []ThemeEntry
	RemovedTools      []string
	AddedTools        []common.Tool
	HasRootToolDiff   bool
	RootRemovedTools  []string
	RootAddedTools    []common.Tool
	DeferredMCPPrompt string
}

// OrchestratorEventMsg is the bridge between Orchestrator goroutines and the TUI loop.
type OrchestratorEventMsg struct {
	Event common.Event
}

// McpStatusMsg carries background bootstrap status (MCP server connect and LLM
// backend discovery) into the TUI update loop. An empty Text clears the status;
// a non-empty Text sets the root agent's status text and shows a toast.
// Warning selects a warning-style toast (⚠); otherwise a success-style toast (✓).
type McpStatusMsg struct {
	Text    string
	Warning bool
}

// ToastMsg carries a temporary toast notification into the TUI update loop.
type ToastMsg struct {
	Text     string
	Warning  bool
	Duration time.Duration
}

// BootstrapStatusMsg carries startup progress into the TUI update loop.
type BootstrapStatusMsg struct {
	Text        string
	Warning     bool
	Active      bool
	RefreshView bool
	NextToast   *ToastMsg
}

// DiagnosticMsg carries a mid-session diagnostic line (hook timeouts/errors,
// hook stderr, dropped-progress-event notices) into the TUI update loop as a
// warning toast. It replaces the raw fmt.Fprintf(os.Stderr, ...) writes that
// used to paint text over the alt-screen: without this sink those lines
// garbled the footer status line and visually replaced the agent-name row.
// The orchestrators and the plugin manager route their diagnostics here via
// SetDiagnostics when the program is live; without a sink installed they fall
// back to os.Stderr (CLI flows, tests).
type DiagnosticMsg struct {
	Text string
}

// FindOrchestrator recursively searches for an orchestrator by ID.
func (m *Model) FindOrchestrator(id string) common.Orchestrator {
	var search func(curr common.Orchestrator) common.Orchestrator
	search = func(curr common.Orchestrator) common.Orchestrator {
		if curr.ID() == id {
			return curr
		}
		for _, child := range curr.Children() {
			if res := search(child); res != nil {
				return res
			}
		}
		return nil
	}
	return search(m.Root)
}
