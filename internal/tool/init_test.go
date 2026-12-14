package tool

import (
	"os"
	"testing"
)

func init() {
	// Disable sqz globally for tests to prevent it from interfering with shell command output checks,
	// except in specific tests where it is explicitly mocked.
	isSqzAvailable = func() bool { return false }
}

func TestMain(m *testing.M) {
	code := m.Run()
	// Large outputs are saved to a temp directory that Late removes on exit.
	CleanupCommands()
	os.Exit(code)
}
