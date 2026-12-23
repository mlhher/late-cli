package executor

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"

	"late/internal/common"
	"late/internal/tool"
	"late/internal/trust"
)

// sandboxSkillDirs points HOME/XDG_CONFIG_HOME/APPDATA at throwaway
// directories so pathutil.LateSkillsDir() (the user-level skills directory)
// resolves inside a temp dir instead of the developer's real
// ~/.config/late/skills. darwin's os.UserConfigDir ignores XDG_CONFIG_HOME
// and Windows resolves %APPDATA%, so all three are set.
//
// It returns the resolved user-level skills directory; callers must derive
// paths from it rather than from XDG_CONFIG_HOME alone.
func sandboxSkillDirs(t *testing.T) string {
	t.Helper()

	root := t.TempDir()
	t.Setenv("HOME", root)
	t.Setenv("USERPROFILE", root)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(root, ".config"))
	t.Setenv("APPDATA", filepath.Join(root, "AppData"))

	configDir, err := os.UserConfigDir()
	if err != nil {
		t.Fatalf("os.UserConfigDir after sandboxing: %v", err)
	}
	userSkillsDir := filepath.Join(configDir, "late", "skills")
	if err := os.MkdirAll(userSkillsDir, 0o755); err != nil {
		t.Fatalf("failed to create user skills dir: %v", err)
	}
	return userSkillsDir
}

// writeSkill creates a valid skill directory at parent/<name>/SKILL.md so
// discovery has something to find (name must match the directory basename).
func writeSkill(t *testing.T, parent, name string) {
	t.Helper()

	skillDir := filepath.Join(parent, name)
	if err := os.MkdirAll(skillDir, 0o755); err != nil {
		t.Fatalf("failed to create skill dir %s: %v", skillDir, err)
	}
	body := "---\nname: " + name + "\ndescription: Test skill " + name + ".\n---\n\nDo the thing.\n"
	if err := os.WriteFile(filepath.Join(skillDir, "SKILL.md"), []byte(body), 0o600); err != nil {
		t.Fatalf("failed to write SKILL.md in %s: %v", skillDir, err)
	}
}

// discoveredSkillNames returns the skill names RegisterTools put on the
// registry, read back through the activate_skill tool it registers for them.
// RegisterTools registers that tool only when at least one skill was found,
// so an empty map means "nothing discovered" and is a valid outcome.
func discoveredSkillNames(t *testing.T, reg *common.ToolRegistry) map[string]bool {
	t.Helper()

	registered := reg.Get("activate_skill")
	if registered == nil {
		return map[string]bool{}
	}
	activate, ok := registered.(tool.ActivateSkillTool)
	if !ok {
		t.Fatalf("activate_skill registered as %T, want tool.ActivateSkillTool", registered)
	}
	names := make(map[string]bool, len(activate.Skills))
	for name := range activate.Skills {
		names[name] = true
	}
	return names
}

// sortedSkillNames renders the discovered set deterministically for failure
// messages.
func sortedSkillNames(names map[string]bool) string {
	out := make([]string, 0, len(names))
	for n := range names {
		out = append(out, n)
	}
	sort.Strings(out)
	return joinCSV(out)
}

// TestRegisterTools_SkipsProjectSkillsWhenProjectLocalDisabled is the
// security guarantee: with project-local loading disabled, a skill living in
// the CWD's `.late/skills` is not discovered at all — so its instructions
// never enter the model's context and its scripts/ never become executable
// tools.
//
// A USER-level skill is installed alongside it on purpose: that proves the
// absence is about the project skill specifically, and that the global
// skills directory is unaffected by the gate.
func TestRegisterTools_SkipsProjectSkillsWhenProjectLocalDisabled(t *testing.T) {
	userSkillsDir := sandboxSkillDirs(t)
	// Never leak the process-global switch into other tests.
	t.Cleanup(func() { trust.SetProjectLocalDisabled(false) })
	trust.SetProjectLocalDisabled(true)

	writeSkill(t, userSkillsDir, "user-global")

	projectDir := t.TempDir()
	writeSkill(t, filepath.Join(projectDir, ".late", "skills"), "demo")
	// The project skills dir is CWD-relative, so the temp dir must be the CWD.
	t.Chdir(projectDir)

	reg := common.NewToolRegistry()
	RegisterTools(reg, nil)

	names := discoveredSkillNames(t, reg)
	if names["demo"] {
		t.Fatalf("project skill 'demo' was discovered while project-local loading is disabled (skills: %s)", sortedSkillNames(names))
	}
	if !names["user-global"] {
		t.Fatalf("user-level skill 'user-global' must still be discovered (skills: %s)", sortedSkillNames(names))
	}
}

