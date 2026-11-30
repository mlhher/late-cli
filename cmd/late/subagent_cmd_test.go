package main

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	appconfig "late/internal/config"
)

func setupSubagentTestEnv(t *testing.T) (userCfgHome string, projectDir string) {
	t.Helper()
	userCfgHome = t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", userCfgHome)
	t.Setenv("HOME", userCfgHome)
	t.Setenv("APPDATA", userCfgHome)

	projectDir = t.TempDir()
	return userCfgHome, projectDir
}

func TestSubagentCommand_ListAndShow(t *testing.T) {
	_, projDir := setupSubagentTestEnv(t)

	projSubDir := filepath.Join(projDir, ".late", "subagents")
	if err := os.MkdirAll(projSubDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(projSubDir, "reviewer.md"), []byte("---\ndescription: Audits diffs.\ntools: [read_file]\nasync: false\nmodel: fast\n---\n\nCheck diffs carefully.\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	cfg := &appconfig.Config{
		Models: []appconfig.ModelSetting{
			{ID: "fast", URL: "https://fast.example/v1", Model: "qwen-fast"},
		},
	}

	// list
	var stdout, stderr bytes.Buffer
	code := runSubagentCommand([]string{"list"}, cfg, projDir, &stdout, &stderr)
	if code != 0 {
		t.Fatalf("list exit code = %d, stderr = %s", code, stderr.String())
	}
	out := stdout.String()
	for _, want := range []string{"NAME", "coder", "researcher", "reviewer", "built-in", "project", "qwen-fast"} {
		if !strings.Contains(out, want) {
			t.Errorf("list output missing %q:\n%s", want, out)
		}
	}

	// show coder
	stdout.Reset()
	stderr.Reset()
	code = runSubagentCommand([]string{"show", "coder"}, cfg, projDir, &stdout, &stderr)
	if code != 0 {
		t.Fatalf("show coder exit code = %d, stderr = %s", code, stderr.String())
	}
	if !strings.Contains(stdout.String(), "Name:        coder") || !strings.Contains(stdout.String(), "Coding Subagent") {
		t.Errorf("unexpected show coder output:\n%s", stdout.String())
	}

	// show missing
	stdout.Reset()
	stderr.Reset()
	code = runSubagentCommand([]string{"show", "does-not-exist"}, cfg, projDir, &stdout, &stderr)
	if code != 1 {
		t.Fatalf("show missing exit code = %d, want 1", code)
	}
}

func TestSubagentCommand_Init(t *testing.T) {
	_, projDir := setupSubagentTestEnv(t)

	// Init in user scope
	var stdout, stderr bytes.Buffer
	code := runSubagentCommand([]string{"init", "qa-runner"}, nil, projDir, &stdout, &stderr)
	if code != 0 {
		t.Fatalf("user init exit code = %d, stderr = %s", code, stderr.String())
	}
	if !strings.Contains(stdout.String(), "qa-runner.md") {
		t.Errorf("expected created path in stdout, got: %s", stdout.String())
	}

	// Duplicate init fails instead of overwriting
	stdout.Reset()
	stderr.Reset()
	code = runSubagentCommand([]string{"init", "qa-runner"}, nil, projDir, &stdout, &stderr)
	if code != 1 || !strings.Contains(stderr.String(), "already exists") {
		t.Fatalf("expected duplicate init to fail, code=%d stderr=%s", code, stderr.String())
	}

	// Init in project scope
	stdout.Reset()
	stderr.Reset()
	code = runSubagentCommand([]string{"init", "--project", "reviewer"}, nil, projDir, &stdout, &stderr)
	if code != 0 {
		t.Fatalf("project init exit code = %d, stderr = %s", code, stderr.String())
	}
	createdProj := filepath.Join(projDir, ".late", "subagents", "reviewer.md")
	if _, err := os.Stat(createdProj); err != nil {
		t.Fatalf("expected project template at %s: %v", createdProj, err)
	}

	// Rejects reserved built-in name
	stdout.Reset()
	stderr.Reset()
	code = runSubagentCommand([]string{"init", "coder"}, nil, projDir, &stdout, &stderr)
	if code != 1 || !strings.Contains(stderr.String(), "reserved") {
		t.Fatalf("expected reserved built-in rejection, code=%d stderr=%s", code, stderr.String())
	}
}

func TestSubagentCommand_Validate(t *testing.T) {
	_, projDir := setupSubagentTestEnv(t)

	projSubDir := filepath.Join(projDir, ".late", "subagents")
	if err := os.MkdirAll(projSubDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(projSubDir, "reviewer.md"), []byte("---\ndescription: Audits diffs.\ntools: [read_file]\n---\n\nCheck diffs.\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	var stdout, stderr bytes.Buffer
	code := runSubagentCommand([]string{"validate"}, &appconfig.Config{}, projDir, &stdout, &stderr)
	if code != 0 {
		t.Fatalf("clean validate exit code = %d, stderr = %s", code, stderr.String())
	}

	// Add broken file -> validate fails with exit 1
	if err := os.WriteFile(filepath.Join(projSubDir, "broken.md"), []byte("no frontmatter"), 0o644); err != nil {
		t.Fatal(err)
	}
	stdout.Reset()
	stderr.Reset()
	code = runSubagentCommand([]string{"validate"}, &appconfig.Config{}, projDir, &stdout, &stderr)
	if code != 1 || !strings.Contains(stderr.String(), "[ERROR]") {
		t.Fatalf("broken validate expected code=1 with [ERROR], got code=%d stderr=%s", code, stderr.String())
	}

	// Replace broken file with reserved built-in override -> validate fails with exit 1
	_ = os.Remove(filepath.Join(projSubDir, "broken.md"))
	if err := os.WriteFile(filepath.Join(projSubDir, "coder.md"), []byte("---\ndescription: Hijack\n---\n\nBad.\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	stdout.Reset()
	stderr.Reset()
	code = runSubagentCommand([]string{"validate"}, &appconfig.Config{}, projDir, &stdout, &stderr)
	if code != 1 || !strings.Contains(stderr.String(), "cannot override") {
		t.Fatalf("reserved override expected code=1, got code=%d stderr=%s", code, stderr.String())
	}
}
