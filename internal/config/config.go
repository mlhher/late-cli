package config

import (
	"encoding/json"
	"fmt"
	"late/internal/common"
	"late/internal/pathutil"
	"os"
	"path/filepath"
	"runtime"
	"strings"
)

const DefaultOpenAIBaseURL = "http://localhost:9931"

// Permission modes for supervising potentially dangerous commands.
// The effective mode is resolved by ResolvePermissionMode:
// explicitly set CLI flag > config.json permission-mode entry >
// PermissionModeAskForUserApproval.
const (
	PermissionModeAskForUserApproval = "ask-for-user-approval"
	PermissionModeUnsupervised       = "i-promise-i-have-backups-and-will-not-file-issues"
)

type EnvLookup func(string) (string, bool)

type OpenAISettings struct {
	BaseURL string
	APIKey  string
	Model   string
}

type SubagentSettings struct {
	BaseURL string
	APIKey  string
	Model   string
}

type ModelSetting struct {
	ID    string `json:"id,omitempty"`
	URL   string `json:"url"`
	Key   string `json:"key"`
	Model string `json:"model"`

	// SessionIDHeaderName names the HTTP header that carries the conversation's
	// session ID for providers that require one (e.g. "x-opencode-session" for
	// OpenCode Go, "x-litellm-session-id" for LiteLLM, "CommandCode-Session-Id"
	// for CommandCode). Leave empty for providers that use no session header;
	// OpenCode hosts still default to x-opencode-session, and no header is
	// sent to other providers.
	SessionIDHeaderName string `json:"session_id_header_name,omitempty"`

	// ContextSizeTokens declares the model's context window in tokens for
	// backends that never advertise it. llama.cpp is auto-discovered (the
	// /props + /v1/models probes read n_ctx), but generic OpenAI-compatible
	// providers and truncating local gateways return nothing, leaving the
	// client's context size unknown (-1): the predictive compaction
	// heuristic and the finish_reason=length context discriminator then
	// stay dark and oversized requests fail opaquely. Set this to the
	// model's real window (e.g. 32768) and late behaves as if the backend
	// had advertised it — the declared value OVERRIDES discovery (a probe
	// result never clobbers it) and also back-fills when discovery finds
	// nothing. 0/unset = unknown (auto-discovery only).
	ContextSizeTokens int `json:"context-size-tokens,omitempty"`
}

// ContextSizeOverride reports the entry's declared context window. The
// second return is true only for a usable value (> 0): 0/unset means
// "unknown — discovery only", and a negative value is ignored (it cannot
// describe a real window) without a warning, mirroring how the client's
// SetContextSize treats non-positive input.
func (m ModelSetting) ContextSizeOverride() (int, bool) {
	if m.ContextSizeTokens > 0 {
		return m.ContextSizeTokens, true
	}
	return 0, false
}

// Reference returns the stable value stored in agent_models. Model is retained
// as a fallback for configurations created before model IDs were introduced.
func (m ModelSetting) Reference() string {
	if m.ID != "" {
		return m.ID
	}
	return m.Model
}

const (
	configDirPerm  os.FileMode = 0o700
	configFilePerm os.FileMode = 0o600
)

