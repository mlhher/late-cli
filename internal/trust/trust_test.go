package trust

import (
	"os"
	"path/filepath"
	"runtime"
	"testing"
)

// sandbox isolates the test from the developer's real user-level late
// configuration: os.UserConfigDir() (via pathutil.LateConfigDir, which
// StorePath builds on) must land inside a throwaway directory so tests can
// never read or clobber the real allowlist.
//
// It sets BOTH environment variables os.UserConfigDir() consults:
//   - HOME governs darwin/ios, where UserConfigDir() always returns
//     "$HOME/Library/Application Support" and XDG_CONFIG_HOME is ignored;
//   - XDG_CONFIG_HOME governs the remaining Unix targets.
//
// APPDATA is set as well so the same isolation holds on Windows, where
// UserConfigDir() resolves %APPDATA% and ignores both of the above. Callers
// must derive expected paths from StorePath()/os.UserConfigDir() after this
// call, never from XDG_CONFIG_HOME alone.
func sandbox(t *testing.T) string {
	t.Helper()

	root := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", root)
	t.Setenv("HOME", root)
	t.Setenv("APPDATA", root)
	return root
}

// storePath returns the sandboxed trust store path, failing the test if the
// sandbox itself is broken.
func storePath(t *testing.T) string {
	t.Helper()

	sandbox(t)
	path, err := StorePath()
	if err != nil {
		t.Fatalf("StorePath() error = %v", err)
	}
	return path
}

func TestTrustIsTrustedListRoundTrip(t *testing.T) {
	path := storePath(t)
	dir := t.TempDir()

	if trusted, err := IsTrusted(path, dir); err != nil {
		t.Fatalf("IsTrusted() before trust: unexpected error %v", err)
	} else if trusted {
		t.Fatal("IsTrusted() before trust = true, want false")
	}

	if err := Trust(path, dir); err != nil {
		t.Fatalf("Trust() error = %v", err)
	}

	trusted, err := IsTrusted(path, dir)
	if err != nil {
		t.Fatalf("IsTrusted() after trust: unexpected error %v", err)
	}
	if !trusted {
		t.Fatal("IsTrusted() after trust = false, want true")
	}

	entries, err := List(path)
	if err != nil {
		t.Fatalf("List() error = %v", err)
	}
	if len(entries) != 1 {
		t.Fatalf("List() returned %d entries, want 1: %+v", len(entries), entries)
	}

	canonical, err := Canonicalize(dir)
	if err != nil {
		t.Fatalf("Canonicalize() error = %v", err)
	}
	if entries[0].Path != canonical {
		t.Fatalf("entry path = %q, want canonical %q", entries[0].Path, canonical)
	}
	if entries[0].AddedAt.IsZero() {
		t.Fatal("entry AddedAt is zero; want the moment of the trust decision")
	}
}

func TestTrustIsIdempotent(t *testing.T) {
	path := storePath(t)
	dir := t.TempDir()

	if err := Trust(path, dir); err != nil {
		t.Fatalf("first Trust() error = %v", err)
	}
	if err := Trust(path, dir); err != nil {
		t.Fatalf("second Trust() error = %v", err)
	}

	entries, err := List(path)
	if err != nil {
		t.Fatalf("List() error = %v", err)
	}
	if len(entries) != 1 {
		t.Fatalf("after two Trust() calls List() returned %d entries, want 1: %+v", len(entries), entries)
	}
}

func TestUntrustRemovesEntryAndToleratesMissing(t *testing.T) {
	path := storePath(t)
	dirA := t.TempDir()
	dirB := t.TempDir()

	for _, dir := range []string{dirA, dirB} {
		if err := Trust(path, dir); err != nil {
			t.Fatalf("Trust(%q) error = %v", dir, err)
		}
	}

	if err := Untrust(path, dirA); err != nil {
		t.Fatalf("Untrust() error = %v", err)
	}

	trusted, err := IsTrusted(path, dirA)
	if err != nil {
		t.Fatalf("IsTrusted() after untrust: unexpected error %v", err)
	}
	if trusted {
		t.Fatalf("IsTrusted(%q) after untrust = true, want false", dirA)
	}

	// Removing a folder that was never trusted must not error: the goal
	// state is already satisfied.
	untrustedDir := t.TempDir()
	if err := Untrust(path, untrustedDir); err != nil {
		t.Fatalf("Untrust() of non-existent entry error = %v, want nil", err)
	}

	entries, err := List(path)
	if err != nil {
		t.Fatalf("List() error = %v", err)
	}
	if len(entries) != 1 {
		t.Fatalf("List() returned %d entries, want 1 (only dirB): %+v", len(entries), entries)
	}
}

func TestLoadMissingFileReturnsEmptyStore(t *testing.T) {
	path := storePath(t)

	store, err := Load(path)
	if err != nil {
		t.Fatalf("Load() on missing file error = %v, want nil", err)
	}
	if store == nil {
		t.Fatal("Load() on missing file returned nil store")
	}
	if store.Version != CurrentVersion {
		t.Fatalf("Load() Version = %d, want %d", store.Version, CurrentVersion)
	}
	if len(store.Entries) != 0 {
		t.Fatalf("Load() Entries = %+v, want empty", store.Entries)
	}
}

