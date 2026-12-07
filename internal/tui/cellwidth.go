package tui

import (
	"strings"
	"unicode/utf8"

	"github.com/charmbracelet/x/ansi"
	"github.com/rivo/uniseg"
)

// Why this file exists
//
// lipgloss (and therefore all of Late's layout: wrapping, padding, borders,
// right-aligned stamps) always measures text by grapheme cluster: "☀️",
// "👍🏽" and "👨‍👩‍👧‍👦" are each 2 cells. bubbletea's renderer only measures that
// way when the terminal confirms Unicode mode 2027; otherwise it stays in
// wcwidth mode and adds up the code points: 1, 4 and 8 cells. Terminals
// without mode 2027 (all VTE terminals: Ptyxis, GNOME Terminal, Tilix) draw
// exactly what the wcwidth renderer expects. When layout and renderer
// disagree, rows come out short (unpainted gaps) or too long (the terminal
// wraps them and stale fragments pile up, as in issue #162).
//
// The fix keeps layout and renderer in agreement:
//   - narrowClusters rewrites every emoji cluster whose two measurements
//     differ into text both agree on, before layout, while the renderer is in
//     wcwidth mode.
//   - The final screen pass measures, pads and clips every row with the
//     renderer's own method (cellWidth), so no row can wrap or come up short
//     even if something slipped through.

// cellWidth is the width method the renderer uses: grapheme clusters once
// the terminal has confirmed mode 2027, wcwidth otherwise (bubbletea's
// default).
type cellWidth struct{ grapheme bool }

func (c cellWidth) of(s string) int {
	if c.grapheme {
		return ansi.StringWidth(s)
	}
	return ansi.StringWidthWc(s)
}

func (c cellWidth) truncate(s string, n int) string {
	if c.grapheme {
		return ansi.Truncate(s, n, "")
	}
	return ansi.TruncateWc(s, n, "")
}

// cellWidth reports the renderer's current width method.
func (m *Model) cellWidth() cellWidth { return cellWidth{grapheme: m.graphemeWidth} }

// narrowText reports whether text has to go through narrowClusters before
// layout: always, unless the renderer measures by grapheme cluster like
// lipgloss does.
func (m *Model) narrowText() bool { return !m.graphemeWidth }

// emojiDecoration reports the code points that only decorate or join emoji:
// the emoji presentation selector, the zero-width joiner, the keycap mark
// and the five skin-tone modifiers.
func emojiDecoration(r rune) bool {
	return r == 0xFE0F || r == 0x200D || r == 0x20E3 || (r >= 0x1F3FB && r <= 0x1F3FF)
}

// pictographic reports runes in the emoji and symbol blocks.
func pictographic(r rune) bool {
	return r >= 0x1F000 || (r >= 0x2190 && r <= 0x2BFF) || (r >= 0x3030 && r <= 0x303D) ||
		r == 0x3297 || r == 0x3299 || r == 0x00A9 || r == 0x00AE || r == 0x2122 || r == 0x2139 ||
		r == 0x203C || r == 0x2049
}

// narrowClusters returns s rewritten so that grapheme counting (lipgloss),
// wcwidth counting (bubbletea's default renderer) and terminals without
// mode 2027 (VTE) all agree on its width:
//
//	☀️  (sun + U+FE0F)    -> ☀        1 cell   (VTE draws it 1 wide)
//	👍🏽 (thumbs up + tone) -> 👍       2 cells  (VTE draws 👍 + a tone box, 4)
//	👨‍👩‍👧‍👦 (joined family)   -> 👨👩👧👦  8 cells  (VTE draws the four people, 8)
//	1️⃣  (keycap)         -> 1        1 cell
//
// Any emoji cluster carrying one of those decorations is split, because
// wcwidth counting measures it as its first part only while VTE draws every
// part. An emoji cluster whose two widths still differ becomes U+FFFD. Text
// in other scripts is never touched (Indic scripts use the joiner too).
// ANSI escape sequences pass through unchanged.
func narrowClusters(s string) string {
	if !hasNonASCII(s) {
		return s
	}
	var b strings.Builder
	b.Grow(len(s))
	for len(s) > 0 {
		if s[0] == ansi.ESC {
			n := escapeLen(s)
			b.WriteString(s[:n])
			s = s[n:]
			continue
		}
		end := strings.IndexByte(s, ansi.ESC)
		if end < 0 {
			end = len(s)
		}
		narrowPlain(&b, s[:end])
		s = s[end:]
	}
	return b.String()
}