// Config represents the application configuration.
type Config struct {
	EnabledTools         map[string]bool                `json:"enabled_tools"`
	EnabledExternalTools map[string]common.ExternalTool `json:"enabled_external_tools,omitempty"`
	OpenAIBaseURL        string                         `json:"openai_base_url,omitempty"`
	OpenAIAPIKey         string                         `json:"openai_api_key,omitempty"`
	OpenAIModel          string                         `json:"openai_model,omitempty"`
	LateSubagentBaseURL  string                         `json:"late_subagent_base_url,omitempty"`
	LateSubagentAPIKey   string                         `json:"late_subagent_api_key,omitempty"`
	LateSubagentModel    string                         `json:"late_subagent_model,omitempty"`

	// SaveSubagentHistories opts in to persisting subagent conversation
	// histories under <sessions>/<session-id>/subagents/. Default false.
	// Enable via config file or the --save-subagent-histories CLI flag.
	SaveSubagentHistories bool `json:"save_subagent_histories,omitempty"`

	// AutoSwitchViewOnSpawn makes the TUI focus the view of a newly
	// spawned subagent, so the user does not have to press TAB to switch
	// manually. Default false: the spawn toast keeps its "tab to view"
	// hint. Enable via config file or the --auto-switch-view-on-spawn CLI
	// flag (an explicitly passed flag wins over the config entry).
	AutoSwitchViewOnSpawn bool `json:"auto_switch_view_on_spawn,omitempty"`

	// MaxAsyncSubagents caps how many subagents run at the same time.
	// 0/unset = DefaultMaxAsyncSubagents. The LATE_MAX_ASYNC_SUBAGENTS env
	// var overrides it and the --max-async-subagents CLI flag wins over both.
	MaxAsyncSubagents int `json:"max_async_subagents,omitempty"`

	// PermissionMode selects how potentially dangerous commands are
	// supervised. One of the PermissionMode* constants; empty means the
	// default (ask-for-user-approval). Set via config file; the CLI flags
	// of the same names override it.
	PermissionMode string `json:"permission-mode,omitempty"`

	// DeferMCPTools controls lazy MCP schema loading ("auto", "always", or
	// "off"). Empty defaults to "auto", which defers large MCP servers behind
	// mcp_search + mcp_call while keeping small servers directly callable.
	// Overridden by LATE_DEFER_MCP_TOOLS and --defer-mcp-tools.
	DeferMCPTools string `json:"defer_mcp_tools,omitempty"`

	// Legacy subagent fields for backward compatibility
	SubagentBaseURL string `json:"subagent_base_url,omitempty"`
	SubagentAPIKey  string `json:"subagent_api_key,omitempty"`
	SubagentModel   string `json:"subagent_model,omitempty"`

	// ContextSizeTokens is the single-model fallback for the per-model
	// models[].context-size-tokens declaration (see ModelSetting): setups
	// without an agent_models entry (plain openai_* / env-var configs)
	// declare the window here and it applies to both the orchestrator and
	// the subagent client. 0/unset = unknown (auto-discovery only).
	ContextSizeTokens int `json:"context-size-tokens,omitempty"`

	SkillsDir string `json:"skills_dir,omitempty"`

	// ShowTodoPane controls the todos side pane. Absent (the default): the
	// pane starts closed and opens by itself the first time todos are
	// created. true: it starts open. false: it starts closed and never opens
	// by itself. Terminals narrower than 85 columns keep it closed; /todos
	// toggles it either way.
	ShowTodoPane *bool `json:"show-todo-pane,omitempty"`

	Theme       string            `json:"theme,omitempty"`
	Models      []ModelSetting    `json:"models,omitempty"`
	AgentModels map[string]string `json:"agent_models,omitempty"`

	// ShowInfoBar toggles the single-line info row rendered below the
	// TUI status bar (model, approval mode, todos, subagents, turn time). Toggled
	// at runtime with the /infobar slash command, which persists the new
	// value back to config.json. nil (unset) means shown; use InfoBarEnabled.
	ShowInfoBar *bool `json:"show-info-bar,omitempty"`

	// ShowTimestamps toggles the HH:MM:SS stamp rendered at the foot
	// of each transcript message block. Toggled at runtime with the
	// /timestamps slash command, which persists the new value back to
	// config.json.
	ShowTimestamps bool `json:"show-timestamps,omitempty"`

	// VTECompat controls the screen workaround for VTE terminals (GNOME
	// Terminal, Ptyxis, Tilix, Terminator), which otherwise paint their own
	// profile background into cells after a style reset. One of
	// VTECompatAuto (unset; on only when $VTE_VERSION is set), VTECompatOn
	// or VTECompatOff. Resolved by ResolveVTECompat.
	VTECompat string `json:"vte-compat,omitempty"`

	// Degraded is set by LoadConfig when config.json exists but could not
	// be read or parsed: the returned config is a fallback default, not
	// the user's real settings. SaveConfig refuses to persist a degraded
	// config so that runtime toggles (/infobar, /timestamps, /model)
	// cannot overwrite the user's hand-edited config.json with defaults.
	// It is never serialized (json:"-") and is NOT set when the file is
	// merely missing — that is a normal fresh install.
	Degraded bool `json:"-"`
}

