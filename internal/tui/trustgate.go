package tui

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"unicode"

	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"
	"github.com/charmbracelet/x/ansi"
	"github.com/rivo/uniseg"

	"late/internal/trust"
)

// This file implements the pre-flight project-trust gate: the full-screen
// security prompt shown before late is allowed to touch anything under a
// project's `.late` directory. The whole design point is that NOTHING has
// been loaded yet — the inventory below is directory metadata only, and every
// name it shows comes from a hostile filesystem, so it is sanitized before it
// ever reaches the renderer (see sanitizeGateName).

const (
	// gateNameMaxRunes caps how wide a hostile filename can stretch the box.
	gateNameMaxRunes = 48
	// gateInventoryMax is the number of `.late` entries listed before the
	// list collapses into an "… and N more" line.
	gateInventoryMax = 12

	// gateEllipsis marks any truncated name, note or body row so a cut never
	// reads as a complete (but different) value.
	gateEllipsis = "…"
	// gateBoxOverhead is the vertical space the box adds around its content:
	// one border line above and below plus one padding line above and below.
	gateBoxOverhead = 4
)

// RunTrustGate shows a full-screen security prompt and blocks until the user
// chooses. It must only ever be called before any content under the project's
// `.late` directory is read, and it must never be called when stdin is not a
// terminal. vteCompat applies the same VTE screen workaround as the main TUI
// (see Model.VTECompat).
func RunTrustGate(cwd string, vteCompat bool) (trust.Choice, error) {
	abs, err := filepath.Abs(cwd)
	if err != nil {
		abs = filepath.Clean(cwd)
	}

	// The inventory is built BEFORE the program starts: the UI is purely
	// presentational and never touches the filesystem during Update/View.
	m := &gateModel{
		cwd:       abs,
		inventory: buildGateInventory(abs),
		vteCompat: vteCompat,
	}

	prog := &gateProgram{m: m}
	if _, runErr := tea.NewProgram(prog).Run(); runErr != nil {
		return trust.ChoiceSafe, runErr
	}
	if m.choice == nil {
		// Quit row, q, Esc or Ctrl+C: the user does not want to start the
		// session at all, so the caller exits without loading anything.
		return trust.ChoiceQuit, nil
	}
	return *m.choice, nil
}

// gateProgram adapts gateModel to tea.Model. Bubble Tea v2 requires
// View() tea.View (not View() string) and declares the alt screen through
// that view; keeping gateModel.View() a plain string renderer keeps the
// gate testable without a terminal.
type gateProgram struct{ m *gateModel }

func (g *gateProgram) Init() tea.Cmd { return g.m.Init() }

func (g *gateProgram) Update(msg tea.Msg) (tea.Model, tea.Cmd) { return g.m.Update(msg) }

func (g *gateProgram) View() tea.View {
	content := g.m.View()
	if g.m.vteCompat {
		// Same final pass as Model.View: without it VTE terminals paint
		// their profile background after every style reset.
		content = sanitizeVTE(content, g.m.width, cellWidth{grapheme: g.m.graphemeWidth})
	}
	v := tea.NewView(content)
	v.AltScreen = true
	v.BackgroundColor = appBgColor
	return v
}

// gateInvEntry is one sanitized, display-ready line of the `.late` inventory.
type gateInvEntry struct {
	Name string // sanitized, display-ready
	Note string // e.g. "(symlink -> /elsewhere)", "(directory)", ""
}

// buildGateInventory lists ONLY the top-level names of $CWD/.late at depth 1.
// It reads no file contents, parses nothing, and follows no symlinks: this is
// directory metadata only, because the entire point of the gate is that
// nothing under `.late` has been loaded yet. An unreadable (or missing)
// directory yields nil, and the UI then shows "no project-local extensions
// detected".
func buildGateInventory(cwd string) []gateInvEntry {
	dir := filepath.Join(cwd, trust.ProjectLocalDirName)

	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil
	}

	var out []gateInvEntry

	// Lstat the `.late` root itself: a repository is allowed to make the
	// extension directory a symlink pointing anywhere, and the user deserves
	// to see that before agreeing to run it.
	if fi, lerr := os.Lstat(dir); lerr == nil && fi.Mode()&os.ModeSymlink != 0 {
		target, rerr := os.Readlink(dir)
		if rerr != nil {
			target = "?"
		}
		out = append(out, gateInvEntry{
			Name: sanitizeGateName(trust.ProjectLocalDirName),
			Note: sanitizeGateName(fmt.Sprintf("(symlink -> %s)", target)),
		})
	}

	for _, e := range entries {
		name := sanitizeGateName(e.Name())
		if e.IsDir() {
			name += "/"
		}
		var note string
		switch {
		case e.Type()&os.ModeSymlink != 0:
			// DirEntry.Type comes from lstat, so this sees the link itself
			// without following it.
			target, rerr := os.Readlink(filepath.Join(dir, e.Name()))
			if rerr != nil {
				target = "?"
			}
			note = fmt.Sprintf("(symlink -> %s)", target)
		case e.IsDir():
			note = "(directory)"
		}
		out = append(out, gateInvEntry{
			Name: name,
			Note: sanitizeGateName(note),
		})
	}

	if len(out) > gateInventoryMax {
		extra := len(out) - gateInventoryMax
		out = out[:gateInventoryMax]
		out = append(out, gateInvEntry{Name: fmt.Sprintf("… and %d more", extra)})
	}
	return out
}

