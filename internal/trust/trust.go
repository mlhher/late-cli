// Package trust owns the answer to one deceptively simple question: which
// project folders is the user willing to let run their `.late` code?
//
// The security rationale is blunt: a repository's `.late` directory is not
// inert data. The moment late opens an untrusted project it discovers and
// loads whatever lives in `.late` — MCP servers, plugins, skills, prompt
// sources — and every one of those is executable code running with the
// user's full privileges. Cloning a stranger's repository therefore must
// never be the same thing as executing it. This package provides the
// allowlist that turns "opened a repo" into an explicit, remembered,
// per-folder decision, and the runtime switch that lets a session run with
// every project-local `.late` source ignored entirely.
//
// The store deliberately lives in the XDG config directory rather than
// inside the repository: trust decisions are per-user state about an
// environment, not content of the untrusted repo. Writing them into the
// project would let a malicious repository pre-seed its own allowlist (and
// pollute the user's global state on a machine they never chose), and it
// would make the decision travel with copies of the repo instead of with
// the person who made it. Keeping the file under the config directory also
// lets it be locked down like config.json: a private directory (0o700) and
// a file readable only by its owner (0o600), written atomically.
//
// Everything here fails closed by convention: a store that cannot be read
// or parsed yields an error rather than a best-guess allowlist, so callers
// treat an unreadable store as "nothing is trusted" instead of silently
// granting access.
package trust

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sync/atomic"
	"time"

	"late/internal/pathutil"
)

// ProjectLocalDirName is the well-known project-local directory name late
// loads configuration, MCP servers, plugins and skills from. It is declared
// here so the trust decision and the loader it gates share one spelling.
const ProjectLocalDirName = ".late"

// trustedFoldersFile is the file name (inside the XDG config directory) of
// the persisted allowlist.
const trustedFoldersFile = "trusted_folders.json"

// CurrentVersion is the on-disk format version of the trust store. It is
// stamped on every save so future migrations can recognize older shapes.
const CurrentVersion = 1

const (
	// trustDirPerm keeps the parent directory private: the file lists every
	// project the user has agreed to execute code from, which is a privacy-
	// relevant inventory even though the paths themselves are not secrets.
	trustDirPerm os.FileMode = 0o700
	// trustFilePerm mirrors config.json: owner read/write only.
	trustFilePerm os.FileMode = 0o600
)

// Decision is the outcome of consulting the trust store for a folder.
type Decision int

const (
	// DecisionNone means there is nothing in `.late` worth asking about, so
	// the trust machinery stays out of the way entirely (no prompt, no UI).
	DecisionNone Decision = iota
	// DecisionTrust means the folder is allowlisted: load every `.late`
	// source and proceed exactly as late would without this package.
	DecisionTrust
	// DecisionSafe means the user chose to ignore every `.late` source in
	// this folder for this session.
	DecisionSafe
)

// String renders the decision for notices and tests.
func (d Decision) String() string {
	switch d {
	case DecisionTrust:
		return "trust"
	case DecisionSafe:
		return "safe"
	default:
		return "none"
	}
}

// Choice is the answer a caller (usually the UI) reports back after a trust
// prompt. It is kept separate from Decision because "ask" is a state the UI
// must handle, not an outcome the store can ever produce.
type Choice int

const (
	// ChoiceAsk means the caller must prompt the user (it needs a UI to do
	// so); the package itself never blocks on a terminal.
	ChoiceAsk Choice = iota
	ChoiceTrust
	ChoiceSafe
	// ChoiceQuit means the user declined to start the session at all;
	// nothing may be loaded and the caller exits.
	ChoiceQuit
)

// Entry is one allowlisted folder. Path is always a canonicalized absolute
// path (see Canonicalize) so comparisons never depend on how the user
// happened to spell the folder at approval time. AddedAt is when the user
// made the decision, recorded for auditability — an allowlist entry should
// always be able to answer "when did I agree to this?".
type Entry struct {
	Path    string    `json:"path"`
	AddedAt time.Time `json:"added_at"`
}

// Store is the serialized allowlist. Version guards future format changes;
// a store decoded from a file with no version is normalized to
// CurrentVersion on load so in-memory consumers never see a zero.
type Store struct {
	Version int     `json:"version"`
	Entries []Entry `json:"entries"`
}