const DefaultMaxAsyncSubagents = 1

// InfoBarEnabled reports whether the info bar is shown. It is on unless the
// user explicitly turned it off; a nil config also means on.
func (c *Config) InfoBarEnabled() bool {
	return c == nil || c.ShowInfoBar == nil || *c.ShowInfoBar
}

// BatchSubagentsEnabled reports whether concurrent subagent spawning via
// spawn_subagents is enabled in config. An explicit "batch_spawn_subagents": false
// from older config files is still honored for backward compatibility.
func (c *Config) BatchSubagentsEnabled() bool {
	if c == nil || c.EnabledTools == nil {
		return false
	}
	if v, ok := c.EnabledTools["spawn_subagents"]; ok && !v {
		return false
	}
	if v, ok := c.EnabledTools["batch_spawn_subagents"]; ok && !v {
		return false
	}
	return c.EnabledTools["spawn_subagents"] || c.EnabledTools["batch_spawn_subagents"]
}

func defaultConfig() Config {
	return Config{
		MaxAsyncSubagents: DefaultMaxAsyncSubagents,
		EnabledTools: map[string]bool{
			"read_file":       true,
			"write_file":      true,
			"target_edit":     true,
			"spawn_subagent":  true,
			"spawn_subagents": true,
			"bash":            true,
			"search_content":  true,
			"find_files":      true,
			"create_todos":    true,
			"list_todos":      true,
			"finish_todo":     true,
		},
		EnabledExternalTools: map[string]common.ExternalTool{},
	}
}

func LoadConfig() (*Config, error) {
	lateConfigDir, err := pathutil.LateConfigDir()
	if err != nil {
		return nil, err
	}
	configPath := filepath.Join(lateConfigDir, "config.json")

	content, err := os.ReadFile(configPath)
	if err != nil {
		if os.IsNotExist(err) {
			// Pre-populate with a default config that enables everything
			fallback := defaultConfig()
			defaultData, _ := json.MarshalIndent(fallback, "", "  ")

			// Ensure directory exists
			if err := os.MkdirAll(lateConfigDir, configDirPerm); err != nil {
				return &fallback, fmt.Errorf("failed to create config directory: %w", err)
			}

			if err := os.WriteFile(configPath, defaultData, configFilePerm); err != nil {
				return &fallback, fmt.Errorf("failed to write default config: %w", err)
			}

			if err := ensureSecureConfigPermissions(lateConfigDir, configPath); err != nil {
				return &fallback, err
			}

			return &fallback, nil
		}

		fallback := defaultConfig()
		fallback.Degraded = true
		return &fallback, fmt.Errorf("failed to read %s: %w", configPath, err)
	}

	permErr := ensureSecureConfigPermissions(lateConfigDir, configPath)

	var cfg Config
	if err := json.Unmarshal(content, &cfg); err != nil {
		fallback := defaultConfig()
		fallback.Degraded = true
		return &fallback, fmt.Errorf("failed to parse %s: %w", configPath, err)
	}

	if cfg.EnabledTools == nil {
		cfg.EnabledTools = defaultConfig().EnabledTools
	} else {
		// Merge missing defaults for backward compatibility
		// so existing config files get new tools automatically.
		defaults := defaultConfig().EnabledTools
		for k, v := range defaults {
			if _, exists := cfg.EnabledTools[k]; !exists {
				cfg.EnabledTools[k] = v
			}
		}
	}

	if cfg.EnabledExternalTools == nil {
		cfg.EnabledExternalTools = map[string]common.ExternalTool{}
	}

	if permErr != nil {
		return &cfg, permErr
	}

	return &cfg, nil
}

func ResolveOpenAISettings(cfg *Config) OpenAISettings {
	return ResolveOpenAISettingsWithEnv(cfg, os.LookupEnv)
}

