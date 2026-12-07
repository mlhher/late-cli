package tui

import (
	"regexp"
	"strings"
	"testing"

	"late/internal/client"

	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"
	uv "github.com/charmbracelet/ultraviolet"
	"github.com/charmbracelet/x/ansi"
)

type rewindRecorder struct {
	benchmarkOrchestrator
	rewound []int
}

func (o *rewindRecorder) Rewind(index int) error {
	o.rewound = append(o.rewound, index)
	o.history = o.history[:index]
	return nil
}

func menuTestModel(t *testing.T) (*Model, *rewindRecorder) {
	t.Helper()
	orch := &rewindRecorder{benchmarkOrchestrator: benchmarkOrchestrator{history: []client.ChatMessage{
		{Role: "user", Content: client.TextContent("first prompt")},
		{Role: "assistant", Content: client.TextContent("Here you go:\n\n```go\nfmt.Println(\"hello menu\")\n```\n\nDone.")},
		{Role: "user", Content: client.TextContent("second prompt")},
	}}}
	model := NewModel(orch, nil, nil)
	model.Width = 100
	model.Height = 40
	model.updateLayout()
	renderTestTranscript(&model)
	return &model, orch
}

// screenRowOf returns the on-screen row of the first transcript row whose
// text contains needle.
func screenRowOf(t *testing.T, m *Model, needle string) int {
	t.Helper()
	s := m.GetAgentState(m.Focused.ID())
	for i, row := range s.Transcript.rows {
		if strings.Contains(ansi.Strip(row), needle) {
			y := i - s.Transcript.offset
			if y < 0 || y >= m.Viewport.Height() {
				t.Fatalf("%q is off screen", needle)
			}
			return y
		}
	}
	t.Fatalf("%q not in transcript", needle)
	return 0
}

func click(m *Model, x, y int) tea.Cmd {
	updated, cmd := m.Update(tea.MouseClickMsg(tea.Mouse{X: x, Y: y, Button: tea.MouseLeft}))
	*m = updated.(Model)
	return cmd
}

func doubleClick(m *Model, x, y int) {
	click(m, x, y)
	click(m, x, y)
}

func key(m *Model, k tea.Key) {
	updated, _ := m.Update(tea.KeyPressMsg(k))
	*m = updated.(Model)
}

func menuLabels(m *Model) []string {
	var labels []string
	for _, it := range m.MessageMenu.items {
		labels = append(labels, it.label)
	}
	return labels
}

func TestClickOnPromptOpensMenuWithRewind(t *testing.T) {
	m, _ := menuTestModel(t)
	doubleClick(m, 10, screenRowOf(t, m, "first prompt"))
	if m.MessageMenu == nil {
		t.Fatal("click on a prompt did not open the menu")
	}
	if got := strings.Join(menuLabels(m), ","); got != "Copy prompt,Rewind to here" {
		t.Fatalf("items = %s", got)
	}
	screen := ansi.Strip(m.buildScreen().Content)
	if !strings.Contains(screen, "Rewind to here") {
		t.Fatalf("menu not drawn:\n%s", screen)
	}

	key(m, tea.Key{Code: tea.KeyEscape})
	if m.MessageMenu != nil {
		t.Fatal("esc did not close the menu")
	}
	if m.EscConfirmPending {
		t.Fatal("esc closing the menu also armed the stop prompt")
	}
}

func TestClickOnCodeOffersCopyCodeBlock(t *testing.T) {
	m, _ := menuTestModel(t)
	doubleClick(m, 10, screenRowOf(t, m, "hello menu"))
	if m.MessageMenu == nil {
		t.Fatal("click on a reply did not open the menu")
	}
	if got := strings.Join(menuLabels(m), ","); got != "Copy response,Copy code block" {
		t.Fatalf("items = %s", got)
	}
	if m.MessageMenu.code != `fmt.Println("hello menu")` {
		t.Fatalf("code = %q", m.MessageMenu.code)
	}

	// The prose of the same reply offers no code block.
	key(m, tea.Key{Code: tea.KeyEscape})
	doubleClick(m, 10, screenRowOf(t, m, "Here you go"))
	if got := strings.Join(menuLabels(m), ","); got != "Copy response" {
		t.Fatalf("items on prose = %s", got)
	}
}