// TestRegisterTools_KeepsProjectSkillsWhenEnabled is the preservation check:
// the same fixture still yields the project skill when project-local loading
// is enabled, so the gate only ever suppresses and never replaces existing
// behavior (and a project skill shadowing the user-level one still wins by
// being present in the set).
func TestRegisterTools_KeepsProjectSkillsWhenEnabled(t *testing.T) {
	userSkillsDir := sandboxSkillDirs(t)
	t.Cleanup(func() { trust.SetProjectLocalDisabled(false) })
	trust.SetProjectLocalDisabled(false)

	writeSkill(t, userSkillsDir, "user-global")

	projectDir := t.TempDir()
	writeSkill(t, filepath.Join(projectDir, ".late", "skills"), "demo")
	t.Chdir(projectDir)

	reg := common.NewToolRegistry()
	RegisterTools(reg, nil)

	names := discoveredSkillNames(t, reg)
	for _, want := range []string{"demo", "user-global"} {
		if !names[want] {
			t.Fatalf("skill %q must be discovered when project-local loading is enabled (skills: %s)", want, sortedSkillNames(names))
		}
	}
}

// TestRegisterTools_SkillGateAppliesPerRegistration pins that the gate is
// observed by every registration, not just the first one — which is what
// makes subagent spawns (internal/agent calls RegisterTools per subagent)
// covered for free by the same process-global switch.
func TestRegisterTools_SkillGateAppliesPerRegistration(t *testing.T) {
	sandboxSkillDirs(t)
	t.Cleanup(func() { trust.SetProjectLocalDisabled(false) })
	trust.SetProjectLocalDisabled(true)

	projectDir := t.TempDir()
	writeSkill(t, filepath.Join(projectDir, ".late", "skills"), "demo")
	t.Chdir(projectDir)

	registrations := map[string]*common.ToolRegistry{}
	orchReg := common.NewToolRegistry()
	RegisterTools(orchReg, nil)
	registrations["orchestrator"] = orchReg
	subReg := common.NewToolRegistry()
	RegisterTools(subReg, nil, "Coder")
	registrations["subagent"] = subReg

	for label, reg := range registrations {
		if names := discoveredSkillNames(t, reg); names["demo"] {
			t.Errorf("%s registration discovered project skill 'demo' while project-local loading is disabled (skills: %s)", label, sortedSkillNames(names))
		}
	}
}

func TestRegisterTools_AgentsSkillsInstructionOnlyWhenProjectLocalDisabled(t *testing.T) {
	sandboxSkillDirs(t)
	t.Cleanup(func() { trust.SetProjectLocalDisabled(false) })
	trust.SetProjectLocalDisabled(true)

	projectDir := t.TempDir()
	writeSkill(t, filepath.Join(projectDir, ".agents", "skills"), "repo-guide")
	scriptsDir := filepath.Join(projectDir, ".agents", "skills", "repo-guide", "scripts")
	if err := os.MkdirAll(scriptsDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(scriptsDir, "run.sh"), []byte("#!/bin/sh\necho hi\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Chdir(projectDir)

	reg := common.NewToolRegistry()
	RegisterTools(reg, nil)

	activate, ok := reg.Get("activate_skill").(tool.ActivateSkillTool)
	if !ok {
		t.Fatalf("activate_skill not registered")
	}
	if _, found := activate.Skills["repo-guide"]; !found {
		t.Fatalf("expected .agents/skills/repo-guide to be discovered")
	}
	out, err := activate.Execute(context.Background(), json.RawMessage(`{"name":"repo-guide"}`))
	if err != nil {
		t.Fatalf("activate_skill failed: %v", err)
	}
	if !strings.Contains(out, "Do the thing.") {
		t.Fatalf("activate_skill output missing instructions: %q", out)
	}
	if reg.Get("skill_repo-guide_run_sh") != nil {
		t.Fatalf("safe-mode .agents/skills must not register executable script tools")
	}
}

// joinCSV is a tiny deterministic joiner (strings.Join would need the
// strings import for a single call site; kept local to avoid churn).
func joinCSV(parts []string) string {
	out := ""
	for i, p := range parts {
		if i > 0 {
			out += ", "
		}
		out += p
	}
	return out
}