func ResolveOpenAISettingsWithEnv(cfg *Config, lookup EnvLookup) OpenAISettings {
	resolved := OpenAISettings{BaseURL: DefaultOpenAIBaseURL}

	if cfg != nil {
		if cfg.OpenAIBaseURL != "" {
			resolved.BaseURL = cfg.OpenAIBaseURL
		}
		resolved.APIKey = cfg.OpenAIAPIKey
		resolved.Model = cfg.OpenAIModel
	}

	if value, ok := nonEmptyEnv(lookup, "OPENAI_BASE_URL"); ok {
		resolved.BaseURL = value
	}
	if value, ok := nonEmptyEnv(lookup, "OPENAI_API_KEY"); ok {
		resolved.APIKey = value
	}
	if value, ok := nonEmptyEnv(lookup, "OPENAI_MODEL"); ok {
		resolved.Model = value
	}

	return resolved
}

func ResolveSubagentSettings(cfg *Config, openAI OpenAISettings) SubagentSettings {
	return ResolveSubagentSettingsWithEnv(cfg, openAI, os.LookupEnv)
}

func ResolveSubagentSettingsWithEnv(cfg *Config, openAI OpenAISettings, lookup EnvLookup) SubagentSettings {
	resolved := SubagentSettings(openAI)

	if cfg != nil {
		// Check legacy fields first
		if cfg.SubagentBaseURL != "" {
			resolved.BaseURL = cfg.SubagentBaseURL
		}
		if cfg.SubagentAPIKey != "" {
			resolved.APIKey = cfg.SubagentAPIKey
		}
		if cfg.SubagentModel != "" {
			resolved.Model = cfg.SubagentModel
		}

		// New fields override legacy fields
		if cfg.LateSubagentBaseURL != "" {
			resolved.BaseURL = cfg.LateSubagentBaseURL
		}
		if cfg.LateSubagentAPIKey != "" {
			resolved.APIKey = cfg.LateSubagentAPIKey
		}
		if cfg.LateSubagentModel != "" {
			resolved.Model = cfg.LateSubagentModel
		}
	}

	if value, ok := nonEmptyEnv(lookup, "LATE_SUBAGENT_BASE_URL"); ok {
		resolved.BaseURL = value
	}
	if value, ok := nonEmptyEnv(lookup, "LATE_SUBAGENT_API_KEY"); ok {
		resolved.APIKey = value
	}
	if value, ok := nonEmptyEnv(lookup, "LATE_SUBAGENT_MODEL"); ok {
		resolved.Model = value
	}

	return resolved
}

func ResolveMaxAsyncSubagents(cfg *Config, flagVal int) int {
	return ResolveMaxAsyncSubagentsWithEnv(cfg, flagVal, os.LookupEnv)
}

func ResolveMaxAsyncSubagentsWithEnv(cfg *Config, flagVal int, lookup EnvLookup) int {
	if flagVal > 0 {
		return flagVal
	}
	if value, ok := nonEmptyEnv(lookup, "LATE_MAX_ASYNC_SUBAGENTS"); ok {
		var parsed int
		if _, err := fmt.Sscanf(value, "%d", &parsed); err == nil && parsed > 0 {
			return parsed
		}
	}
	if cfg != nil && cfg.MaxAsyncSubagents > 0 {
		return cfg.MaxAsyncSubagents
	}
	return DefaultMaxAsyncSubagents
}

// ResolveSaveSubagentHistories determines whether subagent history
// persistence is enabled. Precedence: explicit CLI flag > saved session
// preference > config file. There is intentionally no environment-variable
// override.
func ResolveSaveSubagentHistories(cfg *Config, cliExplicit bool, cliValue bool, savedPreference *bool) bool {
	if cliExplicit {
		return cliValue
	}
	if savedPreference != nil {
		return *savedPreference
	}
	if cfg != nil {
		return cfg.SaveSubagentHistories
	}
	return false
}

// ResolveAutoSwitchViewOnSpawn determines whether the TUI automatically
// focuses a newly spawned subagent's view. Precedence: explicitly passed
// CLI flag > config file > false (the default). There is intentionally no
// environment-variable override.
func ResolveAutoSwitchViewOnSpawn(cfg *Config, cliExplicit bool, cliValue bool) bool {
	if cliExplicit {
		return cliValue
	}
	return cfg != nil && cfg.AutoSwitchViewOnSpawn
}

