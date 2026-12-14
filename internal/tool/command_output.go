package tool

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"hash"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"unicode/utf8"
)

const (
	binaryOutputText = "(binary output detected)"
	// truncatedMarker stands where the middle of a large output was cut. The TUI
	// looks for it too (internal/tui/toolresult.go).
	truncatedMarker = "... (output truncated)"

	// A large output keeps its start and, with the larger share, its end, where
	// builds and tests print their verdict. Together with the marker and the
	// note, both stay within maxBashOutputChars and maxBashOutputLines.
	outputHeadChars = maxBashOutputChars / 4
	outputTailChars = maxBashOutputChars - outputHeadChars - outputNoteChars
	outputNoteChars = 1024
	outputHeadLines = maxBashOutputLines / 4
	outputTailLines = maxBashOutputLines - outputHeadLines - outputNoteLines
	outputNoteLines = 4
)

var (
	// maxSavedOutputBytes bounds the temp file that holds a large output.
	maxSavedOutputBytes int64 = 64 << 20
	// maxOutputDirBytes bounds all of them together, because the temp directory
	// is often in memory. It must be larger than maxSavedOutputBytes.
	maxOutputDirBytes int64 = 256 << 20
)

// outputCapture collects command output in bounded memory. Output beyond the
// limits is written in full to a temp file, and text then returns its start and
// end with a note that says where the rest is.
type outputCapture struct {
	head     []byte // the first maxBashOutputChars bytes
	tail     []byte // at least the last maxBashOutputChars bytes
	total    int64
	newlines int64

	truncated bool // the output exceeds the limits
	file      *os.File
	hash      hash.Hash
	path      string // temp file with the output, "" when there is none
	saved     int64  // bytes written to path
	partial   bool   // path does not hold the whole output

	// compressedFrom is the file with the original output when this one holds a
	// compressed version of it. Nothing is saved then.
	compressed     bool
	compressedFrom string
}

// Write never fails: an error would end the copy and block the command.
func (c *outputCapture) Write(p []byte) (int, error) {
	newlines := int64(bytes.Count(p, []byte{'\n'}))
	if !c.truncated && (c.total+int64(len(p)) > maxBashOutputChars || c.newlines+newlines > maxBashOutputLines) {
		c.truncated = true
		c.openFile()
		// Up to here, head holds everything there was.
		c.save(c.head)
	}
	if c.truncated {
		c.save(p)
	}
	c.total += int64(len(p))
	c.newlines += newlines

	if room := maxBashOutputChars - len(c.head); room > 0 {
		c.head = append(c.head, p[:min(room, len(p))]...)
	}
	c.tail = append(c.tail, p...)
	if len(c.tail) > 2*maxBashOutputChars {
		c.tail = append(c.tail[:0], c.tail[len(c.tail)-maxBashOutputChars:]...)
	}
	return len(p), nil
}

func (c *outputCapture) openFile() {
	if c.compressed {
		return
	}
	file, err := newOutputFile()
	if err != nil {
		return
	}
	c.file, c.path, c.hash = file, file.Name(), sha256.New()
}

func (c *outputCapture) save(p []byte) {
	if c.file == nil {
		return
	}
	if room := maxSavedOutputBytes - c.saved; int64(len(p)) > room {
		p = p[:room]
		c.partial = true
	}
	n, err := c.file.Write(p)
	c.saved += int64(n)
	c.hash.Write(p[:n])
	if err != nil {
		c.partial = true
		c.close()
	}
}

// close finishes the temp file. It is named after its content so that repeating
// a command with the same output gives the same result text: the loop detector
// takes any difference for progress.
func (c *outputCapture) close() {
	if c.file == nil {
		return
	}
	c.file.Close()
	c.file = nil
	name := "output-" + hex.EncodeToString(c.hash.Sum(nil)[:8]) + ".txt"
	c.path = keepOutputFile(c.path, name, c.saved)
}

func (c *outputCapture) binary() bool { return IsBinary(c.head) }

// full returns the whole output, reading it back from the temp file if needed.
func (c *outputCapture) full() ([]byte, error) {
	if !c.truncated {
		return c.head, nil
	}
	if c.path == "" || c.partial {
		return nil, fmt.Errorf("the output was not saved in full")
	}
	return os.ReadFile(c.path)
}

// text is the output as the model gets it.
func (c *outputCapture) text() string {
	if c.binary() {
		return binaryOutputText
	}
	if !c.truncated {
		return string(c.head)
	}
	head := firstPart(c.head, outputHeadChars, outputHeadLines)
	tail := lastPart(c.tail, outputTailChars, outputTailLines)

	var sb bytes.Buffer
	sb.Write(head)
	if len(head) > 0 && head[len(head)-1] != '\n' {
		sb.WriteByte('\n')
	}
	sb.WriteString(truncatedMarker + "\n" + c.note(head, tail) + "\n")
	sb.Write(tail)
	return sb.String()
}

