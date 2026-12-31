package tui

import (
	"encoding/json"
	"errors"
	"fmt"
	"late/internal/client"
	"late/internal/common"
	"path/filepath"
	"strings"
	"time"

	tea "charm.land/bubbletea/v2"
	"charm.land/glamour/v2"
	"charm.land/lipgloss/v2"
	"github.com/charmbracelet/x/ansi"
)

// FrameRate controls Bubble Tea's terminal refresh rate and transcript
// presentation. At 60 FPS, a fast local model can display each token without
// the visible coalescing caused by a lower presentation cadence.
const FrameRate = 60

const transcriptFrameInterval = time.Second / FrameRate

type transcriptFrameMsg struct{}

// toolCallLabel returns the display label for a tool call. While the call is
// still streaming, its arguments are usually incomplete JSON, which tools
// cannot parse; show a neutral placeholder instead of their "invalid args"
// fallback until the arguments are complete.
//
// preparing reports that the placeholder was returned: the call is still being
// generated, not yet running.
func (m *Model) toolCallLabel(tc client.ToolCall, streaming bool) (label string, preparing bool) {
	name := tc.Function.Name
	args := tc.Function.Arguments
	if len(args) == 0 {
		return name, false
	}
	if streaming && !json.Valid([]byte(args)) {
		return "Preparing " + name + "…", true
	}
	if registry := m.Focused.Registry(); registry != nil {
		if t := registry.Get(name); t != nil {
			return t.CallString([]byte(args)), false
		}
	}
	return name, false
}

// toolActivityText is the animated badge text for an in-flight tool call.
// Only a call whose arguments are complete is "running".
func toolActivityText(name, label string, preparing bool) string {
	if preparing {
		return toolBadgeText(name, label)
	}
	return toolBadgeText(name, label) + " · running"
}

type transcriptState struct {
	activities   map[int]string
	thinkingLine int
	thinking     bool
	welcome      bool
	rows         []string
	blocks       []RenderBlock
	toolRows     map[int]string // first row of an expandable tool call -> its call id
	cache        map[string][]string
	fragments    map[string][]string
	offset       int
	detached     bool
	dirty        bool
	busy         bool
	generation   uint64
	width        int
	theme        string
	timestamps   bool
	narrow       bool // rows were laid out from narrowClusters text
}

type transcriptRenderedMsg struct {
	activities   map[int]string
	thinkingLine int
	thinking     bool
	partial      bool
	welcome      bool
	id           string
	generation   uint64
	width        int
	theme        string
	timestamps   bool
	narrow       bool
	rows         []string
	blocks       []RenderBlock
	toolRows     map[int]string
	cache        map[string][]string
	fragments    map[string][]string
}

type transcriptLabel struct {
	// rendered is the label's rows joined by newlines: one badge row, plus the
	// detail rows when the call is expanded.
	rendered string
	activity string
	// id is the tool call this label belongs to when a click on its first row
	// should expand or collapse it; empty for labels that cannot expand.
	id string
}

// height is the number of rows the label occupies.
func (l transcriptLabel) height() int { return strings.Count(l.rendered, "\n") + 1 }

// toolExpanded reports whether the detail of a finished tool call is shown:
// the global setting, flipped for calls the user toggled individually.
func (m *Model) toolExpanded(s *AppState, id string) bool {
	return m.ShowToolOutput != s.ToggledTools[id]
}

// toolResultsAfter collects the results of the tool calls made by history[i]:
// tool messages follow their assistant message directly.
func toolResultsAfter(history []client.ChatMessage, i int) map[string]string {
	var results map[string]string
	for _, h := range history[i+1:] {
		if h.Role != "tool" {
			break
		}
		if results == nil {
			results = make(map[string]string)
		}
		results[h.ToolCallID] = h.Content.String()
	}
	return results
}

// imageRefsAfter collects the late_image_ref parts of the tool results that
// follow history[i], in tool-call order. Refs live on the role:"tool" messages,
// which the transcript does not render, so the label belongs to the assistant
// turn that produced them.
func imageRefsAfter(history []client.ChatMessage, i int) []client.ContentPart {
	var refs []client.ContentPart
	for _, h := range history[i+1:] {
		if h.Role != "tool" {
			break
		}
		for _, part := range h.Content.Parts {
			if part.Type == client.ContentPartImageRef {
				refs = append(refs, part)
			}
		}
	}
	return refs
}

