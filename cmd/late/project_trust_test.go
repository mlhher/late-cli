package main

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"late/internal/trust"
)

// sandboxTrustEnv isolates the trust store from the developer's real one and
// from any other test in the package: StorePath() resolves through
// os.UserConfigDir(), which honors $XDG_CONFIG_HOME on Linux but ignores it on
// darwin (where it uses $HOME) and on Windows (where it uses $APPDATA), so all
// three are pinned here. The project-local `.late` fixtures are cwd-relative,
// hence t.Chdir into the same temp area, and the process-wide project-local
// kill-switch is always reset so a flipped value never leaks into another test
// or into a later case in this table.
func sandboxTrustEnv(t *testing.T) string {
	t.Helper()

	tmp := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", tmp)
	t.Setenv("HOME", tmp)
	t.Setenv("APPDATA", tmp)
	t.Cleanup(func() { trust.SetProjectLocalDisabled(false) })

	return tmp
}

// writeProjectLocal creates `.late/<rel>` inside dir, making parent
// directories as needed. It is the fixture builder for every case below.
func writeProjectLocal(t *testing.T, dir, rel string, isDir bool) {
	t.Helper()

	path := filepath.Join(dir, trust.ProjectLocalDirName, rel)
	if isDir {
		if err := os.MkdirAll(path, 0o700); err != nil {
			t.Fatalf("creating %s: %v", path, err)
		}
		return
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatalf("creating %s: %v", filepath.Dir(path), err)
	}
	if err := os.WriteFile(path, []byte("{}"), 0o600); err != nil {
		t.Fatalf("writing %s: %v", path, err)
	}
}

// TestResolveProjectTrust is table-driven over the fail-closed ladder in
// resolveProjectTrust. Every case declares the `.late` shape on disk, whether
// the folder is already in the trust store, and the exact decision + notice
// it must produce — including the "says nothing" cases, because a prompt or a
// warning where none is owed is itself a bug.
func TestResolveProjectTrust(t *testing.T) {
	tests := []struct {
		name string
		// projectLocal lists the `.late` entries to create; entries prefixed
		// with a trailing "/" are directories, everything else is a file.
		projectLocal []string
		// lateAsFile replaces the `.late` directory with a plain file.
		lateAsFile bool
		// preTrusted records dir in the trust store before the decision.
		preTrusted bool
		// opts is passed through verbatim; interactive is set explicitly so
		// cases that must never reach tui.RunTrustGate say so.
		opts trustOptions
		// want is the expected decision.
		want trust.Decision
		// wantNoticeEmpty asserts whether the run should stay silent about
		// the outcome.
		wantNoticeEmpty bool
	}{
		{
			name:            "no .late directory at all",
			projectLocal:    nil,
			opts:            trustOptions{interactive: true},
			want:            trust.DecisionNone,
			wantNoticeEmpty: true,
		},
		{
			name:            "untrusted .late without any actionable entry does not prompt",
			projectLocal:    []string{"build-hash", "podman-image", "notes.txt"},
			opts:            trustOptions{interactive: true},
			want:            trust.DecisionNone,
			wantNoticeEmpty: true,
		},
		{
			// The store hit must answer before anything could prompt: a run
			// that fell through to the gate would come back as safe mode
			// (stdin is not a terminal under `go test`), so asserting
			// DecisionTrust with no error is the assertion that the gate was
			// never invoked.
			name:            "trusted folder with a project MCP config loads and stays silent",
			projectLocal:    []string{"mcp_config.json"},
			preTrusted:      true,
			opts:            trustOptions{interactive: true},
			want:            trust.DecisionTrust,
			wantNoticeEmpty: true,
		},
		{
			name:            "safe-mode flag wins over an existing trust entry",
			projectLocal:    []string{"plugins", "skills", "mcp_config.json"},
			preTrusted:      true,
			opts:            trustOptions{safeMode: true, interactive: true},
			want:            trust.DecisionSafe,
			wantNoticeEmpty: true,
		},
		{
			name:            "non-interactive run with actionable .late fails closed with a notice",
			projectLocal:    []string{"plugins", "allowed_tools.json"},
			opts:            trustOptions{interactive: false},
			want:            trust.DecisionSafe,
			wantNoticeEmpty: false,
		},
		{
			name:         "non-interactive run in a folder without .late stays silent",
			projectLocal: nil,
			opts:         trustOptions{interactive: false},
			want:         trust.DecisionNone,
			// DecisionNone means there was nothing to warn about.
			wantNoticeEmpty: true,
		},
		{
			name:            ".late as a plain file fails closed without panicking",
			lateAsFile:      true,
			opts:            trustOptions{interactive: true},
			want:            trust.DecisionSafe,
			wantNoticeEmpty: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			sandboxTrustEnv(t)

			dir := t.TempDir()
			t.Chdir(dir)

			if tt.lateAsFile {
				if err := os.WriteFile(filepath.Join(dir, trust.ProjectLocalDirName), []byte("not a directory"), 0o600); err != nil {
					t.Fatalf("writing the .late file: %v", err)
				}
			}
			for _, entry := range tt.projectLocal {
				writeProjectLocal(t, dir, entry, strings.HasSuffix(entry, "/"))
			}

			storePath, err := trust.StorePath()
			if err != nil {
				t.Fatalf("trust.StorePath(): %v", err)
			}
			if tt.preTrusted {
				if err := trust.Trust(storePath, dir); err != nil {
					t.Fatalf("pre-trusting %s: %v", dir, err)
				}
			}

			decision, notice, err := resolveProjectTrust(dir, tt.opts)
			if err != nil {
				t.Fatalf("resolveProjectTrust() returned a hard error: %v", err)
			}
			if decision != tt.want {
				t.Errorf("resolveProjectTrust() decision = %s, want %s", decision, tt.want)
			}
			if (notice == "") != tt.wantNoticeEmpty {
				t.Errorf("resolveProjectTrust() notice = %q, wantEmpty = %v", notice, tt.wantNoticeEmpty)
			}
		})
	}
}

