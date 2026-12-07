package tui

import (
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"unicode/utf8"

	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"
	"github.com/charmbracelet/x/ansi"

	"late/internal/trust"
)

// gateTestKey builds a key-press message for a plain code.
func gateTestKey(code rune) tea.Msg {
	return tea.KeyPressMsg(tea.Key{Code: code})
}

// gateTestChoice is a pointer-to-choice helper for table cases.
func gateTestChoice(c trust.Choice) *trust.Choice { return &c }

// gateModelFrom unwraps the tea.Model returned by gateModel.Update. Bubble
// Tea v2's tea.Model interface requires View() tea.View, so Update hands back
// the gateProgram wrapper around the (terminal-free) gateModel.
func gateModelFrom(t *testing.T, model tea.Model) (*gateModel, bool) {
	t.Helper()
	p, ok := model.(*gateProgram)
	if !ok {
		t.Fatalf("Update returned %T, want *gateProgram wrapping *gateModel", model)
	}
	return p.m, true
}

func TestGateModelUpdateChoices(t *testing.T) {
	tests := []struct {
		name     string
		msg      tea.Msg
		setup    func(m *gateModel)
		wantQuit bool
		want     *trust.Choice // nil expectation means "choice must stay nil"
	}{
		{
			name:     "t trusts",
			msg:      gateTestKey('t'),
			wantQuit: true,
			want:     gateTestChoice(trust.ChoiceTrust),
		},
		{
			name:     "s chooses safe mode",
			msg:      gateTestKey('s'),
			wantQuit: true,
			want:     gateTestChoice(trust.ChoiceSafe),
		},
		{
			name:     "enter on default row chooses safe",
			msg:      gateTestKey(tea.KeyEnter),
			wantQuit: true,
			want:     gateTestChoice(trust.ChoiceSafe),
		},
		{
			name:     "enter on trust row trusts",
			msg:      gateTestKey(tea.KeyEnter),
			setup:    func(m *gateModel) { m.selected = 1 },
			wantQuit: true,
			want:     gateTestChoice(trust.ChoiceTrust),
		},
		{
			name:     "enter on quit row leaves choice nil",
			msg:      gateTestKey(tea.KeyEnter),
			setup:    func(m *gateModel) { m.selected = 2 },
			wantQuit: true,
			want:     nil,
		},
		{
			name:     "q quits without deciding",
			msg:      gateTestKey('q'),
			wantQuit: true,
			want:     nil,
		},
		{
			name:     "esc quits without deciding",
			msg:      gateTestKey(tea.KeyEscape),
			wantQuit: true,
			want:     nil,
		},
		{
			name:     "ctrl+c quits without deciding",
			msg:      tea.KeyPressMsg(tea.Key{Code: 'c', Mod: tea.ModCtrl}),
			wantQuit: true,
			want:     nil,
		},
		{
			name:     "unhandled key x is ignored and does not quit",
			msg:      gateTestKey('x'),
			wantQuit: false,
			want:     nil,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			m := &gateModel{cwd: "/srv/demo"}
			if tt.setup != nil {
				tt.setup(m)
			}
			updated, cmd := m.Update(tt.msg)
			got, ok := gateModelFrom(t, updated)
			if !ok {
				return
			}
			if hasQuitMsg(cmd) != tt.wantQuit {
				t.Errorf("quit = %v, want %v", hasQuitMsg(cmd), tt.wantQuit)
			}
			if tt.want == nil {
				if got.choice != nil {
					t.Errorf("choice = %v, want nil", *got.choice)
				}
				return
			}
			if got.choice == nil {
				t.Fatalf("choice = nil, want %v", *tt.want)
			}
			if *got.choice != *tt.want {
				t.Errorf("choice = %v, want %v", *got.choice, *tt.want)
			}
		})
	}
}