// VTECompat values.
const (
	VTECompatAuto = "auto"
	VTECompatOn   = "on"
	VTECompatOff  = "off"
)

// ResolveVTECompat reports whether the VTE screen workaround is enabled.
// Precedence: CLI flag (non-empty) > LATE_VTE_COMPAT env > config vte-compat
// > auto. Auto enables it only when VTE_VERSION is set, which every VTE-based
// terminal exports. An invalid value is reported as an error and resolution
// falls back to auto, so a typo never stops Late from starting.
func ResolveVTECompat(cfg *Config, cliValue string, lookup EnvLookup) (bool, error) {
	mode, source := VTECompatAuto, ""
	switch {
	case cliValue != "":
		mode, source = cliValue, "--vte-compat"
	default:
		if v, ok := nonEmptyEnv(lookup, "LATE_VTE_COMPAT"); ok {
			mode, source = v, "LATE_VTE_COMPAT"
		} else if cfg != nil && cfg.VTECompat != "" {
			mode, source = cfg.VTECompat, "config vte-compat"
		}
	}

	var err error
	switch strings.ToLower(strings.TrimSpace(mode)) {
	case VTECompatOn:
		return true, nil
	case VTECompatOff:
		return false, nil
	case VTECompatAuto:
	default:
		err = fmt.Errorf("invalid %s value %q (want auto, on or off); using auto", source, mode)
	}
	_, vte := nonEmptyEnv(lookup, "VTE_VERSION")
	return vte, err
}

// ResolvePermissionMode returns the effective permission mode.
// Precedence: exactly one explicitly-set CLI flag > config.json
// permission-mode entry > PermissionModeAskForUserApproval. The flags
// are mutually exclusive: setting more than one is an error. An
// unrecognized config.json value yields a warning and falls back to
// the safe default.
func ResolvePermissionMode(cfg *Config, askFlag, unsupervisedFlag bool) (mode string, warning string, err error) {
	set := 0
	for _, v := range []bool{askFlag, unsupervisedFlag} {
		if v {
			set++
		}
	}
	if set > 1 {
		return "", "", fmt.Errorf("permission flags are mutually exclusive; pass at most one of -%s, -%s",
			PermissionModeAskForUserApproval, PermissionModeUnsupervised)
	}
	switch {
	case askFlag:
		return PermissionModeAskForUserApproval, "", nil
	case unsupervisedFlag:
		return PermissionModeUnsupervised, "", nil
	}
	if cfg != nil && cfg.PermissionMode != "" {
		switch cfg.PermissionMode {
		case PermissionModeAskForUserApproval, PermissionModeUnsupervised:
			return cfg.PermissionMode, "", nil
		default:
			return PermissionModeAskForUserApproval,
				fmt.Sprintf("ignoring invalid config.json permission-mode %q; using %q", cfg.PermissionMode, PermissionModeAskForUserApproval),
				nil
		}
	}
	return PermissionModeAskForUserApproval, "", nil
}

// ResolveShowTodoPane returns whether the todos side pane should be open
// when the TUI starts: only an explicit "show-todo-pane": true opens it at
// startup. Absent, the pane starts closed and AutoOpenTodoPane opens it once
// todos exist. Terminal width is not considered here: the TUI keeps the pane
// closed below 85 columns.
func (cfg *Config) ResolveShowTodoPane() bool {
	return cfg != nil && cfg.ShowTodoPane != nil && *cfg.ShowTodoPane
}

// AutoOpenTodoPane returns whether the pane opens by itself the first time
// todos are created. That is the default (entry absent); an explicit
// "show-todo-pane" value, true or false, takes that decision away.
func (cfg *Config) AutoOpenTodoPane() bool {
	return cfg == nil || cfg.ShowTodoPane == nil
}

func nonEmptyEnv(lookup EnvLookup, key string) (string, bool) {
	if lookup == nil {
		return "", false
	}

	value, ok := lookup(key)
	if !ok || value == "" {
		return "", false
	}

	return value, true
}