// projectLocalDisabled is the runtime kill-switch for project-local `.late`
// loading. When set, internal/mcp, internal/executor and internal/tool skip
// every project-local `.late` source (MCP config, plugins, skills) even
// though the rest of the project may be trusted for other purposes.
//
// It is set exactly once, from cmd/late/main.go, right after the trust
// decision for the current working directory has been made; every other
// reader only observes it. Tests must reset it via t.Cleanup so a single
// flipped value never leaks across test cases. sync/atomic.Bool keeps the
// flag race-safe under `go test -race` without a mutex, since readers run
// from tool dispatch goroutines while the flag is nominally written once.
var projectLocalDisabled atomic.Bool

// SetProjectLocalDisabled flips the runtime switch described above. See the
// projectLocalDisabled comment for who may call it and when.
func SetProjectLocalDisabled(v bool) {
	projectLocalDisabled.Store(v)
}

// ProjectLocalDisabled reports whether project-local `.late` loading is
// currently suppressed for the whole process.
func ProjectLocalDisabled() bool {
	return projectLocalDisabled.Load()
}

// StorePath returns the absolute path of the trust store file. It reuses
// pathutil.LateConfigDir() on purpose, which already resolves to the
// XDG-correct per-user location on every platform:
// $XDG_CONFIG_HOME/late on Linux, ~/Library/Application Support/late on
// macOS and %APPDATA%\late on Windows, all via os.UserConfigDir(). Trust
// state is per-user environment state (see the package doc), so it belongs
// next to config.json and nowhere the repository can reach it.
func StorePath() (string, error) {
	configDir, err := pathutil.LateConfigDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(configDir, trustedFoldersFile), nil
}

// Canonicalize turns dir into the single spelling this package uses for
// comparison: an absolute, symlink-resolved, cleaned path. Abs is applied
// first, then EvalSymlinks is attempted strictly best-effort — if it fails
// (the path does not exist yet, a permission quirk, a broken link in the
// chain) the absolute path is kept rather than failing, because refusing to
// canonicalize would force callers to treat every typo as untrusted. Clean
// then collapses any remaining ".." or redundant separators.
//
// This mirrors the intent of internal/tool's canonicalizePath without
// importing that package: a dependency-cycle risk is not worth the
// deduplication here.
func Canonicalize(dir string) (string, error) {
	abs, err := filepath.Abs(dir)
	if err != nil {
		return "", fmt.Errorf("failed to resolve absolute path %q: %w", dir, err)
	}
	if resolved, err := filepath.EvalSymlinks(abs); err == nil {
		abs = resolved
	}
	return filepath.Clean(abs), nil
}

// Load reads the store at storePath. A missing file is not an error: it is
// the normal fresh-install state and yields an empty store at the current
// version. A file that exists but cannot be parsed IS an error — callers
// must fail closed on untrusted-state ambiguity rather than silently
// downgrade a corrupt allowlist to "nothing is trusted" (or worse).
func Load(storePath string) (*Store, error) {
	data, err := os.ReadFile(storePath)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return &Store{Version: CurrentVersion}, nil
		}
		return nil, fmt.Errorf("failed to read trust store %s: %w", storePath, err)
	}

	var s Store
	if err := json.Unmarshal(data, &s); err != nil {
		return nil, fmt.Errorf("failed to parse trust store %s: %w", storePath, err)
	}
	if s.Version == 0 {
		// Files written before versioning existed (or hand-trimmed ones)
		// decode with a zero version; normalize so every in-memory store
		// reports a version and the next save stamps it.
		s.Version = CurrentVersion
	}
	return &s, nil
}

// LoadDefault loads the store from StorePath. It exists so callers that
// operate on the standard location do not have to thread the path through
// by hand; anything else can pass an explicit path to Load.
func LoadDefault() (*Store, error) {
	storePath, err := StorePath()
	if err != nil {
		return nil, err
	}
	return Load(storePath)
}