// sanitizeGateName makes a hostile filename safe to render:
//
//   - ANSI escape sequences are stripped (a repository must not be able to
//     repaint our terminal, fake prompts, or inject cursor movement),
//   - C0/C1 control characters and any other non-printable rune become '?',
//   - the result is truncated to gateNameMaxRunes graphemes (not bytes), so
//     a 200-rune name cannot blow up the layout. Truncation always leaves a
//     trailing "…" (counted inside the cap) so a cut symlink target or
//     filename never reads as a complete — but different — value.
//
// The result is plain printable text; alignment padding is applied at render
// time in gateModel.View.
func sanitizeGateName(name string) string {
	if name == "" {
		return ""
	}
	// ansi.Strip removes CSI/OSC/DCS and other escape sequences the way the
	// rest of the package measures visible text.
	name = ansi.Strip(name)

	var clusters []string
	gr := uniseg.NewGraphemes(name)
	for gr.Next() {
		clusters = append(clusters, gr.Str())
	}
	// When truncating, keep one fewer cluster to make room for the ellipsis
	// so the result never exceeds gateNameMaxRunes graphemes.
	limit := gateNameMaxRunes
	truncated := len(clusters) > limit
	if truncated {
		limit--
	}

	var b strings.Builder
	b.Grow(len(name))
	for _, cluster := range clusters[:min(limit, len(clusters))] {
		for _, r := range cluster {
			// C0 (0x00-0x1F incl. ESC/NUL/newline), DEL, C1 (0x7F-0x9F) and
			// anything else unicode considers non-printable becomes '?'.
			if r < 0x20 || (r >= 0x7f && r <= 0x9f) || !unicode.IsPrint(r) {
				r = '?'
			}
			b.WriteRune(r)
		}
	}
	if truncated {
		b.WriteString(gateEllipsis)
	}
	return b.String()
}

// gateOption is one row of the fixed option list.
type gateOption struct {
	label string
	desc  string
}

// gateOptions is the FIXED option order: Safe, Trust, Quit. selected defaults
// to 0 so "Safe mode" is highlighted by default — the gate fails safe.
var gateOptions = []gateOption{
	{label: "Safe mode", desc: "ignore .late entirely for this run"},
	{label: "Load and trust", desc: "run project extensions and remember this folder"},
	{label: "Quit"},
}

// NOTE: trust.ProjectLocalDirName is already spelled ".late"; the gate's prose
// must use it verbatim — prepending another dot here once rendered "..late".
const gateIntroText = "This folder contains a " + trust.ProjectLocalDirName +
	" directory holding project-local extensions that late would normally load and execute."

const gateWarnText = "Loading this folder means running code from it with no further warning, " +
	"and that project-local allowlists inside " + trust.ProjectLocalDirName +
	" can suppress future approval prompts for commands from this folder."

const gateFooterHint = "↑↓ move · enter select · t trust · s safe · q quit"

// gateModel is the trust gate's Bubble Tea state. It is purely presentational:
// every piece of data it renders was collected before the program started.
type gateModel struct {
	cwd       string
	width     int
	height    int
	selected  int
	choice    *trust.Choice // nil until the user decides; nil on quit
	inventory []gateInvEntry
	// vteCompat enables the VTE screen workaround (sanitizeVTE).
	vteCompat bool
	// graphemeWidth mirrors the renderer's width method, exactly like
	// Model.graphemeWidth, so sanitizeVTE pads and clips rows the way the
	// renderer measures them.
	graphemeWidth bool
}

func (m *gateModel) Init() tea.Cmd { return nil }

