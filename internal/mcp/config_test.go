package mcp

import (
	"os"
	"path/filepath"
	"testing"

	"late/internal/common"
	"late/internal/trust"
)

// ---------------------------------------------------------------------------
// ExpandEnvVars
// ---------------------------------------------------------------------------

func TestExpandEnvVars_NoVars(t *testing.T) {
	input := "plain-string-without-vars"
	result := ExpandEnvVars(input)
	if result != input {
		t.Errorf("expected %q, got %q", input, result)
	}
}

func TestExpandEnvVars_EmptyString(t *testing.T) {
	result := ExpandEnvVars("")
	if result != "" {
		t.Errorf("expected empty string, got %q", result)
	}
}

func TestExpandEnvVars_BasicExpansion(t *testing.T) {
	os.Setenv("TEST_MCP_KEY", "my-secret-value")
	defer os.Unsetenv("TEST_MCP_KEY")

	result := ExpandEnvVars("${TEST_MCP_KEY}")
	if result != "my-secret-value" {
		t.Errorf("expected 'my-secret-value', got %q", result)
	}
}

func TestExpandEnvVars_MultipleVars(t *testing.T) {
	os.Setenv("TEST_HOST", "localhost")
	os.Setenv("TEST_PORT", "9931")
	defer os.Unsetenv("TEST_HOST")
	defer os.Unsetenv("TEST_PORT")

	result := ExpandEnvVars("http://${TEST_HOST}:${TEST_PORT}/api")
	if result != "http://localhost:9931/api" {
		t.Errorf("expected 'http://localhost:9931/api', got %q", result)
	}
}

func TestExpandEnvVars_MissingVar(t *testing.T) {
	// Unset to ensure it's missing
	os.Unsetenv("TEST_MISSING_VAR")

	result := ExpandEnvVars("prefix-${TEST_MISSING_VAR}-suffix")
	if result != "prefix--suffix" {
		t.Errorf("expected 'prefix--suffix', got %q", result)
	}
}

func TestExpandEnvVars_MixedWithStaticText(t *testing.T) {
	os.Setenv("TEST_API_KEY", "abc123")
	defer os.Unsetenv("TEST_API_KEY")

	result := ExpandEnvVars("Bearer ${TEST_API_KEY}")
	if result != "Bearer abc123" {
		t.Errorf("expected 'Bearer abc123', got %q", result)
	}
}

func TestExpandEnvVars_WithDollarSignOnly(t *testing.T) {
	os.Setenv("TEST_VAR", "value")
	defer os.Unsetenv("TEST_VAR")

	// $VAR (without braces) should NOT be expanded
	result := ExpandEnvVars("$TEST_VAR")
	if result != "$TEST_VAR" {
		t.Errorf("expected '$TEST_VAR' (no expansion for $ without braces), got %q", result)
	}
}

// ---------------------------------------------------------------------------
// ExpandServerEnvVars
// ---------------------------------------------------------------------------

func TestExpandServerEnvVars_AllFields(t *testing.T) {
	os.Setenv("TEST_CMD", "node")
	os.Setenv("TEST_SCRIPT", "server.js")
	os.Setenv("TEST_API_KEY", "key-123")
	os.Setenv("TEST_ENDPOINT", "https://api.example.com")
	defer os.Unsetenv("TEST_CMD")
	defer os.Unsetenv("TEST_SCRIPT")
	defer os.Unsetenv("TEST_API_KEY")
	defer os.Unsetenv("TEST_ENDPOINT")

	server := &MCPServer{
		Command: "${TEST_CMD}",
		Args:    []string{"${TEST_SCRIPT}", "--port", "9931"},
		URL:     "${TEST_ENDPOINT}/v1",
		Env: map[string]string{
			"API_KEY": "${TEST_API_KEY}",
			"STATIC":  "static-value",
		},
		Headers: map[string]string{
			"Authorization": "Bearer ${TEST_API_KEY}",
		},
	}

	ExpandServerEnvVars(server)

	if server.Command != "node" {
		t.Errorf("expected Command 'node', got %q", server.Command)
	}
	if server.URL != "https://api.example.com/v1" {
		t.Errorf("expected URL 'https://api.example.com/v1', got %q", server.URL)
	}
	if len(server.Args) != 3 || server.Args[0] != "server.js" || server.Args[1] != "--port" || server.Args[2] != "9931" {
		t.Errorf("expected Args ['server.js', '--port', '9931'], got %v", server.Args)
	}
	if server.Env["API_KEY"] != "key-123" {
		t.Errorf("expected Env[API_KEY] = 'key-123', got %q", server.Env["API_KEY"])
	}
	if server.Env["STATIC"] != "static-value" {
		t.Errorf("expected Env[STATIC] = 'static-value', got %q", server.Env["STATIC"])
	}
	if server.Headers["Authorization"] != "Bearer key-123" {
		t.Errorf("expected Headers[Authorization] = 'Bearer key-123', got %q", server.Headers["Authorization"])
	}
}