// toolDetail returns the rows shown under an expanded tool call.
func (m *Model) toolDetail(tc client.ToolCall, result string, width int) []string {
	if tc.Function.Name != "spawn_subagent" && tc.Function.Name != "spawn_subagents" && tc.Function.Name != "batch_spawn_subagents" {
		return toolDetailRows(tc.Function.Name, tc.Function.Arguments, result, width)
	}
	// A subagent's report is Markdown; render it once per theme and width.
	inner := max(10, width-toolDetailLead)
	key := fmt.Sprintf("%s|%d|%s", m.SelectedTheme, inner, tc.ID)
	rendered, ok := m.reportCache[key]
	if !ok {
		rendered = m.renderMarkdownBlock(result, inner)
		if len(m.reportCache) >= 64 {
			clear(m.reportCache)
		}
		if m.reportCache != nil {
			m.reportCache[key] = rendered
		}
	}
	return reportDetailRows(rendered, width)
}

type transcriptEntry struct {
	active    bool
	index     int
	role      string
	content   string
	reasoning string
	labels    []transcriptLabel
	// raw is a block that is already styled and wrapped for the box it is
	// drawn in. It follows the Markdown rendering of content in "approval"
	// entries.
	raw       string
	timestamp string // RFC3339 receive time from the history message; empty for ephemeral/legacy entries
}

const (
	assistantReplyPadding = 6
)

func transcriptInnerWidth(width int, style lipgloss.Style) int {
	return max(1, width-style.GetHorizontalFrameSize())
}

func assistantReplyStyle(width int) lipgloss.Style {
	return aiMsgStyle.Padding(0, assistantReplyPadding).Width(width)
}

func assistantReplyContentWidth(width int) int {
	return max(1, width-assistantReplyPadding*2)
}

// noticeBoxStyle is the bordered box notices and approval prompts are drawn in.
func noticeBoxStyle() lipgloss.Style {
	return aiMsgStyle.MarginLeft(1).Border(boxBorderStyle).BorderForeground(warningColor)
}

// approvalBoxStyle is the notice box with a one-column inset, so a diff or a
// command does not sit hard against the border.
func approvalBoxStyle() lipgloss.Style {
	return noticeBoxStyle().Padding(0, 1)
}

// approvalInnerWidth is the number of columns of text that fit inside the
// approval box when the transcript is width columns wide. The box is sized to
// width minus its frame, and that size already includes the border and padding.
func approvalInnerWidth(width int) int {
	style := approvalBoxStyle()
	return max(1, width-style.GetHorizontalFrameSize()-style.GetHorizontalBorderSize()-style.GetHorizontalPadding())
}

func thoughtBodyStyle(width int) lipgloss.Style {
	return thinkingStyle.Width(transcriptInnerWidth(width, thinkingStyle))
}

func toolCallWidth(width int) int {
	return max(1, width-assistantReplyPadding)
}

func userPromptContentWidth(width int) int {
	return max(1, width-userMsgStyle.GetHorizontalFrameSize()-userMsgStyle.GetHorizontalMargins())
}

func userPromptStyle(width int) lipgloss.Style {
	return userMsgStyle.Width(max(1, width-userMsgStyle.GetHorizontalMargins()))
}

// Invalidate content independently of viewport position. Rendering is started
// by the presentation clock, never by a wheel or paging event.
func (m *Model) refreshTranscript() {
	s := m.GetAgentState(m.Focused.ID())
	s.Transcript.dirty = true
	s.LastRenderTime = time.Now().UnixMilli()
}

func (m *Model) present(cmd tea.Cmd) (tea.Model, tea.Cmd) {
	m.screenDirty = true
	if !m.framePending {
		m.framePending = true
		delay := max(time.Duration(0), transcriptFrameInterval-time.Since(m.lastFrame))
		cmd = tea.Batch(cmd, tea.Tick(delay, func(time.Time) tea.Msg { return transcriptFrameMsg{} }))
	}
	return *m, cmd
}