func hasNonASCII(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] >= utf8.RuneSelf {
			return true
		}
	}
	return false
}

// narrowPlain writes text without escape sequences to b, cluster by cluster.
func narrowPlain(b *strings.Builder, s string) {
	state := -1
	for len(s) > 0 {
		var cluster string
		cluster, s, _, state = uniseg.FirstGraphemeClusterInString(s, state)
		if len(cluster) == 1 {
			b.WriteString(cluster)
			continue
		}
		emoji, decorated := false, false
		for _, r := range cluster {
			if pictographic(r) {
				emoji = true
			}
			if emojiDecoration(r) && r != 0x200D {
				emoji, decorated = true, true
			}
			if r == 0x200D {
				decorated = true
			}
		}
		if emoji && (decorated || ansi.StringWidth(cluster) != ansi.StringWidthWc(cluster)) {
			b.WriteString(splitEmoji(cluster))
			continue
		}
		b.WriteString(cluster)
	}
}

// splitEmoji drops the decorations from an emoji cluster and checks what is
// left, part by part: parts both methods agree on stay, a flag both disagree
// on becomes its two letters (as VTE draws it), anything else U+FFFD.
func splitEmoji(cluster string) string {
	var stripped strings.Builder
	for _, r := range cluster {
		if !emojiDecoration(r) {
			stripped.WriteRune(r)
		}
	}
	var out strings.Builder
	rest, state := stripped.String(), -1
	for len(rest) > 0 {
		var c string
		c, rest, _, state = uniseg.FirstGraphemeClusterInString(rest, state)
		switch {
		case ansi.StringWidth(c) == ansi.StringWidthWc(c):
			out.WriteString(c)
		case isFlag(c):
			for _, r := range c {
				out.WriteRune('A' + (r - 0x1F1E6))
			}
		default:
			out.WriteRune(utf8.RuneError)
		}
	}
	return out.String()
}

func isFlag(c string) bool {
	n := 0
	for _, r := range c {
		if r < 0x1F1E6 || r > 0x1F1FF {
			return false
		}
		n++
	}
	return n == 2
}

// escapeLen returns the length of the escape sequence at the start of s
// (s[0] == ESC): CSI (ESC [ ... final byte), OSC/DCS/SOS/PM/APC (terminated
// by BEL or ESC \), or a two-byte sequence.
func escapeLen(s string) int {
	if len(s) < 2 {
		return len(s)
	}
	switch s[1] {
	case '[':
		for i := 2; i < len(s); i++ {
			if s[i] >= 0x40 && s[i] <= 0x7E {
				return i + 1
			}
		}
		return len(s)
	case ']', 'P', 'X', '^', '_':
		for i := 2; i < len(s); i++ {
			if s[i] == 0x07 {
				return i + 1
			}
			if s[i] == ansi.ESC && i+1 < len(s) && s[i+1] == '\\' {
				return i + 2
			}
		}
		return len(s)
	}
	return 2
}

// narrowEntry returns a copy of e whose displayed text went through
// narrowClusters.
func narrowEntry(e transcriptEntry) transcriptEntry {
	e.content = narrowClusters(e.content)
	e.reasoning = narrowClusters(e.reasoning)
	e.raw = narrowClusters(e.raw)
	if len(e.labels) > 0 {
		labels := make([]transcriptLabel, len(e.labels))
		for i, l := range e.labels {
			l.rendered = narrowClusters(l.rendered)
			labels[i] = l
		}
		e.labels = labels
	}
	return e
}
