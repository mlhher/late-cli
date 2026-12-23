package pathutil

import (
	"os"
	"path/filepath"
	"runtime"
)

func LateConfigDir() (string, error) {
	configDir, err := os.UserConfigDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(configDir, "late"), nil
}

func LateSessionDir() (string, error) {
	if runtime.GOOS == "windows" {
		// Use UserConfigDir on Windows to keep all app state under AppData.
		lateConfigDir, err := LateConfigDir()
		if err != nil {
			return "", err
		}
		return filepath.Join(lateConfigDir, "sessions"), nil
	}

	homeDir, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(homeDir, ".local", "share", "late", "sessions"), nil
}

// LateProjectMCPConfigPath returns the relative project-local MCP config
// location (".late/mcp_config.json"), resolved relative to process CWD.
func LateProjectMCPConfigPath() string {
	return filepath.Join(".late", "mcp_config.json")
}

func LateUserMCPConfigPath() (string, error) {
	lateConfigDir, err := LateConfigDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(lateConfigDir, "mcp_config.json"), nil
}

func LateSkillsDir() (string, error) {
	lateConfigDir, err := LateConfigDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(lateConfigDir, "skills"), nil
}

func LateProjectSkillsDir() string {
	return filepath.Join(".late", "skills")
}

func AgentsProjectSkillsDir() string {
	return filepath.Join(".agents", "skills")
}

func LatePluginsDir() (string, error) {
	lateConfigDir, err := LateConfigDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(lateConfigDir, "plugins"), nil
}

func LateProjectPluginsDir() string {
	return filepath.Join(".late", "plugins")
}

func LateSubagentsDir() (string, error) {
	lateConfigDir, err := LateConfigDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(lateConfigDir, "subagents"), nil
}

func LateProjectSubagentsDir() string {
	return filepath.Join(".late", "subagents")
}

// LateProjectRootDir returns the name of the project-local `.late`
// directory. It is resolved relative to the process working directory,
// and every `.late` lookup is CWD-relative with one exception: project
// subagents also read `<git repo root>/.late/subagents`, but only when
// that repo root is itself a trusted folder (see internal/subagent).
func LateProjectRootDir() string { return ".late" }
