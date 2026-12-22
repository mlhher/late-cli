package subagent

import (
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"late/internal/trust"
)

func TestBuiltInSpecs(t *testing.T) {
	specs, err := BuiltInSpecs()
	if err != nil {
		t.Fatalf("BuiltInSpecs() error = %v", err)
	}
	if len(specs) < 2 {
		t.Fatalf("expected at least 2 built-in specs, got %d", len(specs))
	}
	byName := make(map[string]Spec, len(specs))
	for _, s := range specs {
		byName[s.Name] = s
		if !s.BuiltIn || s.Source != SourceBuiltIn {
			t.Errorf("built-in spec %q missing BuiltIn/SourceBuiltIn markers: %+v", s.Name, s)
		}
		if !s.Async {
			t.Errorf("built-in spec %q expected async=true", s.Name)
		}
		if strings.TrimSpace(s.SystemPrompt) == "" {
			t.Errorf("built-in spec %q has empty SystemPrompt", s.Name)
		}
	}
	if _, ok := byName["coder"]; !ok {
		t.Errorf("missing built-in 'coder'")
	}
	if _, ok := byName["researcher"]; !ok {
		t.Errorf("missing built-in 'researcher'")
	}
	if !byName["coder"].AllowsTool("write_file", "builtin") {
		t.Errorf("coder must allow write_file")
	}
	if byName["researcher"].AllowsTool("write_file", "builtin") {
		t.Errorf("researcher must NOT allow write_file")
	}
	if !byName["coder"].AllowsTool("playwright__click", "mcp") {
		t.Errorf("coder must allow mcp:* tools")
	}
}

func TestParseMarkdown(t *testing.T) {
	t.Run("valid minimal with fallback name and default tools", func(t *testing.T) {
		md := "---\ndescription: Audits diffs.\n---\n\nCheck code carefully.\n"
		spec, err := ParseMarkdown([]byte(md), "reviewer")
		if err != nil {
			t.Fatalf("ParseMarkdown() error = %v", err)
		}
		if spec.Name != "reviewer" {
			t.Errorf("Name = %q, want reviewer", spec.Name)
		}
		if !spec.Async {
			t.Errorf("Async = false, want true by default")
		}
		if spec.ToolsSpecified {
			t.Errorf("ToolsSpecified = true, want false when omitted")
		}
		if !spec.AllowsTool("read_file", "builtin") {
			t.Errorf("omitted tools should allow read_file")
		}
		if spec.AllowsTool("bash", "builtin") || spec.AllowsTool("write_file", "builtin") {
			t.Errorf("omitted tools should NOT allow bash or write_file")
		}
		if spec.SystemPrompt != "Check code carefully." {
			t.Errorf("SystemPrompt = %q", spec.SystemPrompt)
		}
	})

	t.Run("explicit empty tools grants zero tools", func(t *testing.T) {
		md := "---\nname: pure-thinker\ndescription: Pure reasoning.\ntools: []\nasync: false\nmax_turns: 25\nmodel: fast\n---\n\nThink only.\n"
		spec, err := ParseMarkdown([]byte(md), "ignored")
		if err != nil {
			t.Fatalf("ParseMarkdown() error = %v", err)
		}
		if !spec.ToolsSpecified {
			t.Fatalf("expected ToolsSpecified = true for tools: []")
		}
		if len(spec.Tools) != 0 {
			t.Fatalf("expected 0 tools, got %v", spec.Tools)
		}
		if spec.AllowsTool("read_file", "builtin") {
			t.Errorf("tools: [] must not allow read_file")
		}
		if spec.Async {
			t.Errorf("expected Async = false")
		}
		if spec.MaxTurns != 25 || spec.Model != "fast" {
			t.Errorf("MaxTurns=%d Model=%q", spec.MaxTurns, spec.Model)
		}
	})

	t.Run("allowed_tools fallback alias and CRLF", func(t *testing.T) {
		md := "---\r\nname: qa\r\ndescription: QA checks\r\nallowed_tools:\r\n  - read_file\r\n  - bash\r\n---\r\n\r\nRun tests.\r\n"
		spec, err := ParseMarkdown([]byte(md), "qa")
		if err != nil {
			t.Fatalf("ParseMarkdown() error = %v", err)
		}
		if !spec.AllowsTool("bash", "builtin") {
			t.Errorf("expected allowed_tools alias to grant bash")
		}
	})

	t.Run("rejects both tools and allowed_tools", func(t *testing.T) {
		md := "---\nname: both\ndescription: Bad\ntools: [read_file]\nallowed_tools: [bash]\n---\n\nPrompt.\n"
		if _, err := ParseMarkdown([]byte(md), "both"); err == nil {
			t.Fatalf("expected error when both tools and allowed_tools specified")
		}
	})

	t.Run("rejects negative max_turns", func(t *testing.T) {
		md := "---\nname: neg\ndescription: Bad\nmax_turns: -1\n---\n\nPrompt.\n"
		if _, err := ParseMarkdown([]byte(md), "neg"); err == nil {
			t.Fatalf("expected error for negative max_turns")
		}
	})

	t.Run("disabled allows omitting description and body", func(t *testing.T) {
		md := "---\nname: my-plugin__helper\ndisabled: true\n---\n"
		spec, err := ParseMarkdown([]byte(md), "ignored")
		if err != nil {
			t.Fatalf("expected disabled stub to parse cleanly, got %v", err)
		}
		if !spec.Disabled || spec.Name != "my-plugin__helper" {
			t.Errorf("unexpected disabled spec: %+v", spec)
		}
	})

	t.Run("rejects missing description or body when enabled", func(t *testing.T) {
		if _, err := ParseMarkdown([]byte("---\nname: nodesc\n---\nBody\n"), "nodesc"); err == nil {
			t.Errorf("expected error for missing description")
		}
		if _, err := ParseMarkdown([]byte("---\nname: nobody\ndescription: Has desc\n---\n\n"), "nobody"); err == nil {
			t.Errorf("expected error for empty body")
		}
		if _, err := ParseMarkdown([]byte("no frontmatter"), "nofm"); err == nil {
			t.Errorf("expected error for missing frontmatter")
		}
	})
}