// TestResolveProjectTrust_TrustFolderPersists covers -trust-folder on an
// otherwise untrusted folder: the run proceeds trusted AND the folder lands in
// the store under its single canonical absolute spelling, so the decision is
// remembered and not re-asked next time.
func TestResolveProjectTrust_TrustFolderPersists(t *testing.T) {
	sandboxTrustEnv(t)

	dir := t.TempDir()
	t.Chdir(dir)
	writeProjectLocal(t, dir, "mcp_config.json", false)

	storePath, err := trust.StorePath()
	if err != nil {
		t.Fatalf("trust.StorePath(): %v", err)
	}
	if trusted, err := trust.IsTrusted(storePath, dir); err != nil {
		t.Fatalf("IsTrusted(): %v", err)
	} else if trusted {
		t.Fatal("fixture is wrong: the folder is already trusted before -trust-folder")
	}

	decision, notice, err := resolveProjectTrust(dir, trustOptions{trustFolder: true, interactive: false})
	if err != nil {
		t.Fatalf("resolveProjectTrust(): %v", err)
	}
	if decision != trust.DecisionTrust {
		t.Errorf("resolveProjectTrust() decision = %s, want %s", decision, trust.DecisionTrust)
	}
	if notice != "" {
		t.Errorf("resolveProjectTrust() notice = %q, want it empty on a successful -trust-folder", notice)
	}

	trusted, err := trust.IsTrusted(storePath, dir)
	if err != nil {
		t.Fatalf("IsTrusted(): %v", err)
	}
	if !trusted {
		t.Fatal("-trust-folder did not record the folder in the trust store")
	}

	// The store must hold the canonical absolute path, never the spelling the
	// user happened to launch late with.
	canonical, err := trust.Canonicalize(dir)
	if err != nil {
		t.Fatalf("Canonicalize(): %v", err)
	}
	entries, err := trust.List(storePath)
	if err != nil {
		t.Fatalf("List(): %v", err)
	}
	if len(entries) != 1 {
		t.Fatalf("trust store holds %d entries, want exactly 1: %+v", len(entries), entries)
	}
	if entries[0].Path != canonical {
		t.Errorf("trust store entry = %q, want the canonical path %q", entries[0].Path, canonical)
	}
}

