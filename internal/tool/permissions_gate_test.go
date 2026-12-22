package tool

import (
	"encoding/json"
	"late/internal/common"
	"late/internal/trust"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

// sandboxApprovalEnv points HOME/XDG_CONFIG_HOME/APPDATA at throwaway
// directories so the global (~/.config/late/...) allowlist readers never
// consult the developer's real config directory.
func sandboxApprovalEnv(t *testing.T) {
	t.Helper()

	home := t.TempDir()
	configDir := filepath.Join(t.TempDir(), "config")

	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("XDG_CONFIG_HOME", configDir)
	t.Setenv("APPDATA", filepath.Join(home, "AppData"))
}

// writeProjectApprovalFixture makes dir the CWD and plants a genuinely valid
// project-local allowlist entry: a matching command, and a matching tool, each
// carrying the current version and a non-expired expires_at so isEntryValid
// accepts them.
func writeProjectApprovalFixture(t *testing.T, dir string, base time.Time) {
	t.Helper()

	lateDir := filepath.Join(dir, ".late")
	if err := os.MkdirAll(lateDir, 0700); err != nil {
		t.Fatalf("failed to create project .late dir: %v", err)
	}

	cmdFile := persistedCommandsFile{
		Version: common.Version,
		Entries: map[string]persistedCommandEntry{
			"git log": {
				Flags:     []string{"--oneline"},
				SavedAt:   base.Format(time.RFC3339),
				ExpiresAt: base.Add(projectApprovalTTL).Format(time.RFC3339),
				Version:   common.Version,
			},
		},
	}
	data, err := json.Marshal(cmdFile)
	if err != nil {
		t.Fatalf("failed to marshal project commands fixture: %v", err)
	}
	if err := os.WriteFile(filepath.Join(lateDir, "allowed_commands.json"), data, 0600); err != nil {
		t.Fatalf("failed to write project commands fixture: %v", err)
	}

	toolFile := persistedToolsFile{
		Version: common.Version,
		Entries: map[string]persistedToolEntry{
			"bash": {
				SavedAt:   base.Format(time.RFC3339),
				ExpiresAt: base.Add(projectApprovalTTL).Format(time.RFC3339),
				Version:   common.Version,
			},
		},
	}
	data, err = json.Marshal(toolFile)
	if err != nil {
		t.Fatalf("failed to marshal project tools fixture: %v", err)
	}
	if err := os.WriteFile(filepath.Join(lateDir, "allowed_tools.json"), data, 0600); err != nil {
		t.Fatalf("failed to write project tools fixture: %v", err)
	}
}

// writeGlobalApprovalFixture plants valid GLOBAL allowlist entries under the
// (sandboxed) XDG config directory.
func writeGlobalApprovalFixture(t *testing.T, base time.Time) {
	t.Helper()

	cmdPath := getGlobalConfigPath(commandsFileName)
	if cmdPath == "" {
		t.Fatalf("failed to resolve global commands path")
	}
	if err := os.MkdirAll(filepath.Dir(cmdPath), 0700); err != nil {
		t.Fatalf("failed to create global config dir: %v", err)
	}
	cmdFile := persistedCommandsFile{
		Version: common.Version,
		Entries: map[string]persistedCommandEntry{
			"git status": {
				Flags:     []string{"--porcelain"},
				SavedAt:   base.Format(time.RFC3339),
				ExpiresAt: base.Add(globalApprovalTTL).Format(time.RFC3339),
				Version:   common.Version,
			},
		},
	}
	data, err := json.Marshal(cmdFile)
	if err != nil {
		t.Fatalf("failed to marshal global commands fixture: %v", err)
	}
	if err := os.WriteFile(cmdPath, data, 0600); err != nil {
		t.Fatalf("failed to write global commands fixture: %v", err)
	}

	toolPath := getGlobalConfigPath(toolsFileName)
	if toolPath == "" {
		t.Fatalf("failed to resolve global tools path")
	}
	toolFile := persistedToolsFile{
		Version: common.Version,
		Entries: map[string]persistedToolEntry{
			"read_file": {
				SavedAt:   base.Format(time.RFC3339),
				ExpiresAt: base.Add(globalApprovalTTL).Format(time.RFC3339),
				Version:   common.Version,
			},
		},
	}
	data, err = json.Marshal(toolFile)
	if err != nil {
		t.Fatalf("failed to marshal global tools fixture: %v", err)
	}
	if err := os.WriteFile(toolPath, data, 0600); err != nil {
		t.Fatalf("failed to write global tools fixture: %v", err)
	}
}

// TestLocalCommandAllowlist_IgnoredWhenProjectLocalDisabled verifies the
// project-local `.late/allowed_commands.json` is ignored in safe mode, and —
// as a preservation check — that the very same file DOES take effect once
// project-local loading is enabled.
func TestLocalCommandAllowlist_IgnoredWhenProjectLocalDisabled(t *testing.T) {
	base := time.Date(2026, 4, 26, 10, 0, 0, 0, time.UTC)
	projectDir := t.TempDir()
	writeProjectApprovalFixture(t, projectDir, base)

	t.Run("disabled", func(t *testing.T) {
		sandboxApprovalEnv(t)
		resetApprovalState(base)
		defer func() { nowFunc = time.Now }()
		t.Cleanup(func() { trust.SetProjectLocalDisabled(false) })
		trust.SetProjectLocalDisabled(true)

		t.Chdir(projectDir)

		allowed, err := LoadAllowedCommands(false)
		if err != nil {
			t.Fatalf("LoadAllowedCommands(false) error: %v", err)
		}
		if _, ok := allowed["git log"]; ok {
			t.Errorf("project-local command entry must be ignored in safe mode, got %v", allowed)
		}

		allowed, err = LoadAllAllowedCommands()
		if err != nil {
			t.Fatalf("LoadAllAllowedCommands error: %v", err)
		}
		if _, ok := allowed["git log"]; ok {
			t.Errorf("project-local command entry must not leak into LoadAllAllowedCommands in safe mode, got %v", allowed)
		}
	})

	t.Run("enabled", func(t *testing.T) {
		sandboxApprovalEnv(t)
		resetApprovalState(base)
		defer func() { nowFunc = time.Now }()
		t.Cleanup(func() { trust.SetProjectLocalDisabled(false) })
		trust.SetProjectLocalDisabled(false)

		t.Chdir(projectDir)

		allowed, err := LoadAllowedCommands(false)
		if err != nil {
			t.Fatalf("LoadAllowedCommands(false) error: %v", err)
		}
		if !allowed["git log"]["--oneline"] {
			t.Errorf("expected project-local command entry to be allowed when project-local loading is enabled, got %v", allowed)
		}

		allowed, err = LoadAllAllowedCommands()
		if err != nil {
			t.Fatalf("LoadAllAllowedCommands error: %v", err)
		}
		if !allowed["git log"]["--oneline"] {
			t.Errorf("expected project-local command entry in LoadAllAllowedCommands when enabled, got %v", allowed)
		}
	})
}

// TestLocalToolAllowlist_IgnoredWhenProjectLocalDisabled is the tools-side
// counterpart of the commands test above.
func TestLocalToolAllowlist_IgnoredWhenProjectLocalDisabled(t *testing.T) {
	base := time.Date(2026, 4, 26, 10, 0, 0, 0, time.UTC)
	projectDir := t.TempDir()
	writeProjectApprovalFixture(t, projectDir, base)

	t.Run("disabled", func(t *testing.T) {
		sandboxApprovalEnv(t)
		resetApprovalState(base)
		defer func() { nowFunc = time.Now }()
		t.Cleanup(func() { trust.SetProjectLocalDisabled(false) })
		trust.SetProjectLocalDisabled(true)

		t.Chdir(projectDir)

		allowed, err := LoadAllowedTools(false)
		if err != nil {
			t.Fatalf("LoadAllowedTools(false) error: %v", err)
		}
		if allowed["bash"] {
			t.Errorf("project-local tool entry must be ignored in safe mode, got %v", allowed)
		}

		allowed, err = LoadAllAllowedTools()
		if err != nil {
			t.Fatalf("LoadAllAllowedTools error: %v", err)
		}
		if allowed["bash"] {
			t.Errorf("project-local tool entry must not leak into LoadAllAllowedTools in safe mode, got %v", allowed)
		}
	})

	t.Run("enabled", func(t *testing.T) {
		sandboxApprovalEnv(t)
		resetApprovalState(base)
		defer func() { nowFunc = time.Now }()
		t.Cleanup(func() { trust.SetProjectLocalDisabled(false) })
		trust.SetProjectLocalDisabled(false)

		t.Chdir(projectDir)

		allowed, err := LoadAllowedTools(false)
		if err != nil {
			t.Fatalf("LoadAllowedTools(false) error: %v", err)
		}
		if !allowed["bash"] {
			t.Errorf("expected project-local tool entry to be allowed when project-local loading is enabled, got %v", allowed)
		}

		allowed, err = LoadAllAllowedTools()
		if err != nil {
			t.Fatalf("LoadAllAllowedTools error: %v", err)
		}
		if !allowed["bash"] {
			t.Errorf("expected project-local tool entry in LoadAllAllowedTools when enabled, got %v", allowed)
		}
	})
}

// TestGlobalAllowlistsSurviveProjectLocalDisabled pins that the gate must not
// swallow global state: with the switch off, the ~/.config/late allowlists are
// still visible and still allow their entries.
func TestGlobalAllowlistsSurviveProjectLocalDisabled(t *testing.T) {
	base := time.Date(2026, 4, 26, 10, 0, 0, 0, time.UTC)
	sandboxApprovalEnv(t)
	resetApprovalState(base)
	defer func() { nowFunc = time.Now }()
	t.Cleanup(func() { trust.SetProjectLocalDisabled(false) })
	writeGlobalApprovalFixture(t, base)

	// A project directory whose local allowlists would grant far more than the
	// global ones: proves the global result is not accidental.
	projectDir := t.TempDir()
	writeProjectApprovalFixture(t, projectDir, base)
	t.Chdir(projectDir)

	trust.SetProjectLocalDisabled(true)

	allowedCmds, err := LoadAllowedCommands(true)
	if err != nil {
		t.Fatalf("LoadAllowedCommands(true) error: %v", err)
	}
	if !allowedCmds["git status"]["--porcelain"] {
		t.Errorf("expected global command entry to stay allowed in safe mode, got %v", allowedCmds)
	}

	mergedCmds, err := LoadAllAllowedCommands()
	if err != nil {
		t.Fatalf("LoadAllAllowedCommands error: %v", err)
	}
	if !mergedCmds["git status"]["--porcelain"] {
		t.Errorf("expected global command entry in LoadAllAllowedCommands in safe mode, got %v", mergedCmds)
	}

	allowedTools, err := LoadAllowedTools(true)
	if err != nil {
		t.Fatalf("LoadAllowedTools(true) error: %v", err)
	}
	if !allowedTools["read_file"] {
		t.Errorf("expected global tool entry to stay allowed in safe mode, got %v", allowedTools)
	}

	mergedTools, err := LoadAllAllowedTools()
	if err != nil {
		t.Fatalf("LoadAllAllowedTools error: %v", err)
	}
	if !mergedTools["read_file"] {
		t.Errorf("expected global tool entry in LoadAllAllowedTools in safe mode, got %v", mergedTools)
	}
}

// writeTwoCommandApprovalFixture plants a project-local
// `.late/allowed_commands.json` with two distinct pre-existing valid entries.
func writeTwoCommandApprovalFixture(t *testing.T, dir string, base time.Time) {
	t.Helper()

	lateDir := filepath.Join(dir, ".late")
	if err := os.MkdirAll(lateDir, 0700); err != nil {
		t.Fatalf("failed to create project .late dir: %v", err)
	}

	cmdFile := persistedCommandsFile{
		Version: common.Version,
		Entries: map[string]persistedCommandEntry{
			"git log": {
				Flags:     []string{"--oneline"},
				SavedAt:   base.Format(time.RFC3339),
				ExpiresAt: base.Add(projectApprovalTTL).Format(time.RFC3339),
				Version:   common.Version,
			},
			"git status": {
				Flags:     []string{"--porcelain"},
				SavedAt:   base.Format(time.RFC3339),
				ExpiresAt: base.Add(projectApprovalTTL).Format(time.RFC3339),
				Version:   common.Version,
			},
		},
	}
	data, err := json.Marshal(cmdFile)
	if err != nil {
		t.Fatalf("failed to marshal two-command fixture: %v", err)
	}
	if err := os.WriteFile(filepath.Join(lateDir, "allowed_commands.json"), data, 0600); err != nil {
		t.Fatalf("failed to write two-command fixture: %v", err)
	}
}

// writeTwoToolApprovalFixture plants a project-local
// `.late/allowed_tools.json` with two distinct pre-existing valid entries.
func writeTwoToolApprovalFixture(t *testing.T, dir string, base time.Time) {
	t.Helper()

	lateDir := filepath.Join(dir, ".late")
	if err := os.MkdirAll(lateDir, 0700); err != nil {
		t.Fatalf("failed to create project .late dir: %v", err)
	}

	toolFile := persistedToolsFile{
		Version: common.Version,
		Entries: map[string]persistedToolEntry{
			"bash": {
				SavedAt:   base.Format(time.RFC3339),
				ExpiresAt: base.Add(projectApprovalTTL).Format(time.RFC3339),
				Version:   common.Version,
			},
			"read_file": {
				SavedAt:   base.Format(time.RFC3339),
				ExpiresAt: base.Add(projectApprovalTTL).Format(time.RFC3339),
				Version:   common.Version,
			},
		},
	}
	data, err := json.Marshal(toolFile)
	if err != nil {
		t.Fatalf("failed to marshal two-tool fixture: %v", err)
	}
	if err := os.WriteFile(filepath.Join(lateDir, "allowed_tools.json"), data, 0600); err != nil {
		t.Fatalf("failed to write two-tool fixture: %v", err)
	}
}

// TestSaveAllowedCommand_PreservesEntriesWhenProjectLocalDisabled is the
// regression test for the data-loss bug: in safe mode the writer seeded its
// rewrite through the gated loader, got an empty map back, and rewrote
// `.late/allowed_commands.json` containing only the newly-approved entry —
// silently destroying every previously recorded local entry. The writer must
// read through an ungated path so all entries survive.
func TestSaveAllowedCommand_PreservesEntriesWhenProjectLocalDisabled(t *testing.T) {
	base := time.Date(2026, 4, 26, 10, 0, 0, 0, time.UTC)
	projectDir := t.TempDir()
	writeTwoCommandApprovalFixture(t, projectDir, base)

	sandboxApprovalEnv(t)
	resetApprovalState(base)
	defer func() { nowFunc = time.Now }()
	t.Cleanup(func() { trust.SetProjectLocalDisabled(false) })
	trust.SetProjectLocalDisabled(true)

	t.Chdir(projectDir)

	// Approve a THIRD command with project scope in safe mode.
	if err := SaveAllowedCommand("ls -la", false); err != nil {
		t.Fatalf("SaveAllowedCommand error: %v", err)
	}

	// Sanity: the gated public read must still come back empty in safe mode.
	gated, err := LoadAllowedCommands(false)
	if err != nil {
		t.Fatalf("LoadAllowedCommands(false) error: %v", err)
	}
	if len(gated) != 0 {
		t.Errorf("gated read must stay empty in safe mode, got %v", gated)
	}

	// The file itself must now hold all THREE entries, read back ungated.
	raw, err := loadAllowedCommandsRaw(false)
	if err != nil {
		t.Fatalf("loadAllowedCommandsRaw(false) error: %v", err)
	}
	for _, cmd := range []string{"git log", "git status", "ls"} {
		if _, ok := raw[cmd]; !ok {
			t.Errorf("expected entry %q to survive SaveAllowedCommand in safe mode, got %v", cmd, raw)
		}
	}

	// The file must still be valid JSON with correct version and expiry fields.
	data, err := os.ReadFile(filepath.Join(projectDir, ".late", "allowed_commands.json"))
	if err != nil {
		t.Fatalf("failed to read rewritten allowlist file: %v", err)
	}
	var file persistedCommandsFile
	if err := json.Unmarshal(data, &file); err != nil {
		t.Fatalf("rewritten allowlist file is not valid JSON: %v", err)
	}
	if file.Version != common.Version {
		t.Errorf("expected file version %q, got %q", common.Version, file.Version)
	}
	for cmd, entry := range file.Entries {
		if entry.Version != common.Version {
			t.Errorf("entry %q: expected version %q, got %q", cmd, common.Version, entry.Version)
		}
		expiresAt, ok := parseRFC3339OrZero(entry.ExpiresAt)
		if !ok || expiresAt.IsZero() {
			t.Errorf("entry %q: expected a parseable non-zero expires_at, got %q", cmd, entry.ExpiresAt)
		}
		if strings.TrimSpace(entry.SavedAt) == "" {
			t.Errorf("entry %q: expected non-empty saved_at", cmd)
		}
	}
}

// TestSaveAllowedTool_PreservesEntriesWhenProjectLocalDisabled is the tools
// counterpart of the regression test above.
func TestSaveAllowedTool_PreservesEntriesWhenProjectLocalDisabled(t *testing.T) {
	base := time.Date(2026, 4, 26, 10, 0, 0, 0, time.UTC)
	projectDir := t.TempDir()
	writeTwoToolApprovalFixture(t, projectDir, base)

	sandboxApprovalEnv(t)
	resetApprovalState(base)
	defer func() { nowFunc = time.Now }()
	t.Cleanup(func() { trust.SetProjectLocalDisabled(false) })
	trust.SetProjectLocalDisabled(true)

	t.Chdir(projectDir)

	// Approve a THIRD tool with project scope in safe mode.
	if err := SaveAllowedTool("write_file", false); err != nil {
		t.Fatalf("SaveAllowedTool error: %v", err)
	}

	// Sanity: the gated public read must still come back empty in safe mode.
	gated, err := LoadAllowedTools(false)
	if err != nil {
		t.Fatalf("LoadAllowedTools(false) error: %v", err)
	}
	if len(gated) != 0 {
		t.Errorf("gated read must stay empty in safe mode, got %v", gated)
	}

	// The file itself must now hold all THREE entries, read back ungated.
	raw, err := loadAllowedToolsRaw(false)
	if err != nil {
		t.Fatalf("loadAllowedToolsRaw(false) error: %v", err)
	}
	for _, name := range []string{"bash", "read_file", "write_file"} {
		if !raw[name] {
			t.Errorf("expected tool %q to survive SaveAllowedTool in safe mode, got %v", name, raw)
		}
	}

	// The file must still be valid JSON with correct version and expiry fields.
	data, err := os.ReadFile(filepath.Join(projectDir, ".late", "allowed_tools.json"))
	if err != nil {
		t.Fatalf("failed to read rewritten allowlist file: %v", err)
	}
	var file persistedToolsFile
	if err := json.Unmarshal(data, &file); err != nil {
		t.Fatalf("rewritten allowlist file is not valid JSON: %v", err)
	}
	if file.Version != common.Version {
		t.Errorf("expected file version %q, got %q", common.Version, file.Version)
	}
	for name, entry := range file.Entries {
		if entry.Version != common.Version {
			t.Errorf("entry %q: expected version %q, got %q", name, common.Version, entry.Version)
		}
		expiresAt, ok := parseRFC3339OrZero(entry.ExpiresAt)
		if !ok || expiresAt.IsZero() {
			t.Errorf("entry %q: expected a parseable non-zero expires_at, got %q", name, entry.ExpiresAt)
		}
		if strings.TrimSpace(entry.SavedAt) == "" {
			t.Errorf("entry %q: expected non-empty saved_at", name)
		}
	}
}

func TestRequiresConfirmationIgnoringAllowList(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX commands")
	}
	t.Chdir(t.TempDir())
	sandboxApprovalEnv(t)
	if err := SaveAllowedCommand("touch saved.txt", false); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		args           string
		normal, strict bool
	}{
		{`{"command":"ls"}`, false, false},
		{`{"command":"touch saved.txt"}`, false, true},
		{`{"command":"rm x"}`, true, true},
		{`not json`, true, true},
	} {
		sh := &ShellTool{}
		if got := sh.RequiresConfirmation([]byte(tc.args)); got != tc.normal {
			t.Errorf("%s: RequiresConfirmation = %t", tc.args, got)
		}
		if got := sh.RequiresConfirmationIgnoringAllowList([]byte(tc.args)); got != tc.strict {
			t.Errorf("%s: ignoring allowlist = %t", tc.args, got)
		}
	}
}