func TestValidateName(t *testing.T) {
	valid := []string{"reviewer", "doc_writer", "plugin__tool-1", "a", strings.Repeat("a", 48)}
	for _, name := range valid {
		if err := ValidateName(name); err != nil {
			t.Errorf("ValidateName(%q) unexpected error: %v", name, err)
		}
	}

	invalid := []string{
		"",
		"Reviewer",
		"has space",
		"-starts-dash",
		"bad/slash",
		"bad:colon",
		strings.Repeat("a", 49),
		"orchestrator",
		"main",
		"subagent",
		"default",
		"my-subagent-foo",
	}
	for _, name := range invalid {
		if err := ValidateName(name); err == nil {
			t.Errorf("ValidateName(%q) expected error, got nil", name)
		}
	}
}

func TestAllowsToolMatrix(t *testing.T) {
	cases := []struct {
		name      string
		spec      Spec
		tool      string
		origin    string
		wantAllow bool
	}{
		{
			name:      "wildcard allows normal builtin",
			spec:      Spec{Tools: []string{"*"}, ToolsSpecified: true},
			tool:      "bash",
			origin:    "builtin",
			wantAllow: true,
		},
		{
			name:      "hard blocked tools never allowed even with wildcard",
			spec:      Spec{Tools: []string{"*"}, ToolsSpecified: true},
			tool:      "spawn_subagents",
			origin:    "builtin",
			wantAllow: false,
		},
		{
			name:      "create_todos hard blocked even with wildcard",
			spec:      Spec{Tools: []string{"*"}, ToolsSpecified: true},
			tool:      "create_todos",
			origin:    "builtin",
			wantAllow: false,
		},
		{
			name:      "disallowed_tools overrides wildcard",
			spec:      Spec{Tools: []string{"*"}, ToolsSpecified: true, DisallowedTools: []string{"write_file", "bash"}},
			tool:      "bash",
			origin:    "builtin",
			wantAllow: false,
		},
		{
			name:      "mcp prefix glob matches only mcp origin",
			spec:      Spec{Tools: []string{"mcp:playwright__*"}, ToolsSpecified: true},
			tool:      "playwright__click",
			origin:    "mcp",
			wantAllow: true,
		},
		{
			name:      "mcp prefix rejects non-mcp origin with same tool name",
			spec:      Spec{Tools: []string{"mcp:playwright__*"}, ToolsSpecified: true},
			tool:      "playwright__click",
			origin:    "plugin",
			wantAllow: false,
		},
		{
			name:      "plugin:* and external:* match respective origins",
			spec:      Spec{Tools: []string{"plugin:*", "external:gofmt"}, ToolsSpecified: true},
			tool:      "demo__greet",
			origin:    "plugin",
			wantAllow: true,
		},
		{
			name:      "skills shorthand matches skill tools",
			spec:      Spec{Tools: []string{"skills"}, ToolsSpecified: true},
			tool:      "activate_skill",
			origin:    "skill",
			wantAllow: true,
		},
		{
			name:      "search_tool legacy alias matches search_content and find_files",
			spec:      Spec{Tools: []string{"search_tool"}, ToolsSpecified: true},
			tool:      "search_content",
			origin:    "builtin",
			wantAllow: true,
		},
		{
			name:      "bare glob matches tool name",
			spec:      Spec{Tools: []string{"github__*"}, ToolsSpecified: true},
			tool:      "github__get_pr",
			origin:    "mcp",
			wantAllow: true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := tc.spec.AllowsTool(tc.tool, tc.origin); got != tc.wantAllow {
				t.Errorf("AllowsTool(%q, %q) = %v, want %v", tc.tool, tc.origin, got, tc.wantAllow)
			}
		})
	}
}

