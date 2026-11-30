package tui

import (
	"strings"
	"testing"

	"late/internal/client"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"
	"github.com/rivo/uniseg"
)

// emojiZoo mixes every kind of cluster that grapheme and wcwidth counting can
// disagree on: presentation selectors, skin tones, joined sequences, keycaps,
// flags, tag flags, and recent emoji.
const emojiZoo = "🌊🧭📜🗺️🌙⭐🏔️🕯️☀️☁️⛈️🌧️🌬️☂️☃️✏️⚙️⚖️🛡️🗝️🕰️⌨️🖥️ " +
	"👍🏻👍🏽👍🏿👋🏽✌🏾🫶🏿👨‍👩‍👧‍👦👩‍❤️‍👨🧑‍🍳👩‍🚀🏳️‍🌈🏳️‍⚧️🏴‍☠️🐻‍❄️🐈‍⬛🐦‍🔥❤️‍🔥😶‍🌫️🏃‍♀️‍➡️ " +
	"🇩🇪🇯🇵🇺🇸🏴󠁧󠁢󠁳󠁣󠁴󠁿1️⃣#️⃣*️⃣🔟©️®️™️〰️‼️⁉️ℹ️🅰️🈂️㊗️ " +
	"🪬🪩🪭🫎🫏🫨🩷🛜🪇🫆🫜🫟🪉🪏🫩🫠🥹🫥"

func TestNarrowClustersExamples(t *testing.T) {
	tests := []struct{ in, want string }{
		{"plain ascii", "plain ascii"},
		{"☀️", "☀"},
		{"👍🏽", "👍"},
		{"👨‍👩‍👧‍👦", "👨👩👧👦"},
		{"1️⃣", "1"},
		{"🌊⚡", "🌊⚡"},
		{"\x1b[1;38;2;1;2;3m☀️\x1b[m x", "\x1b[1;38;2;1;2;3m☀\x1b[m x"},
		{"\x1b]8;;https://x.y/☀️\x07link\x1b]8;;\x07", "\x1b]8;;https://x.y/☀️\x07link\x1b]8;;\x07"},
		// Other scripts are never rewritten.
		{"क्षि 한국어 ñ é ü", "क्षि 한국어 ñ é ü"},
		// Devanagari uses the zero-width joiner too; it must survive.
		{"क्\u200dष", "क्\u200dष"},
	}
	for _, tt := range tests {
		if got := narrowClusters(tt.in); got != tt.want {
			t.Errorf("narrowClusters(%q) = %q, want %q", tt.in, got, tt.want)
		}
	}
}

// After narrowing, grapheme and wcwidth counting must agree on every single
// cluster, which is what keeps lipgloss and the renderer in step.
func TestNarrowClustersMakesBothWidthsAgree(t *testing.T) {
	out := narrowClusters(emojiZoo)
	state := -1
	for rest := out; len(rest) > 0; {
		var c string
		c, rest, _, state = uniseg.FirstGraphemeClusterInString(rest, state)
		if g, w := ansi.StringWidth(c), ansi.StringWidthWc(c); g != w {
			t.Errorf("cluster %q (%U): grapheme %d, wcwidth %d", c, []rune(c), g, w)
		}
	}
	if ansi.StringWidth(out) != ansi.StringWidthWc(out) {
		t.Fatalf("whole string still disagrees: %d vs %d", ansi.StringWidth(out), ansi.StringWidthWc(out))
	}
	// VTE draws every part of a joined or decorated emoji separately, so in
	// wcwidth mode none of the decorations may survive.
	for _, r := range out {
		if emojiDecoration(r) {
			t.Fatalf("decoration %U survived in %q", r, out)
		}
	}
	if again := narrowClusters(out); again != out {
		t.Fatalf("not idempotent:\n%q\n%q", out, again)
	}
}

