package session

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// isValidPathElement reports whether id is a safe single path element
// under the sessions directory: non-empty, not "." or "..", and free of
// path separators (/ and \) and NUL bytes.
func isValidPathElement(id string) bool {
	if id == "" || id == "." || id == ".." {
		return false
	}
	return !strings.ContainsAny(id, "/\\") && !strings.ContainsRune(id, 0)
}

// SubagentHistoryDir returns the directory holding a session's subagent
// histories: <sessionsDir>/<sessionID>/subagents. It is created lazily by
// SaveHistory (MkdirAll 0700), so this helper does not create it.
func SubagentHistoryDir(sessionID string) (string, error) {
	if !isValidPathElement(sessionID) {
		return "", fmt.Errorf("invalid session ID: %q", sessionID)
	}
	sessionsDir, err := SessionDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(sessionsDir, sessionID, "subagents"), nil
}

// SubagentHistoryPath returns the full path of a subagent history file:
// <sessionsDir>/<parentSessionID>/subagents/<childID>.json.
func SubagentHistoryPath(parentSessionID, childID string) (string, error) {
	if !isValidPathElement(parentSessionID) {
		return "", fmt.Errorf("invalid session ID: %q", parentSessionID)
	}
	if !isValidPathElement(childID) {
		return "", fmt.Errorf("invalid child ID: %q", childID)
	}
	dir, err := SubagentHistoryDir(parentSessionID)
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, childID+".json"), nil
}

// imagesDirForHistoryPath returns the directory holding a session's image
// blobs, derived from its history path: <history dir>/<id>/images, where id is
// the history file name without its .json suffix. Deriving from the path (not
// from an ID argument) makes the layout identical for root sessions
// (<sessionsDir>/<id>/images) and subagent sessions
// (<sessionsDir>/<parent>/subagents/<child>/images), and it cannot go stale when
// StartNewConversation replaces the history path. It does not create the
// directory.
func imagesDirForHistoryPath(historyPath string) (string, error) {
	if historyPath == "" {
		return "", fmt.Errorf("invalid session history path: %q", historyPath)
	}
	id := strings.TrimSuffix(filepath.Base(historyPath), ".json")
	if !isValidPathElement(id) {
		return "", fmt.Errorf("invalid session ID: %q", id)
	}
	dir := filepath.Dir(historyPath)
	if dir == "" || dir == "." {
		return "", fmt.Errorf("invalid session history path: %q", historyPath)
	}
	return filepath.Join(dir, id, "images"), nil
}

// SubagentImageDir returns the images directory of a subagent session that has
// no history file (--save-subagent-histories off, the default):
// <sessionsDir>/<parentID>/subagents/<childID>/images. It is pinned on the
// subagent session by Session.SetImageDir and does not create the directory.
func SubagentImageDir(parentSessionID, childID string) (string, error) {
	dir, err := SubagentHistoryDir(parentSessionID)
	if err != nil {
		return "", err
	}
	if !isValidPathElement(childID) {
		return "", fmt.Errorf("invalid child ID: %q", childID)
	}
	return filepath.Join(dir, childID, "images"), nil
}

// RemoveSessionFolder deletes a session's folder (subagent histories and
// image blobs) if it exists. Flat files <sessionID>.json / .meta.json are
// distinct names and are never touched. Returns nil when the folder does
// not exist (legacy sessions) or for unsafe IDs (empty, ".", "..", path
// separators, NUL bytes).
func RemoveSessionFolder(sessionID string) error {
	if !isValidPathElement(sessionID) {
		return nil
	}
	sessionsDir, err := SessionDir()
	if err != nil {
		return fmt.Errorf("failed to get session directory: %w", err)
	}
	return os.RemoveAll(filepath.Join(sessionsDir, sessionID))
}
