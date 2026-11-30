package tui

import (
	"fmt"
	"image/color"
	"strings"
	"time"

	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"
	"github.com/atotto/clipboard"
	uv "github.com/charmbracelet/ultraviolet"
	"github.com/charmbracelet/x/ansi"

	"late/internal/common"
)

// doubleClickMillis is the window in which a second click on the same cell
// counts as a double click (which opens the message menu).
const doubleClickMillis = 500

type messageMenuAction int

const (
	menuCopy messageMenuAction = iota
	menuCopyCode
	menuRewind
)

type messageMenuItem struct {
	label  string
	detail string
	action messageMenuAction
}

// messageMenu is the overlay opened by clicking a message in the transcript.
// It captures the clicked block when it opens, so streaming output that
// shifts the transcript afterwards cannot change what its actions act on.
type messageMenu struct {
	agentID string
	// narrow: the renderer measures by wcwidth, so the card's text must go
	// through narrowClusters before layout (cellwidth.go).
	narrow bool
	block   RenderBlock
	title   string
	code    string // fenced code block under the click; empty when none
	user    bool   // the block is a user prompt in the saved history
	items   []messageMenuItem
	index   int
}

// Overlay geometry, in cells.
const (
	menuMaxWidth   = 68
	menuPadX       = 4
	menuPadY       = 1
	menuPreviewMax = 3
)

// menuLayout is the rendered overlay and where it sits on screen.
type menuLayout struct {
	box      string
	x, y     int
	w, h     int
	itemRows []int // screen row of each item's first line; items are 2 rows tall
}

func (mm *messageMenu) layout(screenW, screenH int) menuLayout {
	w := max(30, min(menuMaxWidth, screenW-8))
	inner := w - 2 - 2*menuPadX // border + padding

	bg := lipgloss.NewStyle().Background(cardBgColor)
	line := func(s string) string { return bg.Width(inner).Render(s) }
	blank := line("")

	var lines []string
	// Header: title on the left, size on the right.
	title := bg.Foreground(primaryColor).Bold(true).Render(mm.title)
	n := strings.Count(strings.TrimRight(mm.block.Content, "\n"), "\n") + 1
	meta := fmt.Sprintf("%d line", n)
	if n != 1 {
		meta += "s"
	}
	metaStr := bg.Foreground(subtextColor).Render(meta)
	gap := max(1, inner-lipgloss.Width(title)-lipgloss.Width(metaStr))
	lines = append(lines, line(title+bg.Render(strings.Repeat(" ", gap))+metaStr), blank)

	// Preview of the message, quoted.
	bar := bg.Foreground(activeBorder).Render("│ ")
	preview := mm.block.Content
	if mm.narrow {
		preview = narrowClusters(preview)
	}
	for _, p := range previewLines(preview, inner-2, menuPreviewMax) {
		lines = append(lines, line(bar+bg.Foreground(subtextColor).Italic(true).Render(p)))
	}
	lines = append(lines, blank)

	// Actions: two rows each, a blank row between them.
	itemLines := make([]int, len(mm.items))
	for i, it := range mm.items {
		if i > 0 {
			lines = append(lines, blank)
		}
		rowBg, accent, label, detail := cardBgColor, cardBgColor, textColor, subtextColor
		if i == mm.index {
			rowBg, accent, label, detail = chipBgColor, primaryColor, primaryColor, textColor
		}
		rb := lipgloss.NewStyle().Background(rowBg)
		mark := lipgloss.NewStyle().Background(rowBg).Foreground(accent).Render("▌ ")
		itemLines[i] = len(lines)
		lines = append(lines,
			rb.Width(inner).Render(mark+rb.Foreground(label).Bold(true).Render(it.label)),
			rb.Width(inner).Render(mark+rb.Foreground(detail).Render(ansi.Truncate(it.detail, inner-2, "…"))),
		)
	}

	// Footer hints.
	key := bg.Foreground(subtextColor).Bold(true)
	txt := bg.Foreground(mutedTextColor)
	hints := key.Render("↑↓") + txt.Render(" select   ") + key.Render("enter") + txt.Render(" confirm   ") + key.Render("esc") + txt.Render(" close")
	lines = append(lines, blank, line(lipgloss.PlaceHorizontal(inner, lipgloss.Center, hints, lipgloss.WithWhitespaceStyle(bg))))

	box := lipgloss.NewStyle().
		Border(boxBorderStyle).
		BorderForeground(modalBorderColor).
		BorderBackground(appBgColor).
		Background(cardBgColor).
		Padding(menuPadY, menuPadX).
		Render(strings.Join(lines, "\n"))

	if mm.narrow {
		// The card is drawn over the screen after the screen-wide pass, so
		// it gets its own (a no-op unless something above slipped through).
		box = narrowClusters(box)
	}
	l := menuLayout{box: box, w: lipgloss.Width(box), h: lipgloss.Height(box)}
	l.x = max(0, (screenW-l.w)/2)
	l.y = max(0, (screenH-l.h)/2)
	top := l.y + 1 + menuPadY
	for _, r := range itemLines {
		l.itemRows = append(l.itemRows, top+r)
	}
	return l
}