// TestResolveProjectTrust_EphemeralTrustFolder covers late-podman's mode:
// -trust-folder with ephemeral trusts this run silently and never writes the
// store, and ephemeral alone grants nothing.
func TestResolveProjectTrust_EphemeralTrustFolder(t *testing.T) {
	sandboxTrustEnv(t)

	dir := t.TempDir()
	t.Chdir(dir)
	writeProjectLocal(t, dir, "plugins/", true)

	storePath, err := trust.StorePath()
	if err != nil {
		t.Fatalf("trust.StorePath(): %v", err)
	}

	decision, notice, err := resolveProjectTrust(dir, trustOptions{trustFolder: true, ephemeral: true, interactive: false})
	if err != nil {
		t.Fatalf("resolveProjectTrust(): %v", err)
	}
	if decision != trust.DecisionTrust {
		t.Errorf("resolveProjectTrust() decision = %s, want %s", decision, trust.DecisionTrust)
	}
	if notice != "" {
		t.Errorf("resolveProjectTrust() notice = %q, want it empty for ephemeral trust", notice)
	}
	if _, err := os.Stat(storePath); !os.IsNotExist(err) {
		t.Errorf("trust store at %s exists (stat err %v), want ephemeral trust to write nothing", storePath, err)
	}

	// Without -trust-folder the variable must not trust anything.
	decision, _, err = resolveProjectTrust(dir, trustOptions{ephemeral: true, interactive: false})
	if err != nil {
		t.Fatalf("resolveProjectTrust(ephemeral only): %v", err)
	}
	if decision != trust.DecisionSafe {
		t.Errorf("resolveProjectTrust(ephemeral only) decision = %s, want %s", decision, trust.DecisionSafe)
	}
}

// TestResolveProjectTrust_TrustFolderUnpersistedStillTrusted covers the
// degraded -trust-folder path: when the store cannot be written the run still
// proceeds trusted (the user asked for it) but says so, instead of pretending
// the choice was remembered.
func TestResolveProjectTrust_TrustFolderUnpersistedStillTrusted(t *testing.T) {
	sandboxTrustEnv(t)

	dir := t.TempDir()
	t.Chdir(dir)
	writeProjectLocal(t, dir, "plugins/", true)

	// Point the store at a path that cannot be created: a directory where the
	// store FILE must live makes every Save fail.
	storePath, err := trust.StorePath()
	if err != nil {
		t.Fatalf("trust.StorePath(): %v", err)
	}
	if err := os.MkdirAll(storePath, 0o700); err != nil {
		t.Fatalf("blocking the trust store path: %v", err)
	}

	decision, notice, err := resolveProjectTrust(dir, trustOptions{trustFolder: true, interactive: false})
	if err != nil {
		t.Fatalf("resolveProjectTrust() = hard error %v, want a degraded trusted decision", err)
	}
	if decision != trust.DecisionTrust {
		t.Errorf("resolveProjectTrust() decision = %s, want %s", decision, trust.DecisionTrust)
	}
	if notice == "" {
		t.Error("resolveProjectTrust() notice is empty, want it to report that the folder could not be remembered")
	}
}

// TestResolveProjectTrust_StoreReadFailureFailsClosed covers the corrupt-store
// case: an allowlist that cannot be parsed must not be read as "nothing is
// trusted" nor as "everything is", so the run degrades to safe mode with a
// notice.
func TestResolveProjectTrust_StoreReadFailureFailsClosed(t *testing.T) {
	sandboxTrustEnv(t)

	dir := t.TempDir()
	t.Chdir(dir)
	writeProjectLocal(t, dir, "skills/", true)

	storePath, err := trust.StorePath()
	if err != nil {
		t.Fatalf("trust.StorePath(): %v", err)
	}
	if err := os.MkdirAll(filepath.Dir(storePath), 0o700); err != nil {
		t.Fatalf("creating the trust store directory: %v", err)
	}
	if err := os.WriteFile(storePath, []byte("{ not json"), 0o600); err != nil {
		t.Fatalf("writing the corrupt trust store: %v", err)
	}

	decision, notice, err := resolveProjectTrust(dir, trustOptions{interactive: true})
	if err != nil {
		t.Fatalf("resolveProjectTrust(): %v", err)
	}
	if decision != trust.DecisionSafe {
		t.Errorf("resolveProjectTrust() decision = %s, want %s (a corrupt store must fail closed)", decision, trust.DecisionSafe)
	}
	if notice == "" {
		t.Error("resolveProjectTrust() notice is empty, want it to report the unreadable store")
	}
}