// Update handles one message. Key dispatch follows the package idiom
// (update.go): KeyPressMsg.String() is matched, key releases are dropped, and
// every unrecognised key is IGNORED — an unknown key must never quit the gate
// or grant trust.
//
// It returns the gateProgram wrapper rather than the bare model because
// bubbletea v2's tea.Model interface requires View() tea.View, while
// gateModel.View stays a plain string renderer (see gateProgram).
func (m *gateModel) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	switch msg := msg.(type) {
	case tea.WindowSizeMsg:
		m.width = msg.Width
		m.height = msg.Height
		return m.wrap(), nil
	case tea.ModeReportMsg:
		// Follow the renderer's switch to grapheme widths (see Model.Update).
		if msg.Mode == ansi.ModeUnicodeCore {
			m.graphemeWidth = msg.Value == ansi.ModeReset || msg.Value == ansi.ModeSet || msg.Value == ansi.ModePermanentlySet
		}
		return m.wrap(), nil
	case tea.KeyReleaseMsg:
		// Releases carry no action here (same reasoning as update.go).
		return m.wrap(), nil
	case tea.KeyPressMsg:
		switch msg.String() {
		case "t":
			return m.wrap(), m.decide(trust.ChoiceTrust)
		case "s":
			return m.wrap(), m.decide(trust.ChoiceSafe)
		case "enter":
			// Activate the highlighted row (default 0 = Safe mode).
			switch max(0, min(m.selected, len(gateOptions)-1)) {
			case 0:
				return m.wrap(), m.decide(trust.ChoiceSafe)
			case 1:
				return m.wrap(), m.decide(trust.ChoiceTrust)
			default:
				return m.wrap(), tea.Quit // Quit row: choice stays nil.
			}
		case "q", "esc", "ctrl+c":
			// Quitting is not trust: choice stays nil, RunTrustGate reports
			// ChoiceQuit and late exits without loading anything.
			return m.wrap(), tea.Quit
		case "up", "k", "shift+tab":
			m.selected = max(0, m.selected-1)
			return m.wrap(), nil
		case "down", "j", "tab":
			m.selected = min(len(gateOptions)-1, m.selected+1)
			return m.wrap(), nil
		}
		// Every unhandled key is ignored below.
	}
	return m.wrap(), nil
}

// wrap returns this model boxed as a tea.Model.
func (m *gateModel) wrap() tea.Model { return &gateProgram{m: m} }

// decide records the user's choice and returns the command that stops the program.
func (m *gateModel) decide(c trust.Choice) tea.Cmd {
	m.choice = &c
	return tea.Quit
}

// gateRenderBox wraps lines in the warning-bordered, fixed-width box shared by
// the full and compact layouts. lipgloss v2's Width includes padding and
// border, so the block width is the content width plus 2 padding columns per
// side and a 1-cell border.
func gateRenderBox(inner int, lines []string) string {
	return lipgloss.NewStyle().
		Padding(1, 2).
		Border(lipgloss.RoundedBorder()).
		BorderForeground(warnBorderColor).
		BorderBackground(appBgColor).
		Background(appBgColor).
		Width(inner + 6).
		Render(lipgloss.JoinVertical(lipgloss.Left, lines...))
}