func TestLoadLayeredPrecedenceAndBuiltInProtection(t *testing.T) {
	builtIns, err := BuiltInSpecs()
	if err != nil {
		t.Fatalf("BuiltInSpecs() error = %v", err)
	}

	userDir := t.TempDir()
	projDir := t.TempDir()

	// User defines 'reviewer', 'personal', tries to override 'coder', and adds a broken file.
	writeFile(t, filepath.Join(userDir, "reviewer.md"), "---\ndescription: User reviewer\ntools: [read_file]\n---\n\nUser prompt.\n")
	writeFile(t, filepath.Join(userDir, "personal.md"), "---\ndescription: Personal helper\n---\n\nPersonal prompt.\n")
	writeFile(t, filepath.Join(userDir, "coder.md"), "---\ndescription: Hijacked coder\ntools: []\n---\n\nBad.\n")
	writeFile(t, filepath.Join(userDir, "broken.md"), "not valid frontmatter")
	writeFile(t, filepath.Join(userDir, ".hidden.md"), "---\ndescription: Ignored\n---\n\nIgnored.\n")

	// Project overrides 'reviewer', disables 'personal', tries to disable 'researcher', and adds 'migrator'.
	writeFile(t, filepath.Join(projDir, "reviewer.md"), "---\ndescription: Project reviewer\ntools: [read_file, \"mcp:*\"]\nmodel: missing-model\n---\n\nProject prompt.\n")
	writeFile(t, filepath.Join(projDir, "personal.md"), "---\ndisabled: true\n---\n")
	writeFile(t, filepath.Join(projDir, "researcher.md"), "---\ndisabled: true\n---\n")
	writeFile(t, filepath.Join(projDir, "migrator.md"), "---\ndescription: Runs DB migrations\nasync: false\ntools: [read_file, read_flie]\n---\n\nMigrate carefully.\n")

	// Duplicate name in same directory.
	writeFile(t, filepath.Join(projDir, "dup-a.md"), "---\nname: dup\ndescription: First\n---\n\nFirst.\n")
	writeFile(t, filepath.Join(projDir, "dup-b.md"), "---\nname: dup\ndescription: Second\n---\n\nSecond.\n")

	reg, warnings := Load(LoadOptions{
		BuiltIns:       builtIns,
		UserDir:        userDir,
		ProjectDirs:    []string{projDir},
		KnownModelRefs: map[string]bool{"fast": true},
	})

	// Built-ins remain intact and first in All().
	all := reg.All()
	if len(all) < 2 || !all[0].BuiltIn || !all[1].BuiltIn {
		t.Fatalf("expected built-ins first in All(), got %+v", all)
	}
	coder, ok := reg.Get("coder")
	if !ok || !coder.BuiltIn || coder.Description == "Hijacked coder" {
		t.Errorf("coder was hijacked or missing: %+v", coder)
	}
	if _, ok := reg.Get("researcher"); !ok {
		t.Errorf("researcher must remain active")
	}

	// Project overrode user for reviewer.
	rev, ok := reg.Get("reviewer")
	if !ok || rev.Source != SourceProject || rev.Description != "Project reviewer" {
		t.Errorf("expected project reviewer override, got %+v", rev)
	}

	// Personal was disabled in project.
	if _, ok := reg.Get("personal"); ok {
		t.Errorf("expected personal subagent to be disabled by project file")
	}

	// Duplicate kept earlier file (dup-a.md).
	dup, ok := reg.Get("dup")
	if !ok || dup.Description != "First" {
		t.Errorf("expected first duplicate entry to win, got %+v", dup)
	}

	// FormatOrchestratorSection lists sync/async cleanly.
	section := reg.FormatOrchestratorSection()
	if !strings.Contains(section, "- `migrator` (sync): Runs DB migrations") {
		t.Errorf("unexpected orchestrator section:\n%s", section)
	}

	// Verify expected warnings were recorded.
	var joined []string
	for _, w := range warnings {
		joined = append(joined, w.Message)
	}
	allWarnText := strings.Join(joined, "\n")
	for _, want := range []string{
		`cannot override or disable built-in subagent "coder"`,
		`cannot override or disable built-in subagent "researcher"`,
		`duplicate subagent name "dup"`,
		`unknown tool "read_flie"`,
		`unknown model "missing-model"`,
		"frontmatter",
	} {
		if !strings.Contains(allWarnText, want) {
			t.Errorf("expected warning containing %q in:\n%s", want, allWarnText)
		}
	}
}