// TestHasActionableProjectLocalEntries pins the "is there anything worth
// asking about?" predicate. Symlinks are judged by their target: a dangling
// link is not loadable content and must not trigger a prompt, while a link into
// a real directory is content late's loaders would follow, so it must count.
func TestHasActionableProjectLocalEntries(t *testing.T) {
	tests := []struct {
		name         string
		entries      []string
		symlinkEntry string // name of an entry created as a symlink
		// symlinkTarget is the directory the link points at, relative to the
		// test root. Empty means the link dangles (points nowhere).
		symlinkTarget string
		want          bool
	}{
		{name: "empty directory", entries: nil, want: false},
		{name: "build cache only", entries: []string{"build-hash"}, want: false},
		{name: "plugins directory", entries: []string{"plugins/"}, want: true},
		{name: "skills directory", entries: []string{"skills/"}, want: true},
		{name: "subagents directory", entries: []string{"subagents/"}, want: true},
		{name: "mcp config", entries: []string{"mcp_config.json"}, want: true},
		{name: "allowed commands", entries: []string{"allowed_commands.json"}, want: true},
		{name: "allowed tools", entries: []string{"allowed_tools.json"}, want: true},
		{name: "plugins is a file, not a directory", entries: []string{"plugins"}, want: false},
		{name: "dangling plugins symlink", entries: nil, symlinkEntry: "plugins", want: false},
		{name: "plugins symlink into a real directory", entries: nil, symlinkEntry: "plugins", symlinkTarget: "external-plugins", want: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			sandboxTrustEnv(t)
			dir := t.TempDir()
			t.Chdir(dir)

			for _, entry := range tt.entries {
				writeProjectLocal(t, dir, entry, strings.HasSuffix(entry, "/"))
			}
			if tt.symlinkEntry != "" {
				link := filepath.Join(dir, trust.ProjectLocalDirName, tt.symlinkEntry)
				if err := os.MkdirAll(filepath.Dir(link), 0o700); err != nil {
					t.Fatalf("creating the link parent: %v", err)
				}
				target := filepath.Join(dir, "does-not-exist")
				if tt.symlinkTarget != "" {
					target = filepath.Join(dir, tt.symlinkTarget)
					if err := os.MkdirAll(target, 0o700); err != nil {
						t.Fatalf("creating the symlink target: %v", err)
					}
				}
				if err := os.Symlink(target, link); err != nil {
					if runtime.GOOS == "windows" {
						t.Skipf("symlinks unavailable (Windows needs Developer Mode or admin): %v", err)
					}
					t.Fatalf("creating the symlink: %v", err)
				}
			}

			lateDir := filepath.Join(dir, trust.ProjectLocalDirName)
			if got := hasActionableProjectLocalEntries(lateDir); got != tt.want {
				t.Errorf("hasActionableProjectLocalEntries(%s) = %v, want %v", lateDir, got, tt.want)
			}
		})
	}
}

// TestValidateTrustFlags rejects -safe-mode together with -trust-folder and
// accepts either flag alone or neither.
func TestValidateTrustFlags(t *testing.T) {
	tests := []struct {
		name    string
		opts    trustOptions
		wantErr bool
	}{
		{name: "neither flag", opts: trustOptions{}},
		{name: "safe mode alone", opts: trustOptions{safeMode: true}},
		{name: "trust folder alone", opts: trustOptions{trustFolder: true}},
		{name: "both flags", opts: trustOptions{safeMode: true, trustFolder: true}, wantErr: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := validateTrustFlags(tt.opts)
			if (err != nil) != tt.wantErr {
				t.Errorf("validateTrustFlags(%+v) error = %v, wantErr %v", tt.opts, err, tt.wantErr)
			}
		})
	}
}