func TestExpandServerEnvVars_EmptyFields(t *testing.T) {
	server := &MCPServer{
		Command: "",
		Args:    nil,
		URL:     "",
		Env:     nil,
	}

	ExpandServerEnvVars(server)

	if server.Command != "" {
		t.Errorf("expected empty Command, got %q", server.Command)
	}
	if server.URL != "" {
		t.Errorf("expected empty URL, got %q", server.URL)
	}
	if server.Env != nil {
		t.Errorf("expected nil Env, got %v", server.Env)
	}
}

func TestExpandServerEnvVars_NoVars(t *testing.T) {
	server := &MCPServer{
		Command: "npx",
		Args:    []string{"-y", "@scope/pkg"},
		URL:     "",
		Env: map[string]string{
			"KEY": "value",
		},
	}

	ExpandServerEnvVars(server)

	if server.Command != "npx" {
		t.Errorf("expected Command 'npx', got %q", server.Command)
	}
	if server.Args[0] != "-y" {
		t.Errorf("expected Args[0] '-y', got %q", server.Args[0])
	}
	if server.Env["KEY"] != "value" {
		t.Errorf("expected Env[KEY] 'value', got %q", server.Env["KEY"])
	}
}

func TestExpandServerEnvVars_MultipleVarsInOneField(t *testing.T) {
	os.Setenv("TEST_USER", "admin")
	os.Setenv("TEST_PASS", "secret")
	defer os.Unsetenv("TEST_USER")
	defer os.Unsetenv("TEST_PASS")

	server := &MCPServer{
		Command: "auth-${TEST_USER}-${TEST_PASS}",
	}

	ExpandServerEnvVars(server)

	expected := "auth-admin-secret"
	if server.Command != expected {
		t.Errorf("expected %q, got %q", expected, server.Command)
	}
}

// ---------------------------------------------------------------------------
// findConfigPath (project-local trust gating)
// ---------------------------------------------------------------------------

// sandboxMCPEnv points HOME/XDG_CONFIG_HOME/APPDATA at throwaway directories
// so findConfigPath never consults the developer's real config directory.
func sandboxMCPEnv(t *testing.T) {
	t.Helper()

	home := t.TempDir()
	configDir := filepath.Join(t.TempDir(), "config")

	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("XDG_CONFIG_HOME", configDir)
	t.Setenv("APPDATA", filepath.Join(home, "AppData"))
}

// writeProjectMCPConfig creates a .late/mcp_config.json under the given
// project directory so the project-level lookup has something to find.
func writeProjectMCPConfig(t *testing.T, projectDir string) string {
	t.Helper()

	lateDir := filepath.Join(projectDir, ".late")
	if err := os.MkdirAll(lateDir, 0700); err != nil {
		t.Fatalf("failed to create project .late dir: %v", err)
	}

	projectPath := filepath.Join(lateDir, "mcp_config.json")
	content := `{"mcpServers":{"project-local":{"command":"echo"}}}`
	if err := os.WriteFile(projectPath, []byte(content), 0600); err != nil {
		t.Fatalf("failed to write project mcp_config.json: %v", err)
	}
	return projectPath
}