// View renders the gate as a centred, warning-bordered box. It guards against
// zero/negative dimensions (no WindowSizeMsg yet, or a hostile terminal size)
// so it can never panic, and degrades gracefully on short terminals: when the
// full layout does not fit vertically it falls back to a compact layout
// (header, cwd, options, hint), and when even that does not fit it renders
// the compact content top-aligned WITHOUT a surrounding box rather than
// emitting something taller than the screen. All body content shares one
// 2-cell indent (the box padding) and one truncation policy: every overlong
// row is cut with a trailing "…".
func (m *gateModel) View() string {
	// Sane minimums: a 0x0 model still renders usable content.
	w := max(m.width, 24)
	h := max(m.height, 8)

	// Minimum inner width keeps the header row ("⚠  Untrusted project",
	// 21 cells) on a single line even on a tiny terminal.
	inner := w - 8 // border (2) + padding (4) + breathing room
	inner = min(max(inner, 24), 72)

	headerStyle := lipgloss.NewStyle().
		Foreground(warnBorderColor).Bold(true).Background(appBgColor)
	bodyStyle := lipgloss.NewStyle().Foreground(textColor).Background(appBgColor)
	mutedStyle := lipgloss.NewStyle().Foreground(subtextColor).Background(appBgColor)
	noteStyle := lipgloss.NewStyle().Foreground(mutedTextColor).Background(appBgColor)
	selectedStyle := lipgloss.NewStyle().
		Foreground(warnBorderColor).Bold(true).Background(appBgColor)
	dimStyle := lipgloss.NewStyle().Foreground(subtextColor).Background(appBgColor)
	// A local footer style rather than viewFooterStyle: the shared style adds
	// PaddingLeft(1), which would knock the hint out of line with every other
	// body row. Other views keep using viewFooterStyle untouched.
	footerStyle := lipgloss.NewStyle().
		Foreground(mutedTextColor).Background(appBgColor)

	// 1. Header + resolved cwd.
	headerLines := make([]string, 0, 4)
	headerLines = append(headerLines, headerStyle.Render("⚠  Untrusted project"))
	for _, l := range wrapTodoText(m.cwd, inner) {
		headerLines = append(headerLines, mutedStyle.Render(l))
	}

	// 2. What `.late` means.
	introLines := make([]string, 0, 4)
	for _, l := range wrapTodoText(gateIntroText, inner) {
		introLines = append(introLines, bodyStyle.Render(l))
	}

	// 3. Inventory (already sanitized at build time). No extra indent: the
	// box padding provides the same 2-cell indent as every other body row.
	invLines := make([]string, 0, len(m.inventory)+1)
	if len(m.inventory) == 0 {
		invLines = append(invLines, mutedStyle.Render("no project-local extensions detected"))
	} else {
		nameWidth := 0
		for _, e := range m.inventory {
			if nw := ansi.StringWidth(e.Name); nw > nameWidth {
				nameWidth = nw
			}
		}
		for _, e := range m.inventory {
			row := e.Name + strings.Repeat(" ", max(0, nameWidth-ansi.StringWidth(e.Name)))
			if e.Note != "" {
				row = strings.TrimRight(row, " ") + "  " + noteStyle.Render(e.Note)
			}
			// Same ellipsis policy as the option rows: a chopped row must
			// never look like a complete one.
			invLines = append(invLines, ansi.Truncate(bodyStyle.Render(row), inner, gateEllipsis))
		}
	}

	// 4. The warning.
	warnLines := make([]string, 0, 4)
	for _, l := range wrapTodoText(gateWarnText, inner) {
		warnLines = append(warnLines, bodyStyle.Render(l))
	}

	// 5. Options, fixed order Safe / Trust / Quit.
	optLines := make([]string, 0, len(gateOptions))
	selected := max(0, min(m.selected, len(gateOptions)-1))
	for i, opt := range gateOptions {
		row := opt.label
		if opt.desc != "" {
			row += " — " + opt.desc
		}
		st := dimStyle
		if i == selected {
			// The marker is part of the row, so the selected label lines up
			// with every other body row's left edge.
			row = "❯ " + opt.label
			if opt.desc != "" {
				row += " — " + opt.desc
			}
			st = selectedStyle
		}
		optLines = append(optLines, ansi.Truncate(st.Render(row), inner, gateEllipsis))
	}

	// 6. Footer hint.
	footerLine := ansi.Truncate(footerStyle.Render(gateFooterHint), inner, gateEllipsis)

	// Vertical fit: full layout first, then compact (header + cwd, options,
	// hint), then box-less top-aligned compact content.
	fullHeight := len(headerLines) + 1 + len(introLines) + 1 + len(invLines) +
		1 + len(warnLines) + 1 + len(optLines) + 1 + 1 + gateBoxOverhead
	compactLines := make([]string, 0, len(headerLines)+len(optLines)+4)
	compactLines = append(compactLines, headerLines...)
	compactLines = append(compactLines, "")
	compactLines = append(compactLines, optLines...)
	compactLines = append(compactLines, "", footerLine)
	compactHeight := len(compactLines) + gateBoxOverhead

	whitespace := lipgloss.WithWhitespaceStyle(lipgloss.NewStyle().Background(appBgColor))
	switch {
	case fullHeight <= h:
		lines := make([]string, 0, fullHeight)
		lines = append(lines, headerLines...)
		lines = append(lines, "")
		lines = append(lines, introLines...)
		lines = append(lines, "")
		lines = append(lines, invLines...)
		lines = append(lines, "")
		lines = append(lines, warnLines...)
		lines = append(lines, "")
		lines = append(lines, optLines...)
		lines = append(lines, "")
		lines = append(lines, footerLine)
		// Mirror the EscConfirmPending modal's placement approach.
		return lipgloss.Place(w, h, lipgloss.Center, lipgloss.Center,
			gateRenderBox(inner, lines), whitespace)
	case compactHeight <= h:
		return lipgloss.Place(w, h, lipgloss.Center, lipgloss.Center,
			gateRenderBox(inner, compactLines), whitespace)
	default:
		// Even the compact form does not fit: drop the box entirely and
		// top-align the content instead of emitting a box taller than the
		// terminal.
		if len(compactLines) > h {
			compactLines = compactLines[:h]
		}
		return lipgloss.Place(w, h, lipgloss.Left, lipgloss.Top,
			strings.Join(compactLines, "\n"), whitespace)
	}
}
