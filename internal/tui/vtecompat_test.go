package tui

import (
	"strings"
	"testing"

	"charm.land/lipgloss/v2"
)

func TestClipLinesCutsOverlongLines(t *testing.T) {
	styled := lipgloss.NewStyle().Foreground(primaryColor).Render(strings.Repeat("•", 12))
	out := clipLines(styled+"\nshort", 10, cellWidth{})
	lines := strings.Split(out, "\n")
	if w := lipgloss.Width(lines[0]); w != 10 {
		t.Fatalf("clipped width = %d, want 10", w)
	}
	if !strings.HasSuffix(lines[0], "\x1b[m") {
		t.Fatalf("clipped line leaves its style open: %q", lines[0])
	}
	if lines[1] != "short" {
		t.Fatalf("short line changed: %q", lines[1])
	}
}

func TestSanitizeVTEClipsOverlongLines(t *testing.T) {
	out := sanitizeVTE(strings.Repeat("x", 30)+"\nok", 20, cellWidth{})
	for i, line := range strings.Split(out, "\n") {
		if w := lipgloss.Width(line); w != 20 {
			t.Fatalf("line %d width = %d, want 20", i, w)
		}
	}
}

func TestVTECompatOffSkipsSanitize(t *testing.T) {
	m, _ := newViewportBenchmarkModel(benchmarkHistory(4))
	on := m.buildScreen().Content
	m.VTECompat = false
	screen := m.buildScreen().Content
	// On re-asserts the background after every reset and at each line
	// start; off must add none of that on top of the rendered content.
	if got, want := strings.Count(screen, appBgAnsi), strings.Count(on, appBgAnsi); got >= want {
		t.Fatalf("off has %d background re-assertions, on has %d; want fewer", got, want)
	}
	for i, line := range strings.Split(screen, "\n") {
		if w := lipgloss.Width(line); w > m.Width {
			t.Fatalf("line %d is %d wide, screen is %d", i, w, m.Width)
		}
	}
}