func TestGateModelSelectionMovement(t *testing.T) {
	m := &gateModel{cwd: "/srv/demo"}
	if m.selected != 0 {
		t.Fatalf("default selected = %d, want 0 (Safe mode highlighted by default)", m.selected)
	}

	step := func(msg tea.Msg) {
		t.Helper()
		updated, _ := m.Update(msg)
		m, _ = gateModelFrom(t, updated)
	}

	step(gateTestKey(tea.KeyDown))
	step(gateTestKey(tea.KeyDown))
	step(gateTestKey(tea.KeyUp))
	if m.selected != 1 {
		t.Fatalf("after down,down,up selected = %d, want 1", m.selected)
	}

	// Clamp at the bottom: no wrap.
	for range 5 {
		step(gateTestKey(tea.KeyDown))
	}
	if m.selected != len(gateOptions)-1 {
		t.Fatalf("selected = %d, want clamp at %d", m.selected, len(gateOptions)-1)
	}

	// Clamp at the top: no negative index, no wrap.
	for range 10 {
		step(gateTestKey('k'))
	}
	if m.selected != 0 {
		t.Fatalf("selected = %d, want clamp at 0", m.selected)
	}

	// j / Tab move down, shift+Tab moves up.
	step(gateTestKey('j'))
	if m.selected != 1 {
		t.Fatalf("after j selected = %d, want 1", m.selected)
	}
	step(gateTestKey(tea.KeyTab))
	if m.selected != 2 {
		t.Fatalf("after tab selected = %d, want 2", m.selected)
	}
	step(tea.KeyPressMsg(tea.Key{Code: tea.KeyTab, Mod: tea.ModShift}))
	if m.selected != 1 {
		t.Fatalf("after shift+tab selected = %d, want 1", m.selected)
	}
}

func TestGateModelViewSmoke(t *testing.T) {
	sizes := []struct{ w, h int }{
		{0, 0},
		{20, 6},
		{40, 12},
		{80, 24},
		{200, 60},
	}
	for _, s := range sizes {
		m := &gateModel{
			cwd:       "/srv/late-demo",
			width:     s.w,
			height:    s.h,
			inventory: []gateInvEntry{{Name: "hooks/", Note: "(directory)"}},
		}
		out := m.View()
		plain := ansi.Strip(out)
		if !strings.Contains(plain, "Untrusted project") {
			t.Errorf("size %dx%d: view missing header:\n%s", s.w, s.h, plain)
		}
		if !strings.Contains(plain, "/srv/late-demo") {
			t.Errorf("size %dx%d: view missing cwd path:\n%s", s.w, s.h, plain)
		}
	}
}

// TestGateProgramViewVTECompat checks that the gate gets the main TUI's VTE
// workaround: with vteCompat every row starts with the app background and is
// padded to the full screen width, and without it the view is left as is.
func TestGateProgramViewVTECompat(t *testing.T) {
	const w, h = 80, 24
	newGate := func(vteCompat bool) *gateProgram {
		return &gateProgram{m: &gateModel{
			cwd:       "/srv/late-demo",
			width:     w,
			height:    h,
			inventory: []gateInvEntry{{Name: "plugins/", Note: "(directory)"}},
			vteCompat: vteCompat,
		}}
	}

	on := newGate(true)
	got := on.View().Content
	if want := sanitizeVTE(on.m.View(), w, cellWidth{}); got != want {
		t.Errorf("vteCompat view is not the sanitizeVTE pass of the gate view")
	}
	for i, line := range strings.Split(got, "\n") {
		if !strings.HasPrefix(line, appBgAnsi) {
			t.Errorf("row %d does not start with the app background: %q", i, line)
		}
		if lw := ansi.StringWidthWc(line); lw != w {
			t.Errorf("row %d is %d cells wide, want %d", i, lw, w)
		}
	}

	off := newGate(false)
	if got := off.View().Content; got != off.m.View() {
		t.Errorf("view without vteCompat was altered")
	}
}