// Save atomically persists s to storePath, mirroring config.SaveConfig:
// the parent directory is created private (0o700), the payload is marshaled
// as indented JSON with a trailing newline, and the bytes land via a
// temp file created IN THE SAME DIRECTORY (rename across filesystems would
// silently degrade to copy-then-delete), chmodded 0o600, synced, and
// renamed into place. A reader therefore never observes a half-written
// allowlist, and the temp file is removed on every failure path so a
// crash cannot leave stray copies of the inventory behind.
func Save(storePath string, s *Store) error {
	if s == nil {
		return errors.New("refusing to save trust store: nil store")
	}

	dir := filepath.Dir(storePath)
	if err := os.MkdirAll(dir, trustDirPerm); err != nil {
		return fmt.Errorf("failed to create trust store directory %s: %w", dir, err)
	}

	if s.Version == 0 {
		s.Version = CurrentVersion
	}
	data, err := json.MarshalIndent(s, "", "  ")
	if err != nil {
		return err
	}
	data = append(data, '\n')

	tmpFile, err := os.CreateTemp(dir, ".trusted-*.json.tmp")
	if err != nil {
		return fmt.Errorf("failed to create temporary trust store: %w", err)
	}
	tmpPath := tmpFile.Name()
	// No-op once the rename below succeeds; the only cost is a swallowed
	// error on failure paths that already cleaned up themselves.
	defer os.Remove(tmpPath)

	if err := tmpFile.Chmod(trustFilePerm); err != nil {
		tmpFile.Close()
		return fmt.Errorf("failed to secure temporary trust store: %w", err)
	}
	if _, err := tmpFile.Write(data); err != nil {
		tmpFile.Close()
		return fmt.Errorf("failed to write temporary trust store: %w", err)
	}
	if err := tmpFile.Sync(); err != nil {
		tmpFile.Close()
		return fmt.Errorf("failed to sync temporary trust store: %w", err)
	}
	if err := tmpFile.Close(); err != nil {
		return fmt.Errorf("failed to close temporary trust store: %w", err)
	}
	if err := os.Rename(tmpPath, storePath); err != nil {
		return fmt.Errorf("failed to replace trust store: %w", err)
	}
	return nil
}

// SaveDefault persists s to StorePath. See LoadDefault for why the
// standard location is centralized here.
func SaveDefault(s *Store) error {
	storePath, err := StorePath()
	if err != nil {
		return err
	}
	return Save(storePath, s)
}

// IsTrusted reports whether dir is on the allowlist. Both sides are
// canonicalized so the answer is independent of relative paths, ".."
// segments or symlinks used at either trust time or check time. Read errors
// are propagated, never swallowed: callers must treat an error as "not
// trusted" and fail closed.
func IsTrusted(storePath, dir string) (bool, error) {
	canonicalDir, err := Canonicalize(dir)
	if err != nil {
		return false, err
	}

	store, err := Load(storePath)
	if err != nil {
		return false, err
	}

	for _, entry := range store.Entries {
		if entry.Path == canonicalDir {
			return true, nil
		}
	}
	return false, nil
}

// Trust adds dir to the allowlist. It is idempotent: trusting a folder that
// is already listed (in any spelling — relative, absolute or symlinked)
// keeps the existing entry, including its original AddedAt, so the audit
// trail records the first decision rather than the latest re-affirmation.
func Trust(storePath, dir string) error {
	canonicalDir, err := Canonicalize(dir)
	if err != nil {
		return err
	}

	store, err := Load(storePath)
	if err != nil {
		return err
	}

	for _, entry := range store.Entries {
		if entry.Path == canonicalDir {
			return nil
		}
	}

	store.Entries = append(store.Entries, Entry{
		Path:    canonicalDir,
		AddedAt: time.Now().UTC(),
	})
	return Save(storePath, store)
}

// Untrust removes dir from the allowlist. Removing a folder that is not
// listed is explicitly NOT an error: the goal state ("this folder is not
// trusted") is already satisfied, and callers must not have to special-case
// the difference.
func Untrust(storePath, dir string) error {
	canonicalDir, err := Canonicalize(dir)
	if err != nil {
		return err
	}

	store, err := Load(storePath)
	if err != nil {
		return err
	}

	kept := make([]Entry, 0, len(store.Entries))
	for _, entry := range store.Entries {
		if entry.Path != canonicalDir {
			kept = append(kept, entry)
		}
	}
	store.Entries = kept
	return Save(storePath, store)
}

// List returns the current allowlist entries for display in prompts and
// settings UIs. The result is nil-safe (a missing file yields nil, which
// len() and range handle naturally).
func List(storePath string) ([]Entry, error) {
	store, err := Load(storePath)
	if err != nil {
		return nil, err
	}
	return store.Entries, nil
}