func TestLoadCorruptFileReturnsError(t *testing.T) {
	path := storePath(t)
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	if err := os.WriteFile(path, []byte("{not valid json"), 0o600); err != nil {
		t.Fatalf("write corrupt file: %v", err)
	}

	// A corrupt store must fail closed, never silently degrade to "nothing
	// is trusted".
	if _, err := Load(path); err == nil {
		t.Fatal("Load() on corrupt file error = nil, want non-nil")
	}
	if _, err := List(path); err == nil {
		t.Fatal("List() on corrupt file error = nil, want non-nil")
	}
}

func TestLoadNormalizesZeroVersion(t *testing.T) {
	path := storePath(t)
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	if err := os.WriteFile(path, []byte(`{"version":0,"entries":[]}`), 0o600); err != nil {
		t.Fatalf("write version-less file: %v", err)
	}

	store, err := Load(path)
	if err != nil {
		t.Fatalf("Load() error = %v", err)
	}
	if store.Version != CurrentVersion {
		t.Fatalf("Load() Version = %d, want normalized %d", store.Version, CurrentVersion)
	}
}

func TestCanonicalizeEquivalence(t *testing.T) {
	// A real folder plus a symlink pointing at it, both spelled three ways
	// (relative, absolute, symlink) must all resolve to ONE store entry.
	realDir := t.TempDir()
	linkDir := filepath.Join(t.TempDir(), "link-to-project")
	if err := os.Symlink(realDir, linkDir); err != nil {
		if runtime.GOOS == "windows" {
			t.Skipf("symlinks unavailable (Windows needs Developer Mode or admin): %v", err)
		}
		t.Fatalf("os.Symlink() error = %v", err)
	}

	path := storePath(t)
	if err := Trust(path, linkDir); err != nil {
		t.Fatalf("Trust(symlink) error = %v", err)
	}

	trusted, err := IsTrusted(path, realDir)
	if err != nil {
		t.Fatalf("IsTrusted(real) error = %v", err)
	}
	if !trusted {
		t.Fatalf("IsTrusted(%q) = false, want true via symlink equivalence", realDir)
	}

	// Relative spelling from the link's parent directory must agree too.
	// t.Chdir restores the original working directory automatically.
	t.Chdir(filepath.Dir(linkDir))
	relCanonical, err := Canonicalize(filepath.Base(linkDir) + string(filepath.Separator))
	if err != nil {
		t.Fatalf("Canonicalize(relative) error = %v", err)
	}
	absCanonical, err := Canonicalize(realDir)
	if err != nil {
		t.Fatalf("Canonicalize(absolute) error = %v", err)
	}
	if relCanonical != absCanonical {
		t.Fatalf("canonical spellings differ: relative %q vs absolute %q", relCanonical, absCanonical)
	}
	trusted, err = IsTrusted(path, filepath.Base(linkDir))
	if err != nil {
		t.Fatalf("IsTrusted(relative) error = %v", err)
	}
	if !trusted {
		t.Fatal("IsTrusted(relative spelling) = false, want true")
	}

	entries, err := List(path)
	if err != nil {
		t.Fatalf("List() error = %v", err)
	}
	if len(entries) != 1 {
		t.Fatalf("List() returned %d entries, want exactly 1: %+v", len(entries), entries)
	}
}

func TestSaveFilePermissions(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("permission bits are not reliably comparable on Windows")
	}

	path := storePath(t)
	if err := Trust(path, t.TempDir()); err != nil {
		t.Fatalf("Trust() error = %v", err)
	}

	info, err := os.Stat(path)
	if err != nil {
		t.Fatalf("stat trust store: %v", err)
	}
	if got := info.Mode().Perm(); got != 0o600 {
		t.Fatalf("trust store permissions = %o, want %o", got, 0o600)
	}
}

func TestProjectLocalDisabledToggle(t *testing.T) {
	t.Cleanup(func() { SetProjectLocalDisabled(false) })

	if ProjectLocalDisabled() {
		t.Fatal("ProjectLocalDisabled() default = true, want false (project-local enabled)")
	}

	SetProjectLocalDisabled(true)
	if !ProjectLocalDisabled() {
		t.Fatal("ProjectLocalDisabled() after Set(true) = false, want true")
	}

	SetProjectLocalDisabled(false)
	if ProjectLocalDisabled() {
		t.Fatal("ProjectLocalDisabled() after Set(false) = true, want false")
	}
}

func TestProjectLocalDisabledIsRaceSafe(t *testing.T) {
	t.Cleanup(func() { SetProjectLocalDisabled(false) })

	// Readers run from tool dispatch goroutines in production; make sure
	// concurrent reads and writes never race under `go test -race`.
	done := make(chan struct{})
	go func() {
		for range done {
			_ = ProjectLocalDisabled()
		}
	}()
	for i := 0; i < 100; i++ {
		SetProjectLocalDisabled(i%2 == 0)
	}
	close(done)
}

func TestDecisionString(t *testing.T) {
	cases := map[Decision]string{
		DecisionNone:  "none",
		DecisionTrust: "trust",
		DecisionSafe:  "safe",
	}
	for decision, want := range cases {
		if got := decision.String(); got != want {
			t.Fatalf("Decision(%d).String() = %q, want %q", int(decision), got, want)
		}
	}
}