func (m *Model) transcriptFrame() (tea.Model, tea.Cmd) {
	m.framePending = false
	var render tea.Cmd
	if m.Focused != nil && m.Mode == ViewChat && !m.EscConfirmPending && !m.ShowFilePicker {
		render = m.renderTranscriptCmd()
	}
	if m.screenDirty || !m.screenReady {
		m.cachedScreen = m.buildScreen()
		m.screenReady = true
		m.screenDirty = false
		m.lastFrame = time.Now()
	}
	return *m, render
}

func (m *Model) transcriptView() string {
	if m.Focused == nil {
		return ""
	}
	t := &m.GetAgentState(m.Focused.ID()).Transcript
	h := max(m.Viewport.Height(), 1)
	if !t.detached {
		t.offset = max(0, len(t.rows)-h)
	}
	t.offset = min(max(0, t.offset), max(0, len(t.rows)-h))
	end := min(len(t.rows), t.offset+h)
	now := time.Now()
	var b strings.Builder
	for i := 0; i < h; i++ {
		if i > 0 {
			b.WriteByte('\n')
		}
		if t.offset+i < end {
			row := t.rows[t.offset+i]
			if activity, ok := t.activities[t.offset+i]; ok {
				row = m.renderActivityAt(activity, toolCallWidth(m.Viewport.Width()), now)
			}
			b.WriteString(row)
		}
	}
	return b.String()
}

func (m *Model) scrollTranscript(amount int, edge int) {
	t := &m.GetAgentState(m.Focused.ID()).Transcript
	bottom := max(0, len(t.rows)-m.Viewport.Height())
	if !t.detached {
		t.offset = bottom
	}
	switch edge {
	case -1:
		t.offset = 0
		t.detached = true
	case 1:
		t.offset = bottom
		t.detached = false
	default:
		t.offset = min(bottom, max(0, t.offset+amount))
		if amount < 0 {
			t.detached = true
		} else if amount > 0 && t.offset == bottom {
			t.detached = false
		}
	}
}

func (m *Model) applyTranscript(result transcriptRenderedMsg) {
	s := m.GetAgentState(result.id)
	t := &s.Transcript
	if result.generation != t.generation {
		return
	}
	t.busy = false
	styles := m.activeThemeStyles
	if styles == nil {
		styles = LateTheme
	}
	if result.width != m.Viewport.Width() || result.theme != string(styles) {
		t.dirty = true
		return
	}
	// Preserve the first visible passage inside its message when preceding
	// blocks grow or Markdown wrapping changes. The active response keeps its
	// history index when it becomes a completed message.
	if t.detached && len(t.rows) > 0 {
		oldOffset := min(t.offset, len(t.rows)-1)
		for _, old := range t.blocks {
			if oldOffset < old.StartLine || oldOffset > old.EndLine {
				continue
			}
			for _, next := range result.blocks {
				if old.MessageIndex != next.MessageIndex {
					continue
				}
				relative := oldOffset - old.StartLine
				position := min(next.EndLine, next.StartLine+relative)
				needle := strings.TrimSpace(ansi.Strip(t.rows[oldOffset]))
				if needle != "" {
					bestDistance := len(result.rows) + 1
					for i := next.StartLine; i <= next.EndLine && i < len(result.rows); i++ {
						line := strings.TrimSpace(ansi.Strip(result.rows[i]))
						if line == needle {
							distance := i - (next.StartLine + relative)
							if distance < 0 {
								distance = -distance
							}
							if distance < bestDistance {
								position = i
								bestDistance = distance
							}
						}
					}
				}
				t.offset = position
				break
			}
			break
		}
	}
	if t.welcome && !result.welcome {
		t.detached = false
	}
	t.welcome = result.welcome
	t.rows, t.blocks, t.cache = result.rows, result.blocks, result.cache
	t.fragments = result.fragments
	t.thinking, t.thinkingLine = result.thinking, result.thinkingLine
	t.activities = result.activities
	t.toolRows = result.toolRows
	t.width, t.theme = result.width, result.theme
	t.timestamps = result.timestamps
	t.narrow = result.narrow
	t.offset = min(t.offset, max(0, len(t.rows)-m.Viewport.Height()))
	s.RenderBlocks = result.blocks
	if result.partial {
		t.dirty = true
	}
	if result.welcome {
		t.offset = 0
		t.detached = true
	}
}