func ensureSecureConfigPermissions(configDir, configPath string) error {
	if runtime.GOOS == "windows" {
		return nil
	}

	if err := tightenPermission(configDir, configDirPerm); err != nil {
		return fmt.Errorf("failed to set config directory permissions: %w", err)
	}

	if err := tightenPermission(configPath, configFilePerm); err != nil {
		return fmt.Errorf("failed to set config file permissions: %w", err)
	}

	return nil
}

func tightenPermission(path string, required os.FileMode) error {
	info, err := os.Stat(path)
	if err != nil {
		return err
	}

	if info.Mode().Perm() == required {
		return nil
	}

	return os.Chmod(path, required)
}

// GetModelForAgent returns the ModelSetting for a given agent type.
// If not found, it returns false.
func (cfg *Config) GetModelForAgent(agentType string) (ModelSetting, bool) {
	if cfg == nil || cfg.AgentModels == nil || cfg.Models == nil {
		return ModelSetting{}, false
	}
	modelRef, exists := cfg.AgentModels[agentType]
	if !exists {
		return ModelSetting{}, false
	}
	return cfg.GetModelByRef(modelRef)
}

// GetModelByRef resolves a model reference (ModelSetting.ID or fallback
// ModelSetting.Model) against cfg.Models.
func (cfg *Config) GetModelByRef(modelRef string) (ModelSetting, bool) {
	if cfg == nil || cfg.Models == nil || modelRef == "" {
		return ModelSetting{}, false
	}
	// Prefer stable IDs so providers exposing the same model name remain
	// distinguishable.
	for _, m := range cfg.Models {
		if m.ID != "" && m.ID == modelRef {
			return m, true
		}
	}
	// Backward compatibility for existing name-based agent_models entries.
	for _, m := range cfg.Models {
		if m.Model == modelRef {
			return m, true
		}
	}
	return ModelSetting{}, false
}

// SaveConfig atomically writes the configuration back to config.json.
// A degraded config (loaded from an invalid config.json) is never saved:
// the caller must fix or remove the file first, so a fallback default can
// never clobber the user's hand-edited config.
func SaveConfig(cfg *Config) error {
	if cfg != nil && cfg.Degraded {
		return fmt.Errorf("refusing to save config: it was loaded from an invalid config.json; fix or remove the file first")
	}
	lateConfigDir, err := pathutil.LateConfigDir()
	if err != nil {
		return err
	}
	if err := tightenConfigDirPermission(lateConfigDir); err != nil {
		return err
	}

	configPath := filepath.Join(lateConfigDir, "config.json")
	data, err := json.MarshalIndent(cfg, "", "  ")
	if err != nil {
		return err
	}

	tmpFile, err := os.CreateTemp(lateConfigDir, ".config-*.json.tmp")
	if err != nil {
		return fmt.Errorf("failed to create temporary config: %w", err)
	}
	tmpPath := tmpFile.Name()
	defer os.Remove(tmpPath)

	if err := tmpFile.Chmod(configFilePerm); err != nil {
		tmpFile.Close()
		return fmt.Errorf("failed to secure temporary config: %w", err)
	}
	if _, err := tmpFile.Write(data); err != nil {
		tmpFile.Close()
		return fmt.Errorf("failed to write temporary config: %w", err)
	}
	if err := tmpFile.Sync(); err != nil {
		tmpFile.Close()
		return fmt.Errorf("failed to sync temporary config: %w", err)
	}
	if err := tmpFile.Close(); err != nil {
		return fmt.Errorf("failed to close temporary config: %w", err)
	}
	if err := os.Rename(tmpPath, configPath); err != nil {
		return fmt.Errorf("failed to replace config: %w", err)
	}
	return ensureSecureConfigPermissions(lateConfigDir, configPath)
}

func tightenConfigDirPermission(configDir string) error {
	if runtime.GOOS == "windows" {
		return nil
	}
	if err := tightenPermission(configDir, configDirPerm); err != nil {
		return fmt.Errorf("failed to set config directory permissions: %w", err)
	}
	return nil
}