// itemAt returns the item under screen cell (x, y), or -1. The whole width
// of the card counts, so hovering anywhere along an item's rows selects it.
func (l menuLayout) itemAt(x, y int) int {
	if x <= l.x || x >= l.x+l.w-1 {
		return -1
	}
	for i, r := range l.itemRows {
		if y == r || y == r+1 {
			return i
		}
	}
	return -1
}

func (l menuLayout) contains(x, y int) bool {
	return x >= l.x && x < l.x+l.w && y >= l.y && y < l.y+l.h
}

// previewLines returns up to max non-empty lines of content, without code
// fences, truncated to width.
func previewLines(content string, width, limit int) []string {
	var out []string
	for _, l := range strings.Split(content, "\n") {
		l = strings.TrimSpace(strings.ReplaceAll(l, "\t", "    "))
		if l == "" || fenceOf(l) != "" {
			continue
		}
		if len(out) == limit {
			out[limit-1] = ansi.Truncate(out[limit-1], width-2, "") + " …"
			break
		}
		out = append(out, ansi.Truncate(l, width, "…"))
	}
	return out
}

// menuDimKeep is how much of each color behind the overlay survives the
// dimming; the rest is blended toward the app background.
const menuDimKeep = 0.4

// renderMessageMenu draws the overlay over the whole screen, dimming what is
// behind it. Every color is blended toward the app background, so dark glyphs
// get darker rather than brighter and colored text keeps a hint of its hue;
// bold, italic and underline stay, so nothing visibly changes face.
func (m *Model) renderMessageMenu(screen string) string {
	canvas := lipgloss.NewCanvas(m.Width, strings.Count(screen, "\n")+1)
	canvas.Compose(lipgloss.NewLayer(screen))
	dim := newColorDimmer(appBgColor, menuDimKeep)
	for y := 0; y < canvas.Height(); y++ {
		for x := 0; x < canvas.Width(); x++ {
			c := canvas.CellAt(x, y)
			// Reverse-video cells paint their foreground as background;
			// leave them alone rather than turn them into odd blocks.
			if c == nil || c.Style.Attrs&uv.AttrReverse != 0 {
				continue
			}
			// Text in the terminal's default color has nothing to blend.
			if c.Style.Fg == nil {
				c.Style.Fg = mutedTextColor
			} else {
				c.Style.Fg = dim(c.Style.Fg)
			}
			// Always set the background: a cell without one makes the
			// canvas emit a combined reset such as \x1b[49;22m, which
			// sanitizeVTE cannot see, and VTE then paints the terminal's
			// profile background there.
			if c.Style.Bg == nil {
				c.Style.Bg = appBgColor
			} else {
				c.Style.Bg = dim(c.Style.Bg)
			}
		}
	}
	l := m.MessageMenu.layout(m.Width, m.Height)
	// A bare Layer draws at the origin; the compositor applies its X/Y.
	canvas.Compose(lipgloss.NewCompositor(lipgloss.NewLayer(l.box).X(l.x).Y(l.y)))
	return canvas.Render()
}

// newColorDimmer returns a function that blends a color toward base, keeping
// the given fraction of it. Results are cached per color for the screen.
func newColorDimmer(base color.Color, keep float64) func(color.Color) color.Color {
	br, bgr, bb, _ := base.RGBA()
	cache := make(map[[3]uint32]color.Color)
	return func(c color.Color) color.Color {
		r, g, b, _ := c.RGBA()
		k := [3]uint32{r, g, b}
		if d, ok := cache[k]; ok {
			return d
		}
		mix := func(v, w uint32) uint8 {
			return uint8((float64(w) + (float64(v)-float64(w))*keep) / 257)
		}
		d := color.RGBA{R: mix(r, br), G: mix(g, bgr), B: mix(b, bb), A: 0xff}
		cache[k] = d
		return d
	}
}