func TestMenuRewindTruncatesAndRestoresPrompt(t *testing.T) {
	m, orch := menuTestModel(t)
	doubleClick(m, 10, screenRowOf(t, m, "second prompt"))
	mm := m.MessageMenu
	if mm == nil {
		t.Fatal("menu did not open")
	}
	// Click the "Rewind to here" item inside the card.
	l := mm.layout(m.Width, m.Height)
	click(m, l.x+l.w/2, l.itemRows[1]+1)
	if len(orch.rewound) != 1 || orch.rewound[0] != 2 {
		t.Fatalf("rewound = %v, want [2]", orch.rewound)
	}
	if m.MessageMenu != nil {
		t.Fatal("menu stayed open after its action")
	}
	if got := m.Input.Value(); got != "second prompt" {
		t.Fatalf("input = %q", got)
	}
}

func TestMenuRewindWaitsForIdleAgent(t *testing.T) {
	m, orch := menuTestModel(t)
	doubleClick(m, 10, screenRowOf(t, m, "first prompt"))
	m.GetAgentState(m.Focused.ID()).State = StateStreaming
	key(m, tea.Key{Code: tea.KeyDown})
	key(m, tea.Key{Code: tea.KeyEnter})
	if len(orch.rewound) != 0 {
		t.Fatalf("rewound while busy: %v", orch.rewound)
	}
	if !m.ToastWarning {
		t.Fatalf("no warning toast, got %q", m.ToastMessage)
	}
}

func TestMenuIsModal(t *testing.T) {
	m, _ := menuTestModel(t)
	doubleClick(m, 10, screenRowOf(t, m, "first prompt"))
	key(m, tea.Key{Code: 'x', Text: "x"})
	if m.MessageMenu == nil {
		t.Fatal("typing closed the overlay")
	}
	if got := m.Input.Value(); got != "" {
		t.Fatalf("input = %q, key leaked behind the overlay", got)
	}
	// A click outside the card dismisses it without acting.
	click(m, 0, 0)
	if m.MessageMenu != nil {
		t.Fatal("click outside did not dismiss the overlay")
	}
}

func TestHoverSelectsItem(t *testing.T) {
	m, _ := menuTestModel(t)
	doubleClick(m, 10, screenRowOf(t, m, "first prompt"))
	l := m.MessageMenu.layout(m.Width, m.Height)
	updated, _ := m.Update(tea.MouseMotionMsg(tea.Mouse{X: l.x + 3, Y: l.itemRows[1]}))
	*m = updated.(Model)
	if m.MessageMenu.index != 1 {
		t.Fatalf("hover index = %d, want 1", m.MessageMenu.index)
	}
	if v := m.buildScreen(); v.MouseMode != tea.MouseModeAllMotion {
		t.Fatal("overlay does not request hover motion events")
	}
	key(m, tea.Key{Code: tea.KeyEscape})
	if v := m.buildScreen(); v.MouseMode != tea.MouseModeCellMotion {
		t.Fatal("motion reporting stayed on after the overlay closed")
	}
}

func TestCodeBlockAt(t *testing.T) {
	content := "intro line\n```sh\nmake build\nmake test\n```\ntail\n~~~\nother block\n~~~"
	tests := []struct{ row, want string }{
		{"   make test   ", "make build\nmake test"},
		{"│ other block", "other block"},
		{"intro line", ""},
		{"", ""},
	}
	for _, tt := range tests {
		if got := codeBlockAt(content, tt.row); got != tt.want {
			t.Errorf("codeBlockAt(%q) = %q, want %q", tt.row, got, tt.want)
		}
	}
}