func (m *Model) renderTranscriptCmd() tea.Cmd {
	s := m.GetAgentState(m.Focused.ID())
	t := &s.Transcript
	styles := m.activeThemeStyles
	if styles == nil {
		styles = LateTheme
	}
	width := max(1, m.Viewport.Width())
	// The timestamps flag participates in the render-invalidation checks:
	// toggling /timestamps must discard cached block rows so prefixes are
	// added or removed on the next pass.
	timestampsChanged := t.timestamps != m.ShowTimestamps
	// Likewise the width method: rows laid out for one renderer mode are
	// wrong for the other (see cellwidth.go).
	narrow := m.narrowText()
	narrowChanged := t.narrow != narrow
	if t.width != width || t.theme != string(styles) || timestampsChanged || narrowChanged {
		t.dirty = true
	}
	if t.busy || !t.dirty {
		return nil
	}
	t.busy = true
	t.dirty = false
	id, generation := m.Focused.ID(), t.generation
	oldCache := t.cache
	oldFragments := t.fragments
	if t.width != width || t.theme != string(styles) || timestampsChanged || narrowChanged {
		oldCache = nil
		oldFragments = nil
	}
	theme := string(styles)
	showTimestamps := m.ShowTimestamps
	entries := make([]transcriptEntry, 0, len(m.Focused.History())+3)
	toolWidth := toolCallWidth(width)
	toolLabels := func(calls []client.ToolCall, active bool) []transcriptLabel {
		labels := make([]transcriptLabel, 0, len(calls))
		for _, tc := range calls {
			label, preparing := m.toolCallLabel(tc, active)
			item := transcriptLabel{rendered: m.renderToolBadge(tc.Function.Name, label, false, toolWidth)}
			if active {
				item.activity = toolActivityText(tc.Function.Name, label, preparing)
				item.rendered = m.renderActivityAt(item.activity, toolWidth, time.Unix(0, 0))
			}
			labels = append(labels, item)
		}
		return labels
	}
	history := m.Focused.History()
	start := 0
	if m.LazyHistory && t.rows == nil && t.cache == nil {
		start = max(0, len(history)-4)
	}
	partial := start > 0
	hasActiveTool := false
	for i := start; i < len(history); i++ {
		msg := history[i]
		content := msg.Content.String()
		if msg.Role == "user" {
			content = msg.Content.UIString()
		}
		isLatestAssistant := (i == len(history)-1) || (i == len(history)-2 && history[len(history)-1].Role == "tool")
		calls := msg.ToolCalls
		labels := make([]transcriptLabel, 0, len(calls))
		var results map[string]string
		if len(calls) > 0 {
			results = toolResultsAfter(history, i)
		}
		for _, tc := range calls {
			result, hasResult := results[tc.ID]
			isActive := false
			if isLatestAssistant && (s.State == StateThinking || s.State == StateStreaming) && !hasResult {
				isActive = true
				hasActiveTool = true
			}
			label, preparing := m.toolCallLabel(tc, isActive)
			item := transcriptLabel{rendered: m.renderToolBadge(tc.Function.Name, label, false, toolWidth)}
			switch {
			case isActive:
				item.activity = toolActivityText(tc.Function.Name, label, preparing)
				item.rendered = m.renderActivityAt(item.activity, toolWidth, time.Unix(0, 0))
			case hasResult:
				outcome := summarizeToolOutcome(tc.Function.Name, tc.Function.Arguments, result)
				expanded := m.toolExpanded(s, tc.ID)
				item.id = tc.ID
				item.rendered = toolBadgeWithOutcome(label, outcome, expanded, toolWidth)
				if expanded {
					item.rendered += "\n" + strings.Join(m.toolDetail(tc, result, toolWidth), "\n")
				}
			}
			labels = append(labels, item)
		}
		entry := transcriptEntry{index: i, role: msg.Role, content: content, reasoning: msg.ReasoningContent, labels: labels, timestamp: msg.Timestamp}
		if len(msg.AttachedFiles) > 0 {
			names := make([]string, len(msg.AttachedFiles))
			for j, f := range msg.AttachedFiles {
				names[j] = filepath.Base(f)
			}
			entry.labels = append(entry.labels, transcriptLabel{rendered: attachmentStyle.Render("  ↳ attached: " + strings.Join(names, ", "))})
		}
		if refs := imageRefsAfter(history, i); len(refs) > 0 {
			names := make([]string, 0, len(refs))
			for _, r := range refs {
				names = append(names, r.ImageLabel())
			}
			entry.labels = append(entry.labels, transcriptLabel{
				rendered: attachmentStyle.Render("  ↳ image: " + strings.Join(names, ", ")),
			})
		}
		entries = append(entries, entry)
	}
	if (s.State == StateStreaming || s.State == StateThinking) && !s.StreamingState.Completed {
		active := s.StreamingState
		if active.Content != "" || active.ReasoningContent != "" || len(active.ToolCalls) > 0 {
			labels := toolLabels(active.ToolCalls, true)
			if s.RetryVerb != "" {
				labels = append(labels, transcriptLabel{
					rendered: statusWarningStyle.Render("  ↳ interrupted · retrying..."),
					activity: "interrupted · retrying...",
				})
			}
			entries = append(entries, transcriptEntry{active: true, index: len(history), role: "assistant", content: active.Content, reasoning: active.ReasoningContent, labels: labels})
		} else if !hasActiveTool {
			entries = append(entries, transcriptEntry{index: len(history), role: "thinking", content: "thinking..."})
		}
	}
	if s.State == StateConfirmTool && s.PendingConfirm != nil {
		preview := s.PendingConfirm.preview
		if preview == nil {
			preview = buildApprovalPreview(s.PendingConfirm.ToolCall)
		}
		maxRows := min(60, max(8, m.Viewport.Height()-14))
		entries = append(entries, transcriptEntry{index: -1, role: "approval", content: preview.heading, raw: preview.render(approvalInnerWidth(width), maxRows)})
	}
	if s.State == StateContextWarning {
		entries = append(entries, transcriptEntry{index: -1, role: "notice", content: "**Context Limit Warning**\n\nOver 90% of the context is used. Press Enter again to proceed, or start a new session."})
	}
	if s.Error != nil {
		if s.StreamingState.Content != "" {
			entries = append(entries, transcriptEntry{index: len(history), role: "assistant", content: s.StreamingState.Content})
		}
		entries = append(entries, transcriptEntry{index: -1, role: "error", content: transcriptError(s.Error)})
	} else if m.Err != nil {
		entries = append(entries, transcriptEntry{index: -1, role: "error", content: transcriptError(m.Err)})
	}
	for _, q := range m.Focused.QueuedMessages() {
		entries = append(entries, transcriptEntry{index: -1, role: "queued", content: q})
	}
	welcome := len(entries) == 0
	if welcome {
		entries = append(entries, transcriptEntry{index: -1, role: "raw", content: m.renderWelcomeMessage()})
	}
	// Capture styles by value. No worker accesses the live model or a shared
	// Glamour renderer; only immutable strings and cached rows cross threads.
	headerStyle := thoughtHeaderStyle
	queueStyle := queuedMsgStyle
	noticeStyle := noticeBoxStyle()
	errorStyle := noticeStyle.BorderForeground(errorBorderColor)
	bg := appBgColor
	activityHeader := m.renderActivityAt("thinking...", toolWidth, time.Unix(0, 0))
	answerStyle := assistantReplyStyle(width)
	reasoningStyle := thoughtBodyStyle(width)
	plainTheme := theme == string(LateTheme)
	return func() tea.Msg {
		var renderer *glamour.TermRenderer
		var rendererErr error
		initialized := false
		result := transcriptRenderedMsg{activities: make(map[int]string), toolRows: make(map[int]string), partial: partial, welcome: welcome, id: id, generation: generation, width: width, theme: theme, timestamps: showTimestamps, narrow: narrow, cache: make(map[string][]string, len(entries))}
		markdown := func(source string) string {
			if !initialized {
				renderer, rendererErr = glamour.NewTermRenderer(glamour.WithStylesFromJSONBytes([]byte(theme)), glamour.WithWordWrap(assistantReplyContentWidth(width)), glamour.WithPreservedNewLines())
				initialized = true
			}
			if rendererErr != nil {
				return source
			}
			out, e := renderer.Render(source)
			if e != nil {
				return source
			}
			return out
		}
		r := transcriptRowRenderer{width: width, background: bg, answer: answerStyle, thought: reasoningStyle, markdown: markdown, plainTheme: plainTheme, old: oldFragments, next: make(map[string][]string)}
		for _, entry := range entries {
			// Copy and the code-block lookup use the text as written; only
			// the displayed copy is narrowed.
			source := entry.content
			if narrow {
				entry = narrowEntry(entry)
			}
			key := fmt.Sprintf("%t:%d:%s:%d:%s:%d:%s:%v:%s:%s", entry.active, len(entry.role), entry.role, len(entry.content), entry.content, len(entry.reasoning), entry.reasoning, entry.labels, entry.raw, entry.timestamp)
			rows, ok := oldCache[key]
			if ok && entry.active {
				// An unchanged entry still owns its reusable rows. The maps are
				// immutable once published to the model.
				result.fragments = oldFragments
			}
			if !ok {
				parts := make([]string, 0, 4)
				// The receive time (HH:MM:SS) renders as a quiet footer inside
				// the message surface, never as a row of its own on user
				// cards and never ahead of the text: bottom-right of the
				// prompt card, right-aligned under the reply. Legacy messages
				// without a timestamp stay unstamped.
				stamp := ""
				if showTimestamps && entry.timestamp != "" {
					if ts, err := time.Parse(time.RFC3339, entry.timestamp); err == nil {
						stamp = ts.Format("15:04:05")
					}
				}
				switch entry.role {
				case "user":
					text := strings.TrimRight(entry.content, "\r\n")
					if notice, ok := common.NoticeText(text); ok {
						lines := strings.Split(ansi.Wordwrap(notice, max(1, width-6), ""), "\n")
						for i, l := range lines {
							prefix := "    "
							if i == 0 {
								prefix = "  ↳ "
							}
							lines[i] = attachmentStyle.Render(prefix + l)
						}
						parts = append(parts, "\n"+strings.Join(lines, "\n")+"\n")
						break
					}
					if strings.TrimSpace(text) != "" || len(entry.labels) > 0 {
						// Prompt cards use the full transcript width, with a tighter
						// outer gap than assistant output. The right inset remains the
						// comfortable one-column surface gap.
						innerWidth := userPromptContentWidth(width)
						block := ansi.Wordwrap(text, innerWidth, "")
						if len(entry.labels) > 0 {
							for _, label := range entry.labels {
								block += "\n" + label.rendered
							}
						}
						card := userPromptStyle(width)
						if stamp != "" {
							// The stamp takes the card's bottom padding row, so
							// toggling timestamps never changes the card height.
							pad := max(0, innerWidth-lipgloss.Width(stamp))
							block += "\n" + strings.Repeat(" ", pad) + userStampStyle.Render(stamp)
							card = card.PaddingBottom(0)
						}
						parts = append(parts, "\n"+card.Render(block)+"\n")
					}
				case "assistant":
					appendPart := func(text string) { rows = append(rows, r.normalize(text)...) }
					if entry.reasoning != "" {
						header := headerStyle.Render("· thinking")
						if entry.active && entry.content == "" && len(entry.labels) == 0 {
							header = activityHeader
						}
						appendPart(header)
						if entry.active {
							rows = append(rows, r.reasoning(entry.reasoning)...)
						} else {
							appendPart(reasoningStyle.Render(entry.reasoning))
						}
					}
					if entry.content != "" {
						if entry.reasoning != "" {
							appendPart("")
						}
						if entry.active {
							rows = append(rows, r.prose(entry.content)...)
						} else {
							rendered := markdown(entry.content)
							appendPart(answerStyle.Render(strings.Trim(rendered, "\r\n")))
							if stamp != "" {
								appendPart(answerStyle.Align(lipgloss.Right).Render(replyStampStyle.Render(stamp)))
							}
						}
					}
					if len(entry.labels) > 0 {
						if len(rows) > 0 && strings.TrimSpace(ansi.Strip(rows[len(rows)-1])) != "" {
							appendPart("")
						}
						for _, label := range entry.labels {
							appendPart(label.rendered)
						}
						appendPart("")
					}
					if entry.active {
						result.fragments = r.next
					}
				case "notice", "error":
					style := noticeStyle
					if entry.role == "error" {
						style = errorStyle
					}
					parts = append(parts, style.Width(max(1, width-style.GetHorizontalFrameSize())).Render(markdown(entry.content)))
				case "approval":
					body := strings.Trim(markdown(entry.content), "\r\n")
					if entry.raw != "" {
						body += "\n\n" + entry.raw
					}
					box := approvalBoxStyle()
					parts = append(parts, box.Width(max(1, width-box.GetHorizontalFrameSize())).Render(body))
				case "queued":
					parts = append(parts, queueStyle.Width(max(1, width-queueStyle.GetHorizontalMargins())).Render(entry.content))
				case "raw":
					parts = append(parts, entry.content)
				case "thinking":
					// Reserve the same header and gutter rows used by streamed reasoning.
					parts = append(parts, activityHeader, reasoningStyle.Render(""))
				}
				if len(parts) == 0 && len(rows) == 0 {
					continue
				}
				if rows == nil {
					rows = r.normalize(strings.Join(parts, "\n"))
				}
			}
			result.cache[key] = rows
			start := len(result.rows)
			if entry.role == "thinking" {
				result.thinking = true
				result.thinkingLine = start
				result.activities[start] = "thinking..."
			}
			if entry.active && entry.reasoning != "" && entry.content == "" && len(entry.labels) == 0 {
				result.activities[start] = "thinking..."
			}
			if len(entry.labels) > 0 {
				// The labels are the last rows of the entry, followed by one
				// spacer row. Walk back from there: expanded labels span several
				// rows, so each label's first row is found by subtracting the
				// heights of the labels after it.
				row := start + len(rows) - 1
				for j := len(entry.labels) - 1; j >= 0; j-- {
					row -= entry.labels[j].height()
					if entry.labels[j].activity != "" {
						result.activities[row] = entry.labels[j].activity
					}
					if entry.labels[j].id != "" {
						result.toolRows[row] = entry.labels[j].id
					}
				}
			}
			result.rows = append(result.rows, rows...)
			result.blocks = append(result.blocks, RenderBlock{MessageIndex: entry.index, Content: source, StartLine: start, EndLine: len(result.rows) - 1})
		}
		if !welcome && len(result.rows) > 0 {
			spacer := lipgloss.NewStyle().Background(bg).Render(strings.Repeat(" ", width))
			trailingEmpty := 0
			for i := len(result.rows) - 1; i >= 0; i-- {
				if strings.TrimSpace(result.rows[i]) == "" {
					trailingEmpty++
				} else {
					break
				}
			}
			for trailingEmpty < 2 {
				result.rows = append(result.rows, spacer)
				trailingEmpty++
			}
		}
		return result
	}
}

func transcriptError(err error) string {
	text := err.Error()
	// Typed context exhaustion (the executor guard's terminal error, the
	// finish_reason=length wrap, or the provider classification) renders the
	// dedicated card: the error text itself carries the compaction outcome
	// ("context limit hit — auto-compacted (saved ~N tokens), …") and the
	// manual recovery steps, so the card shows what late already tried.
	if errors.Is(err, client.ErrContextExceeded) {
		return fmt.Sprintf("**Context Limit Exceeded**\n\n%s", text)
	}
	// Legacy text matching: pre-dating the typed sentinel, some surfaces
	// (saved transcripts, replayed errors) only carry the raw strings.
	if strings.Contains(text, "exceeds the available context size") || strings.Contains(text, "context_length_exceeded") {
		return "**Context Limit Exceeded**\n\nThis session has hit the model's absolute context limit. Please **start a new session** to continue your work."
	}
	return fmt.Sprintf("Error: %v", err)
}