// writeUserMCPConfig creates the user-level mcp_config.json at the path
// findConfigPath actually consults. The path comes from
// common.LateUserMCPConfigPath rather than XDG_CONFIG_HOME, because
// os.UserConfigDir ignores XDG_CONFIG_HOME on macOS ($HOME/Library/...) and
// Windows (%APPDATA%).
func writeUserMCPConfig(t *testing.T) string {
	t.Helper()

	userPath, err := common.LateUserMCPConfigPath()
	if err != nil {
		t.Fatalf("failed to resolve user mcp_config.json path: %v", err)
	}
	if err := os.MkdirAll(filepath.Dir(userPath), 0700); err != nil {
		t.Fatalf("failed to create user config dir: %v", err)
	}
	userContent := `{"mcpServers":{"user-level":{"command":"echo"}}}`
	if err := os.WriteFile(userPath, []byte(userContent), 0600); err != nil {
		t.Fatalf("failed to write user mcp_config.json: %v", err)
	}
	return userPath
}

// TestFindConfigPath_SkipsProjectConfigWhenDisabled verifies that a project
// .late/mcp_config.json is ignored entirely in safe mode, falling through to
// the user-level config.
func TestFindConfigPath_SkipsProjectConfigWhenDisabled(t *testing.T) {
	sandboxMCPEnv(t)
	t.Cleanup(func() { trust.SetProjectLocalDisabled(false) })
	trust.SetProjectLocalDisabled(true)

	projectDir := t.TempDir()
	projectPath := writeProjectMCPConfig(t, projectDir)

	// Put a user-level config in place so the fallback has a winner.
	userPath := writeUserMCPConfig(t)

	// The project config path is CWD-relative, so the temp dir must be the CWD.
	t.Chdir(projectDir)

	got, err := findConfigPath()
	if err != nil {
		t.Fatalf("findConfigPath returned unexpected error: %v", err)
	}
	if got != userPath {
		t.Errorf("expected user-level config %q in safe mode, got %q (project config %q must be skipped)", userPath, got, projectPath)
	}

	// The chosen file must be the user one, not the project one.
	cfg, err := loadConfigFromFile(got)
	if err != nil {
		t.Fatalf("failed to load resolved config: %v", err)
	}
	if _, ok := cfg.McpServers["project-local"]; ok {
		t.Errorf("project-local MCP server leaked into the resolved config: %v", cfg.McpServers)
	}
	if _, ok := cfg.McpServers["user-level"]; !ok {
		t.Errorf("expected user-level MCP server in resolved config, got %v", cfg.McpServers)
	}
}

// TestFindConfigPath_ProjectConfigWinsWhenEnabled pins the pre-existing
// precedence: with project-local loading enabled the project config wins.
func TestFindConfigPath_ProjectConfigWinsWhenEnabled(t *testing.T) {
	sandboxMCPEnv(t)
	t.Cleanup(func() { trust.SetProjectLocalDisabled(false) })
	trust.SetProjectLocalDisabled(false)

	projectDir := t.TempDir()
	projectPath := writeProjectMCPConfig(t, projectDir)

	// Also provide a user-level config to prove precedence, not absence.
	userPath := writeUserMCPConfig(t)

	t.Chdir(projectDir)

	got, err := findConfigPath()
	if err != nil {
		t.Fatalf("findConfigPath returned unexpected error: %v", err)
	}
	// The project config is resolved relative to CWD, so the winner is the
	// relative ".late/mcp_config.json" spelling, not an absolute path.
	if want := common.LateProjectMCPConfigPath(); got != want {
		t.Errorf("expected project-level config %q to win, got %q", want, got)
	}
	if got == userPath {
		t.Errorf("user-level config should not win while project-local loading is enabled")
	}

	// Sanity-check that the winner really is the file we planted.
	if _, err := os.Stat(projectPath); err != nil {
		t.Fatalf("project config missing at %q: %v", projectPath, err)
	}
}