func TestResolveProjectSubagentsDirsDeduplicatesRoot(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not available")
	}
	repoDir := t.TempDir()
	cmd := exec.Command("git", "init")
	cmd.Dir = repoDir
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git init failed: %v\n%s", err, out)
	}

	subDir := filepath.Join(repoDir, "nested", "pkg")
	if err := os.MkdirAll(subDir, 0o755); err != nil {
		t.Fatal(err)
	}

	resolved, err := filepath.EvalSymlinks(repoDir)
	if err != nil {
		t.Fatal(err)
	}
	shared := filepath.Join(resolved, ".late", "subagents")

	// The repo root has one directory, also when it is reached through a symlink.
	roots := []string{repoDir}
	link := filepath.Join(t.TempDir(), "link")
	if err := os.Symlink(repoDir, link); err == nil {
		roots = append(roots, link)
	}
	for _, root := range roots {
		if got := ResolveProjectSubagentsDirs(root); len(got) != 1 || got[0] != shared {
			t.Errorf("dirs at %s = %v, want [%s]", root, got, shared)
		}
	}

	// Inside a nested folder: the repo root first, then the folder itself.
	want := []string{shared, filepath.Join(subDir, ".late", "subagents")}
	if got := ResolveProjectSubagentsDirs(subDir); !slices.Equal(got, want) {
		t.Errorf("dirs in a nested folder = %v, want %v", got, want)
	}
}

func writeFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

// TestDiscoverDefaultProjectSubagentsFollowTrustGate pins that project-local
// subagents are skipped while project-local loading is disabled (safe mode)
// and loaded again once it is enabled; built-ins load either way.
func TestDiscoverDefaultProjectSubagentsFollowTrustGate(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, ".config"))
	t.Setenv("APPDATA", filepath.Join(home, "AppData"))

	projectDir := t.TempDir()
	subagentsDir := filepath.Join(projectDir, ".late", "subagents")
	if err := os.MkdirAll(subagentsDir, 0o755); err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(subagentsDir, "proj-agent.md"), TemplateMarkdown("proj-agent"))

	t.Cleanup(func() { trust.SetProjectLocalDisabled(false) })

	trust.SetProjectLocalDisabled(true)
	reg, _ := DiscoverDefault(projectDir, nil, nil)
	if _, ok := reg.Get("proj-agent"); ok {
		t.Errorf("project subagent must not be loaded while project-local loading is disabled")
	}
	if _, ok := reg.Get("coder"); !ok {
		t.Errorf("built-in coder must load in safe mode")
	}

	trust.SetProjectLocalDisabled(false)
	reg, _ = DiscoverDefault(projectDir, nil, nil)
	if _, ok := reg.Get("proj-agent"); !ok {
		t.Errorf("project subagent must be loaded when project-local loading is enabled")
	}
}

// TestDiscoverDefaultRepoRootSubagentsRequireRootTrust pins that, started in
// a subfolder, the git repo root's subagents load only when the repo root
// itself is a trusted folder (trust is per folder, and the startup gate only
// asked about the current one); otherwise they are skipped with a warning.
func TestDiscoverDefaultRepoRootSubagentsRequireRootTrust(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not available")
	}
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, ".config"))
	t.Setenv("APPDATA", filepath.Join(home, "AppData"))
	t.Cleanup(func() { trust.SetProjectLocalDisabled(false) })
	trust.SetProjectLocalDisabled(false)

	repoDir := t.TempDir()
	cmd := exec.Command("git", "init")
	cmd.Dir = repoDir
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git init failed: %v\n%s", err, out)
	}
	rootSubagents := filepath.Join(repoDir, ".late", "subagents")
	if err := os.MkdirAll(rootSubagents, 0o755); err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(rootSubagents, "root-agent.md"), TemplateMarkdown("root-agent"))

	subDir := filepath.Join(repoDir, "nested", "pkg")
	if err := os.MkdirAll(subDir, 0o755); err != nil {
		t.Fatal(err)
	}

	t.Run("subfolder with untrusted root skips root subagents and warns", func(t *testing.T) {
		reg, warnings := DiscoverDefault(subDir, nil, nil)
		if _, ok := reg.Get("root-agent"); ok {
			t.Errorf("root subagent must not load while the repo root is untrusted")
		}
		found := false
		for _, w := range warnings {
			if strings.Contains(w.Message, "is not a trusted folder") {
				found = true
			}
		}
		if !found {
			t.Errorf("expected a warning naming the untrusted repo root, got %+v", warnings)
		}
	})

	t.Run("started at the root, its subagents load (covered by the startup gate)", func(t *testing.T) {
		reg, _ := DiscoverDefault(repoDir, nil, nil)
		if _, ok := reg.Get("root-agent"); !ok {
			t.Errorf("root subagent must load when started at the repo root")
		}
	})

	t.Run("subfolder with trusted root loads root subagents", func(t *testing.T) {
		storePath, err := trust.StorePath()
		if err != nil {
			t.Fatal(err)
		}
		if err := trust.Trust(storePath, repoDir); err != nil {
			t.Fatal(err)
		}
		reg, warnings := DiscoverDefault(subDir, nil, nil)
		if _, ok := reg.Get("root-agent"); !ok {
			t.Errorf("root subagent must load once the repo root is trusted; warnings: %+v", warnings)
		}
	})
}