func TestDimmingKeepsTextAttributes(t *testing.T) {
	m, _ := menuTestModel(t)
	doubleClick(m, 10, screenRowOf(t, m, "first prompt"))
	screen := lipgloss.NewStyle().Italic(true).Foreground(textColor).Render("thinking hard") +
		strings.Repeat("\n", m.Height-1)
	out := m.renderMessageMenu(screen)

	canvas := lipgloss.NewCanvas(m.Width, strings.Count(out, "\n")+1)
	canvas.Compose(lipgloss.NewLayer(out))
	c := canvas.CellAt(0, 0)
	if c.Content != "t" {
		t.Fatalf("cell = %q, want the dimmed text", c.Content)
	}
	if c.Style.Attrs&uv.AttrItalic == 0 {
		t.Fatal("italic was dropped by the dim pass")
	}
	r, g, b, _ := c.Style.Fg.RGBA()
	wr, wg, wb, _ := newColorDimmer(appBgColor, menuDimKeep)(textColor).RGBA()
	if r != wr || g != wg || b != wb {
		t.Fatalf("fg = %v, want text color blended toward the background", c.Style.Fg)
	}
}

// Cells without a background of their own must get the app background, or
// the canvas emits a combined reset (\x1b[49;22m) that sanitizeVTE misses
// and VTE fills with the terminal's profile background.
func TestDimmingNeverEmitsBackgroundReset(t *testing.T) {
	m, _ := menuTestModel(t)
	doubleClick(m, 10, screenRowOf(t, m, "first prompt"))
	bold := lipgloss.NewStyle().Bold(true).Foreground(primaryColor).Background(appBgColor).Render("orchestrator")
	line := bold + "  " + lipgloss.NewStyle().Foreground(mutedTextColor).Background(appBgColor).Render("main")
	out := m.renderMessageMenu(line + strings.Repeat("\n", m.Height-1))
	if sgrResetsBackground(out) {
		t.Fatalf("dimmed screen resets the background:\n%q", strings.SplitN(out, "\n", 2)[0])
	}
}

// sgrResetsBackground reports whether any SGR sequence in s sets the default
// background (49) other than as a trailing full reset, skipping the
// components of extended colors (38/48/58;2;r;g;b and ;5;n).
func sgrResetsBackground(s string) bool {
	for _, m := range regexp.MustCompile(`\x1b\[([0-9;]*)m`).FindAllStringSubmatch(s, -1) {
		params := strings.Split(m[1], ";")
		for i := 0; i < len(params); i++ {
			switch params[i] {
			case "38", "48", "58":
				if i+1 < len(params) && params[i+1] == "2" {
					i += 4
				} else {
					i += 2
				}
			case "49":
				return true
			}
		}
	}
	return false
}

func TestColorDimmerDarkensTowardBackground(t *testing.T) {
	dim := newColorDimmer(appBgColor, menuDimKeep)
	// The near-invisible empty context bar must not get brighter.
	r, g, b, _ := dim(borderColor).RGBA()
	or, og, ob, _ := borderColor.RGBA()
	if r > or || g > og || b > ob {
		t.Fatalf("dimmed %v is brighter than the original", dim(borderColor))
	}
	if d := dim(appBgColor); d != dim(appBgColor) {
		t.Fatal("cache returned different colors")
	}
	br, bg, bb, _ := appBgColor.RGBA()
	r, g, b, _ = dim(appBgColor).RGBA()
	if r>>8 != br>>8 || g>>8 != bg>>8 || b>>8 != bb>>8 {
		t.Fatalf("app background changed under dimming: %v", dim(appBgColor))
	}
}

func TestSingleClickDoesNotOpenMenu(t *testing.T) {
	m, _ := menuTestModel(t)
	y := screenRowOf(t, m, "first prompt")
	click(m, 10, y)
	if m.MessageMenu != nil {
		t.Fatal("a single click opened the menu")
	}
	// Two clicks on different cells are not a double click either.
	click(m, 11, y)
	if m.MessageMenu != nil {
		t.Fatal("clicks on different cells opened the menu")
	}
	click(m, 11, y)
	if m.MessageMenu == nil {
		t.Fatal("a double click did not open the menu")
	}
}