// transcriptInteractive reports whether the chat transcript is on screen and
// accepts clicks.
func (m *Model) transcriptInteractive() bool {
	return m.Focused != nil && m.Mode == ViewChat && !m.EscConfirmPending && !m.ShowFilePicker
}

// openMessageMenu opens the overlay for the message under screen cell (x, y).
// It reports false when no copyable message is there.
func (m *Model) openMessageMenu(x, y int) bool {
	s := m.GetAgentState(m.Focused.ID())
	line := s.Transcript.offset + y
	var block *RenderBlock
	for i := range s.RenderBlocks {
		if line >= s.RenderBlocks[i].StartLine && line <= s.RenderBlocks[i].EndLine {
			block = &s.RenderBlocks[i]
			break
		}
	}
	if block == nil || block.Content == "" {
		return false
	}

	mm := &messageMenu{agentID: m.Focused.ID(), narrow: m.narrowText(), block: *block, title: "Message"}
	if line < len(s.Transcript.rows) {
		mm.code = codeBlockAt(block.Content, ansi.Strip(s.Transcript.rows[line]))
	}
	history := m.Focused.History()
	if block.MessageIndex >= 0 && block.MessageIndex < len(history) {
		switch history[block.MessageIndex].Role {
		case "user":
			mm.user = true
			mm.title = "Your prompt"
		case "assistant":
			mm.title = "Response"
		}
	} else if block.MessageIndex == len(history) {
		mm.title = "Response"
	}

	what := "response"
	if mm.user {
		what = "prompt"
	}
	mm.items = append(mm.items, messageMenuItem{"Copy " + what, "Copy the full text as Markdown", menuCopy})
	if mm.code != "" {
		mm.items = append(mm.items, messageMenuItem{"Copy code block", "Copy only the code block you clicked", menuCopyCode})
	}
	if mm.user {
		mm.items = append(mm.items, messageMenuItem{"Rewind to here", "Remove this prompt and everything after, then edit it", menuRewind})
	}
	m.MessageMenu = mm
	return true
}

// handleMessageMenu routes input while the overlay is open. handled is false
// when the message should continue to the normal handlers; redraw is false
// when nothing visible changed.
func (m *Model) handleMessageMenu(msg tea.Msg) (handled, redraw bool, cmd tea.Cmd) {
	mm := m.MessageMenu
	if !m.transcriptInteractive() || m.Focused.ID() != mm.agentID {
		m.MessageMenu = nil
		return false, true, nil
	}
	switch msg := msg.(type) {
	case tea.KeyPressMsg:
		switch msg.String() {
		case "up", "shift+tab":
			mm.index = (mm.index - 1 + len(mm.items)) % len(mm.items)
		case "down", "tab":
			mm.index = (mm.index + 1) % len(mm.items)
		case "enter":
			return true, true, m.runMessageMenu(mm.items[mm.index].action)
		case "esc":
			m.MessageMenu = nil
		case "ctrl+c":
			m.MessageMenu = nil
			return false, true, nil
		}
		// The overlay is modal: other keys do nothing.
		return true, true, nil
	case tea.MouseMotionMsg:
		mouse := msg.Mouse()
		if i := mm.layout(m.Width, m.Height).itemAt(mouse.X, mouse.Y); i >= 0 && i != mm.index {
			mm.index = i
			return true, true, nil
		}
		return true, false, nil
	case tea.MouseClickMsg:
		mouse := msg.Mouse()
		l := mm.layout(m.Width, m.Height)
		if mouse.Button == tea.MouseLeft && l.contains(mouse.X, mouse.Y) {
			if i := l.itemAt(mouse.X, mouse.Y); i >= 0 {
				return true, true, m.runMessageMenu(mm.items[i].action)
			}
			return true, false, nil
		}
		// A click outside the card dismisses it.
		m.MessageMenu = nil
		return true, true, nil
	case tea.MouseMsg:
		// Wheel and release events never reach the transcript behind.
		return true, false, nil
	}
	return false, false, nil
}

