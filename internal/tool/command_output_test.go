package tool

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"unicode/utf8"
)

// capture feeds output through an outputCapture in chunks, as a pipe would.
func capture(output string) *outputCapture {
	c := &outputCapture{}
	for len(output) > 0 {
		n := min(len(output), 1000)
		_, _ = c.Write([]byte(output[:n]))
		output = output[n:]
	}
	c.close()
	return c
}

func numberedLines(n int) string {
	var sb strings.Builder
	for i := 1; i <= n; i++ {
		fmt.Fprintf(&sb, "line %d\n", i)
	}
	return sb.String()
}

func requireWithinLimits(t *testing.T, text string) {
	t.Helper()
	if len(text) > maxBashOutputChars {
		t.Errorf("text has %d bytes, limit is %d", len(text), maxBashOutputChars)
	}
	if lines := strings.Count(text, "\n"); lines > maxBashOutputLines {
		t.Errorf("text has %d lines, limit is %d", lines, maxBashOutputLines)
	}
}

func TestOutputCapture_SmallOutputIsUnchanged(t *testing.T) {
	for _, output := range []string{"", "hello world\n", numberedLines(maxBashOutputLines)} {
		c := capture(output)
		if got := c.text(); got != output {
			t.Errorf("got %d bytes, want the %d bytes unchanged", len(got), len(output))
		}
		if c.path != "" {
			t.Errorf("small output was saved to %s", c.path)
		}
	}
}

func TestOutputCapture_LargeOutputKeepsBothEndsAndAFile(t *testing.T) {
	t.Cleanup(removeOutputDir)
	output := numberedLines(50000)
	c := capture(output)
	text := c.text()
	requireWithinLimits(t, text)

	if !strings.HasPrefix(text, "line 1\n") || !strings.HasSuffix(text, "\nline 50000\n") {
		t.Error("the start or the end of the output is missing")
	}
	for _, want := range []string{truncatedMarker, c.path, "50000 lines", "read_file"} {
		if !strings.Contains(text, want) {
			t.Errorf("text does not mention %q", want)
		}
	}

	// The cut lines named in the note are exactly those missing from the text.
	head, rest, _ := strings.Cut(text, truncatedMarker+"\n")
	note, tail, _ := strings.Cut(rest, "\n")
	first := strings.Count(head, "\n") + 1
	last := 50000 - strings.Count(tail, "\n")
	if want := fmt.Sprintf("Lines %d-%d were cut.", first, last); !strings.Contains(note, want) {
		t.Errorf("note %q does not contain %q", note, want)
	}
	if want := fmt.Sprintf("line %d\n", last+1); !strings.HasPrefix(tail, want) {
		t.Errorf("the end does not start with %q", want)
	}

	saved, err := os.ReadFile(c.path)
	if err != nil {
		t.Fatal(err)
	}
	if string(saved) != output {
		t.Errorf("saved %d bytes, want the full output of %d", len(saved), len(output))
	}
	if dir, err := os.Stat(filepath.Dir(c.path)); err != nil || dir.Mode().Perm()&0o077 != 0 && os.PathSeparator == '/' {
		t.Errorf("the output directory is not private: %v %v", dir, err)
	}
}

func TestOutputCapture_SameOutputGivesSameText(t *testing.T) {
	t.Cleanup(removeOutputDir)
	output := numberedLines(5000)
	if capture(output).text() != capture(output).text() {
		t.Error("the loop detector would take a repeated command for progress")
	}
}

func TestOutputCapture_NeverSplitsCharacters(t *testing.T) {
	t.Cleanup(removeOutputDir)
	for shift := range 4 {
		text := capture(strings.Repeat("x", shift) + strings.Repeat("🙂", maxBashOutputChars)).text()
		requireWithinLimits(t, text)
		if !utf8.ValidString(text) {
			t.Errorf("shift %d: a character was split", shift)
		}
	}
}

func TestOutputCapture_SavedFileIsBounded(t *testing.T) {
	t.Cleanup(removeOutputDir)
	old := maxSavedOutputBytes
	maxSavedOutputBytes = 40000
	t.Cleanup(func() { maxSavedOutputBytes = old })

	c := capture(numberedLines(50000))
	info, err := os.Stat(c.path)
	if err != nil {
		t.Fatal(err)
	}
	if info.Size() != maxSavedOutputBytes {
		t.Errorf("saved %d bytes, want %d", info.Size(), maxSavedOutputBytes)
	}
	if text := c.text(); !strings.Contains(text, "The first 39.1 KB are in") || !strings.HasSuffix(text, "\nline 50000\n") {
		t.Error("the note does not say the file is incomplete, or the end is missing")
	}
	if _, err := c.full(); err == nil {
		t.Error("full() must not pass off an incomplete file as the whole output")
	}
}

func TestOutputCapture_OldestFilesAreDeletedFirst(t *testing.T) {
	removeOutputDir()
	t.Cleanup(removeOutputDir)
	old := maxOutputDirBytes
	maxOutputDirBytes = 100000
	t.Cleanup(func() { maxOutputDirBytes = old })

	// 40,000 bytes each, so only two fit.
	save := func(char string) string { return capture(strings.Repeat(char, 40000)).path }
	requireFiles := func(want map[string]bool) {
		t.Helper()
		for path, exists := range want {
			if _, err := os.Stat(path); (err == nil) != exists {
				t.Errorf("%s: exists = %v, want %v", path, err == nil, exists)
			}
		}
	}

	a, b := save("a"), save("b")
	requireFiles(map[string]bool{a: true, b: true})
	if again := save("a"); again != a {
		t.Fatalf("the same output was saved as %s and %s", a, again)
	}
	// b is now the oldest.
	c := save("c")
	requireFiles(map[string]bool{a: true, b: false, c: true})
}

func TestOutputCapture_Binary(t *testing.T) {
	if got := capture("\x7fEL\x00\x01").text(); got != binaryOutputText {
		t.Errorf("got %q, want %q", got, binaryOutputText)
	}
}

func TestLimitOutput_PointsToTheOriginal(t *testing.T) {
	if got := limitOutput([]byte("short"), "/tmp/original.txt"); got != "short" {
		t.Errorf("got %q, want it unchanged", got)
	}
	text := limitOutput([]byte(numberedLines(5000)), "/tmp/original.txt")
	requireWithinLimits(t, text)
	if !strings.Contains(text, "The original output is in /tmp/original.txt") {
		t.Error("the note does not point to the original output")
	}
}