// note is the single line that follows truncatedMarker.
func (c *outputCapture) note(head, tail []byte) string {
	const readHint = " - use read_file with start_line and end_line to see more."

	total := lineCount(c.newlines, c.tail)
	note := fmt.Sprintf("[The output was too large (%s, %d lines), so only its start and end are shown.", formatBytes(c.total), total)

	if c.compressed {
		if c.compressedFrom != "" {
			note += " The original output is in " + c.compressedFrom + readHint
		}
		return note + "]"
	}

	first := int64(bytes.Count(head, []byte{'\n'})) + 1
	last := total - lineCount(int64(bytes.Count(tail, []byte{'\n'})), tail)
	if first <= last {
		note += fmt.Sprintf(" Lines %d-%d were cut.", first, last)
	}
	switch {
	case c.saved == 0:
		note += " The rest could not be saved."
	case c.partial:
		note += fmt.Sprintf(" The first %s are in %s", formatBytes(c.saved), c.path) + readHint
	default:
		note += " The full output is in " + c.path + readHint
	}
	return note + "]"
}

// limitOutput applies the output limits to text that was compressed from a
// command's output. original is the file with the uncompressed output, if any.
func limitOutput(output []byte, original string) string {
	c := &outputCapture{compressed: true, compressedFrom: original}
	_, _ = c.Write(output)
	return c.text()
}

// lineCount is the number of lines in text that has the given newline count.
func lineCount(newlines int64, text []byte) int64 {
	if n := len(text); n > 0 && text[n-1] != '\n' {
		return newlines + 1
	}
	return newlines
}

// firstPart returns the start of b within both limits. It ends at a line break
// where that costs little, and never inside a character.
func firstPart(b []byte, maxBytes, maxLines int) []byte {
	b = b[:min(len(b), maxBytes)]
	for i, lines := 0, 0; i < len(b); i++ {
		if b[i] == '\n' {
			if lines++; lines == maxLines {
				return b[:i+1]
			}
		}
	}
	if i := bytes.LastIndexByte(b, '\n'); i >= 0 && i >= len(b)/2 {
		return b[:i+1]
	}
	for i := 1; i < utf8.UTFMax && i <= len(b); i++ {
		if utf8.RuneStart(b[len(b)-i]) {
			if !utf8.FullRune(b[len(b)-i:]) {
				return b[:len(b)-i]
			}
			break
		}
	}
	return b
}

// lastPart returns the end of b within both limits. It starts at a line break
// where that costs little, and never inside a character.
func lastPart(b []byte, maxBytes, maxLines int) []byte {
	cut := len(b) > maxBytes
	if cut {
		b = b[len(b)-maxBytes:]
	}
	// The newline that ends the last line does not start another one.
	for i, lines := len(b)-2, 0; i >= 0; i-- {
		if b[i] == '\n' {
			if lines++; lines == maxLines {
				return b[i+1:]
			}
		}
	}
	if !cut {
		return b
	}
	if i := bytes.IndexByte(b, '\n'); i >= 0 && i < len(b)/2 {
		return b[i+1:]
	}
	for i := 1; i < utf8.UTFMax && len(b) > 0 && !utf8.RuneStart(b[0]); i++ {
		b = b[1:]
	}
	return b
}

func formatBytes(n int64) string {
	if n < 1<<20 {
		return fmt.Sprintf("%.1f KB", float64(n)/(1<<10))
	}
	return fmt.Sprintf("%.1f MB", float64(n)/(1<<20))
}

// outputDir is this process's private directory for large outputs. It is
// created on first use and removed by CleanupCommands.
var outputDir struct {
	sync.Mutex
	path  string
	files []savedOutput // finished files, oldest first
}

type savedOutput struct {
	path string
	size int64
}

func newOutputFile() (*os.File, error) {
	outputDir.Lock()
	defer outputDir.Unlock()

	const pattern = "output-*.tmp"
	if outputDir.path != "" {
		if file, err := os.CreateTemp(outputDir.path, pattern); err == nil {
			return file, nil
		}
		// A temp cleaner may have removed the directory: start a new one.
	}
	dir, err := os.MkdirTemp("", "late-output-")
	if err != nil {
		return nil, err
	}
	outputDir.path = dir
	return os.CreateTemp(dir, pattern)
}

// keepOutputFile gives a finished file its final name and returns its path. It
// then deletes the oldest files until the rest fit into maxOutputDirBytes.
func keepOutputFile(path, name string, size int64) string {
	outputDir.Lock()
	defer outputDir.Unlock()

	if final := filepath.Join(filepath.Dir(path), name); os.Rename(path, final) == nil {
		path = final
	}
	// The same output again replaces its earlier file and counts as new.
	files := slices.DeleteFunc(outputDir.files, func(f savedOutput) bool { return f.path == path })
	files = append(files, savedOutput{path, size})

	var total int64
	for _, f := range files {
		total += f.size
	}
	for total > maxOutputDirBytes && len(files) > 1 {
		_ = os.Remove(files[0].path)
		total -= files[0].size
		files = files[1:]
	}
	outputDir.files = files
	return path
}

func removeOutputDir() {
	outputDir.Lock()
	defer outputDir.Unlock()
	if outputDir.path != "" {
		_ = os.RemoveAll(outputDir.path)
		outputDir.path = ""
		outputDir.files = nil
	}
}