func (m *Model) runMessageMenu(action messageMenuAction) tea.Cmd {
	mm := m.MessageMenu
	m.MessageMenu = nil
	switch action {
	case menuCopy:
		label := "copied response to clipboard"
		if mm.user {
			label = "copied prompt to clipboard"
		}
		return m.copyToClipboard(mm.block.Content, label)
	case menuCopyCode:
		return m.copyToClipboard(mm.code, "copied code block to clipboard")
	case menuRewind:
		if s := m.GetAgentState(m.Focused.ID()); s.State != StateIdle && s.State != StateContextWarning {
			return m.toast("wait until the agent is idle to rewind", true)
		}
		history := m.Focused.History()
		idx := mm.block.MessageIndex
		if idx < 0 || idx >= len(history) || history[idx].Role != "user" {
			return m.toast("message is no longer in the history", true)
		}
		content := strings.TrimSpace(history[idx].Content.UIString())
		if content == "" {
			content = strings.TrimSpace(history[idx].Content.String())
		}
		return m.rewindTo(idx, content)
	}
	return nil
}

func (m *Model) copyToClipboard(text, label string) tea.Cmd {
	if err := clipboard.WriteAll(text); err != nil {
		return m.toast("copy failed: "+err.Error(), true)
	}
	return m.toast(label, false)
}

func (m *Model) toast(message string, warning bool) tea.Cmd {
	m.ToastMessage = message
	m.ToastWarning = warning
	m.ToastExpireTime = time.Now().UnixMilli() + 3000
	m.updateViewport()
	return tea.Tick(3*time.Second, func(time.Time) tea.Msg { return clearToastMsg{} })
}

// rewindTo drops the history from index on and puts content back into the
// input box, so the prompt can be edited and sent again.
func (m *Model) rewindTo(index int, content string) tea.Cmd {
	m.Input.Reset()
	m.Input.SetValue(content)
	m.Input.CursorEnd()

	if err := m.Focused.Rewind(index); err != nil {
		m.Err = err
		return nil
	}

	m.Mode = ViewChat
	m.RewindEntries = nil

	s := m.GetAgentState(m.Focused.ID())
	s.RenderedHistory = nil
	s.CachedHistoryLen = 0
	s.CachedHistoryTokens = 0
	s.LastTotalContent = ""
	s.CumulativeTokenCount = common.CalculateHistoryTokens(
		m.Focused.History(),
		m.Focused.SystemPrompt(),
		m.Focused.ToolDefinitions(),
	)
	return m.toast("conversation rewound", false)
}

// codeBlockAt returns the fenced code block in content that the rendered row
// belongs to, matching the row's visible text against the block's lines.
// It returns "" when the row is not inside a code block.
func codeBlockAt(content, row string) string {
	needle := strings.TrimSpace(strings.Trim(strings.TrimSpace(row), "│|"))
	if len([]rune(needle)) < 3 {
		return ""
	}
	lines := strings.Split(content, "\n")
	for i := 0; i < len(lines); i++ {
		fence := fenceOf(lines[i])
		if fence == "" {
			continue
		}
		var body []string
		j := i + 1
		for ; j < len(lines); j++ {
			if t := strings.TrimSpace(lines[j]); strings.HasPrefix(t, fence) && strings.Trim(t, fence[:1]) == "" {
				break
			}
			body = append(body, lines[j])
		}
		for _, l := range body {
			l = strings.TrimSpace(strings.ReplaceAll(l, "\t", "    "))
			if l == "" {
				continue
			}
			// Rows on screen may show the narrowed form (cellwidth.go).
			for _, l := range []string{l, narrowClusters(l)} {
				if strings.Contains(l, needle) || (len([]rune(l)) >= 4 && strings.Contains(needle, l)) {
					return strings.Join(body, "\n")
				}
			}
		}
		i = j
	}
	return ""
}

// fenceOf returns the fence opening line's marker (``` or ~~~, possibly
// longer), or "" when the line opens no code block.
func fenceOf(line string) string {
	t := strings.TrimSpace(line)
	for _, c := range []string{"`", "~"} {
		n := 0
		for n < len(t) && t[n:n+1] == c {
			n++
		}
		if n >= 3 {
			return t[:n]
		}
	}
	return ""
}