func emojiModel(t *testing.T) *Model {
	t.Helper()
	m, _ := newViewportBenchmarkModel([]client.ChatMessage{
		{Role: "user", Content: client.TextContent("print emojis 👍🏽 " + emojiZoo)},
		{Role: "assistant", Content: client.TextContent(emojiZoo + "\n\n| a | b |\n|---|---|\n| 👨‍👩‍👧‍👦 | ☀️ |\n\nend")},
	})
	m.SetSize(100, 40)
	renderTestTranscript(m)
	return m
}

// Every screen row must be exactly as wide as the screen, measured the way
// the renderer measures it: no short rows (gaps) and no long rows (wrapping).
func assertRowsFillScreen(t *testing.T, m *Model) {
	t.Helper()
	cw := m.cellWidth()
	for i, row := range strings.Split(m.buildScreen().Content, "\n") {
		if w := cw.of(row); w != m.Width {
			t.Fatalf("row %d is %d cells, screen is %d (grapheme=%v): %q", i, w, m.Width, cw.grapheme, ansi.Strip(row))
		}
	}
}

func TestEmojiScreenFitsInWcwidthMode(t *testing.T) {
	m := emojiModel(t)
	if m.cellWidth().grapheme {
		t.Fatal("renderer default must be wcwidth until the terminal reports mode 2027")
	}
	assertRowsFillScreen(t, m)
}

func TestEmojiScreenFitsInGraphemeMode(t *testing.T) {
	m := emojiModel(t)
	updated, _ := m.Update(tea.ModeReportMsg{Mode: ansi.ModeUnicodeCore, Value: ansi.ModeSet})
	*m = updated.(Model)
	if !m.cellWidth().grapheme {
		t.Fatal("mode 2027 report did not switch to grapheme widths")
	}
	renderTestTranscript(m)
	if !strings.Contains(strings.Join(m.GetAgentState(m.Focused.ID()).Transcript.rows, "\n"), "👨‍👩‍👧‍👦") {
		t.Fatal("grapheme-mode transcript still narrows emoji")
	}
	assertRowsFillScreen(t, m)
}

func TestModeReportNotRecognizedKeepsWcwidth(t *testing.T) {
	m := emojiModel(t)
	updated, _ := m.Update(tea.ModeReportMsg{Mode: ansi.ModeUnicodeCore, Value: ansi.ModeNotRecognized})
	*m = updated.(Model)
	if m.cellWidth().grapheme {
		t.Fatal("an unsupported mode 2027 must keep wcwidth, like bubbletea does")
	}
}

func TestCopyKeepsOriginalEmoji(t *testing.T) {
	m := emojiModel(t)
	s := m.GetAgentState(m.Focused.ID())
	if strings.Contains(strings.Join(s.Transcript.rows, "\n"), "👍🏽") {
		t.Fatal("wcwidth-mode transcript shows an un-narrowed skin tone")
	}
	for _, b := range s.RenderBlocks {
		if b.MessageIndex == 0 && !strings.Contains(b.Content, "👍🏽") {
			t.Fatalf("copyable content lost the original emoji: %q", b.Content)
		}
	}
}

// The message card is drawn over the screen after the screen-wide pass, so
// its preview must be narrowed by itself, or its row comes out short in VTE
// and drags the card border and the rest of the row left.
func TestMessageMenuPreviewIsNarrowed(t *testing.T) {
	m := emojiModel(t)
	s := m.GetAgentState(m.Focused.ID())
	var row int
	for i, r := range s.Transcript.rows {
		if strings.Contains(ansi.Strip(r), "🌊") && i >= s.Transcript.offset {
			row = i - s.Transcript.offset
			break
		}
	}
	doubleClick(m, 10, row)
	if m.MessageMenu == nil {
		t.Fatal("menu did not open")
	}
	box := m.MessageMenu.layout(m.Width, m.Height).box
	for _, r := range box {
		if emojiDecoration(r) {
			t.Fatalf("card preview kept %U, its row would be measured wrong", r)
		}
	}
	assertRowsFillScreen(t, m)
}