// TestGateModelFollowsUnicodeMode checks that the gate tracks the renderer's
// width method from the mode 2027 report, like Model.Update.
func TestGateModelFollowsUnicodeMode(t *testing.T) {
	m := &gateModel{cwd: "/srv/demo"}
	model, _ := m.Update(tea.ModeReportMsg{Mode: ansi.ModeUnicodeCore, Value: ansi.ModeSet})
	if got, _ := gateModelFrom(t, model); !got.graphemeWidth {
		t.Errorf("graphemeWidth = false after mode 2027 set, want true")
	}
	model, _ = m.Update(tea.ModeReportMsg{Mode: ansi.ModeUnicodeCore, Value: ansi.ModeNotRecognized})
	if got, _ := gateModelFrom(t, model); got.graphemeWidth {
		t.Errorf("graphemeWidth = true after mode 2027 not recognized, want false")
	}
}

func TestBuildGateInventorySanitizes(t *testing.T) {
	// Windows forbids control characters in file names and cannot create the
	// hostile fixtures below (nor, without Developer Mode, the symlink), so
	// the attack this test models does not exist there. sanitizeGateName
	// itself is covered platform-independently by its own tests.
	if runtime.GOOS == "windows" {
		t.Skip("control-character file names cannot exist on Windows")
	}
	root := t.TempDir()
	late := filepath.Join(root, trust.ProjectLocalDirName)
	if err := os.Mkdir(late, 0o755); err != nil {
		t.Fatal(err)
	}

	longName := strings.Repeat("x", 200)
	evilName := "\x1b[31mred\x1b[0m\x07bell\x7f" + "\x1b]0;title\a"
	for _, name := range []string{"plugin-a", "hooks", longName, evilName} {
		if err := os.WriteFile(filepath.Join(late, name), []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Mkdir(filepath.Join(late, "sub dir"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(root, "elsewhere"), filepath.Join(late, "linked")); err != nil {
		t.Fatal(err)
	}

	inv := buildGateInventory(root)
	if len(inv) != 6 {
		t.Fatalf("inventory len = %d, want 6: %+v", len(inv), inv)
	}

	for _, e := range inv {
		for field, val := range map[string]string{"Name": e.Name, "Note": e.Note} {
			if strings.ContainsRune(val, 0x1b) {
				t.Errorf("%s contains raw ESC byte: %q", field, val)
			}
			if strings.ContainsRune(val, 0x07) || strings.ContainsRune(val, 0x7f) {
				t.Errorf("%s contains control character: %q", field, val)
			}
			for _, r := range val {
				if r < 0x20 || (r >= 0x7f && r <= 0x9f) {
					t.Errorf("%s contains control rune %U in %q", field, r, val)
				}
			}
		}
		if utf8.RuneCountInString(e.Name) > gateNameMaxRunes {
			t.Errorf("Name not truncated to %d runes: %q", gateNameMaxRunes, e.Name)
		}
	}

	// The ANSI/C0-laden name must have been defanged, not deleted.
	var sawSanitized bool
	for _, e := range inv {
		if strings.HasPrefix(e.Name, "red") && strings.Contains(e.Name, "?") {
			sawSanitized = true
		}
	}
	if !sawSanitized {
		t.Errorf("expected a sanitized 'red...' entry, got %+v", inv)
	}

	// Directory gets a slash, symlink gets a note.
	for _, e := range inv {
		if e.Name == "sub dir/" && e.Note != "(directory)" {
			t.Errorf("dir entry missing note: %+v", e)
		}
		if e.Name == "linked" && !strings.Contains(e.Note, "(symlink ->") {
			t.Errorf("symlink entry missing note: %+v", e)
		}
	}
}

func TestBuildGateInventoryCapsAt12(t *testing.T) {
	root := t.TempDir()
	late := filepath.Join(root, trust.ProjectLocalDirName)
	if err := os.Mkdir(late, 0o755); err != nil {
		t.Fatal(err)
	}
	for i := range 15 {
		if err := os.WriteFile(filepath.Join(late, string(rune('a'+i))+".md"), []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	inv := buildGateInventory(root)
	if len(inv) != gateInventoryMax+1 {
		t.Fatalf("inventory len = %d, want %d", len(inv), gateInventoryMax+1)
	}
	last := inv[len(inv)-1]
	if last.Name != "… and 3 more" {
		t.Errorf("last entry = %q, want %q", last.Name, "… and 3 more")
	}
}

func TestBuildGateInventoryMissingLate(t *testing.T) {
	root := t.TempDir()
	if inv := buildGateInventory(root); inv != nil {
		t.Fatalf("missing .late should yield nil, got %+v", inv)
	}
}

// gateNeedleCol returns the display column at which needle first appears in
// plain (ANSI-stripped) rendered output, failing the test if it is absent.
func gateNeedleCol(t *testing.T, plain, needle string) int {
	t.Helper()
	for _, line := range strings.Split(plain, "\n") {
		if i := strings.Index(line, needle); i >= 0 {
			return lipgloss.Width(line[:i])
		}
	}
	t.Fatalf("needle %q not found in rendered output:\n%s", needle, plain)
	return -1
}

// TestGateViewLateDirNameRegression guards the security-prompt content bug
// where the prose was built as "." + trust.ProjectLocalDirName and rendered
// "..late" instead of ".late". The gate must never misname the directory it
// is asking permission to load code from.
func TestGateViewLateDirNameRegression(t *testing.T) {
	m := &gateModel{
		cwd:       "/srv/late-demo",
		width:     100,
		height:    40,
		inventory: []gateInvEntry{{Name: "hooks/", Note: "(directory)"}},
	}
	plain := ansi.Strip(m.View())
	if !strings.Contains(plain, trust.ProjectLocalDirName) {
		t.Errorf("view does not mention %q:\n%s", trust.ProjectLocalDirName, plain)
	}
	if strings.Contains(plain, ".."+trust.ProjectLocalDirName) {
		t.Errorf("view renders %q (double-dot directory name) — regression of the '.'+ProjectLocalDirName bug:\n%s", ".."+trust.ProjectLocalDirName, plain)
	}
}

// TestSanitizeGateNameTruncationEllipsis covers defect 2: truncated names and
// notes must visibly end in "…" (within the grapheme cap), and short values
// must be untouched.
func TestSanitizeGateNameTruncationEllipsis(t *testing.T) {
	long := strings.Repeat("x", 200)
	got := sanitizeGateName(long)
	if !strings.HasSuffix(got, gateEllipsis) {
		t.Errorf("truncated name does not end in %q: %q", gateEllipsis, got)
	}
	if utf8.RuneCountInString(got) > gateNameMaxRunes {
		t.Errorf("truncated name = %d runes, want <= %d: %q", utf8.RuneCountInString(got), gateNameMaxRunes, got)
	}

	// Long symlink notes get the same treatment: the cut must be visible
	// rather than reading as a complete but different path.
	note := fmt.Sprintf("(symlink -> /tmp/%s)", strings.Repeat("T", 100))
	gotNote := sanitizeGateName(note)
	if !strings.HasSuffix(gotNote, gateEllipsis) {
		t.Errorf("truncated note does not end in %q: %q", gateEllipsis, gotNote)
	}
	if ansi.StringWidth(gotNote) > gateNameMaxRunes {
		t.Errorf("truncated note width = %d, want <= %d: %q", ansi.StringWidth(gotNote), gateNameMaxRunes, gotNote)
	}

	// Values at or under the cap are unmodified (no spurious ellipsis).
	if short := sanitizeGateName("plugin-a"); short != "plugin-a" {
		t.Errorf("short name = %q, want %q", short, "plugin-a")
	}
}

// TestGateViewTruncatesBodyWithEllipsis covers defect 3: an overlong
// inventory row must be cut with a trailing "…" (the same policy as the
// option rows), never chopped flush against the border.
func TestGateViewTruncatesBodyWithEllipsis(t *testing.T) {
	long := strings.Repeat("y", 200)
	note := "(symlink -> " + strings.Repeat("z", 200) + ")"
	m := &gateModel{
		cwd:    "/srv/demo",
		width:  80,
		height: 60,
		inventory: []gateInvEntry{
			{Name: sanitizeGateName(long), Note: sanitizeGateName(note)},
		},
	}
	plain := ansi.Strip(m.View())
	var sawInvRow bool
	for i, line := range strings.Split(plain, "\n") {
		if w := ansi.StringWidth(line); w > 80 {
			t.Errorf("line %d wide (%d > 80): %q", i, w, line)
		}
		if strings.Contains(line, strings.Repeat("y", 10)) {
			sawInvRow = true
			// Strip the right border and trailing space, then the row content
			// itself must end in the ellipsis (a markerless chop would end in
			// a literal character of the path instead).
			trimmed := strings.TrimRight(line, " ")
			trimmed = strings.TrimSuffix(trimmed, "│")
			trimmed = strings.TrimRight(trimmed, " ")
			if !strings.HasSuffix(trimmed, gateEllipsis) {
				t.Errorf("long inventory row does not end in %q: %q", gateEllipsis, trimmed)
			}
		}
	}
	if !sawInvRow {
		t.Fatalf("truncated inventory row not found in:\n%s", plain)
	}
}

// TestGateViewBodyIndentConsistent covers defect 4: header, cwd, inventory,
// options and the footer hint must all share the same 2-cell body indent.
func TestGateViewBodyIndentConsistent(t *testing.T) {
	m := &gateModel{
		cwd:       "/srv/late-demo",
		width:     100,
		height:    40,
		selected:  1,
		inventory: []gateInvEntry{{Name: "hooks/", Note: "(directory)"}},
	}
	plain := ansi.Strip(m.View())
	needles := []string{
		"/srv/late-demo",       // cwd
		"hooks/",               // inventory row
		"This folder contains", // intro paragraph
		"Safe mode",            // option (not selected at selected=1)
		"❯ Load and trust",     // selected option (marker is inline with the row)
		"Quit",                 // option
		"Loading this folder",  // warning paragraph (first wrapped line)
		"↑↓ move",              // footer hint start
	}
	want := -1
	for _, needle := range needles {
		col := gateNeedleCol(t, plain, needle)
		if want < 0 {
			want = col
			continue
		}
		if col != want {
			t.Errorf("body row %q starts at column %d, want %d (same 2-cell indent as the rest):\n%s", needle, col, want, plain)
		}
	}
}

// TestGateViewShortTerminalFits covers defect 5: on short terminals the view
// must not panic, must never emit more lines than the terminal has rows, and
// must keep the options (and the default selection marker) visible.
func TestGateViewShortTerminalFits(t *testing.T) {
	sizes := []struct{ w, h int }{
		{60, 18},
		{80, 12},
		{40, 10},
		{30, 9},
		{24, 8},
	}
	for _, s := range sizes {
		m := &gateModel{
			cwd:    "/srv/late-demo",
			width:  s.w,
			height: s.h,
			inventory: []gateInvEntry{
				{Name: "hooks/", Note: "(directory)"},
				{Name: "plugin-a"},
			},
		}
		out := m.View() // must not panic
		plain := ansi.Strip(out)
		lines := strings.Split(plain, "\n")
		if len(lines) > s.h {
			t.Errorf("size %dx%d: rendered %d lines, want <= %d:\n%s", s.w, s.h, len(lines), s.h, plain)
		}
		for _, label := range []string{"Safe mode", "Load and trust", "Quit"} {
			if !strings.Contains(plain, label) {
				t.Errorf("size %dx%d: view missing option %q:\n%s", s.w, s.h, label, plain)
			}
		}
		if !strings.Contains(plain, "❯") {
			t.Errorf("size %dx%d: view missing default selection marker:\n%s", s.w, s.h, plain)
		}
	}
}
