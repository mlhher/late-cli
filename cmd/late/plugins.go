package main

import (
	"fmt"
	"late/internal/common"
	"late/internal/mcp"
	"late/internal/pathutil"
	"late/internal/plugin"
	"os"
	"slices"
)

// discoverPlugins loads the installed plugins. projectDir holds the plugins of
// the current folder; it must be empty unless the user trusts that folder. The
// manager is nil only when the plugin store has no location.
func discoverPlugins(projectDir string) (*plugin.PluginManager, error) {
	pluginsDir, err := common.LatePluginsDir()
	if err != nil {
		return nil, err
	}
	pm := plugin.NewPluginManager(pluginsDir)
	if projectDir != "" {
		if _, err := os.Stat(projectDir); err == nil {
			pm.SetProjectDir(projectDir)
		}
	}
	return pm, pm.Discover()
}

// loadPlugins discovers plugins for a session and links their skills, which must
// happen before the skills are loaded. It returns nil when discovery fails.
func loadPlugins(projectDir string) *plugin.PluginManager {
	pm, err := discoverPlugins(projectDir)
	if err != nil {
		fmt.Fprintf(os.Stderr, "Warning: failed to discover plugins: %v\n", err)
		return nil
	}
	// Reconcile skill links even without plugins, to drop stale ones.
	if skillsDir, err := pathutil.LateSkillsDir(); err == nil {
		if err := pm.RegisterPluginSkills(skillsDir); err != nil {
			fmt.Fprintf(os.Stderr, "Warning: failed to register plugin skills: %v\n", err)
		}
	}
	return pm
}

// withPluginMCP adds the MCP servers of all enabled plugins to config, which may
// be nil.
func withPluginMCP(config *mcp.MCPConfig, pm *plugin.PluginManager) *mcp.MCPConfig {
	if pm == nil {
		return config
	}
	servers := pm.BuildMCPConfigMap()
	if len(servers) == 0 {
		return config
	}
	if config == nil {
		config = &mcp.MCPConfig{}
	}
	if config.McpServers == nil {
		config.McpServers = make(map[string]mcp.MCPServer)
	}
	for name, srv := range servers {
		config.McpServers[name] = mcp.MCPServer{
			Command:       srv.Command,
			Args:          srv.Args,
			Env:           srv.Env,
			URL:           srv.URL,
			TransportType: srv.TransportType,
			Disabled:      srv.Disabled,
			Dir:           srv.Dir,
		}
	}
	return config
}

// extensionTools returns the enabled tools of the connected MCP servers and the
// tools that plugins define inline. Inline tools get names that no MCP tool
// uses, so they never replace one.
func extensionTools(mcpClient *mcp.Client, pm *plugin.PluginManager, enabledTools map[string]bool) (mcpTools []common.Tool, inline []pluginInlineTool) {
	used := make(map[string]bool)
	for _, t := range mcpClient.GetTools() {
		if mcpToolEnabled(t, enabledTools) {
			mcpTools = append(mcpTools, t)
			used[t.Name()] = true
		}
	}
	if pm == nil {
		return mcpTools, nil
	}
	for _, t := range pm.GetInlineTools(used) {
		if toolEnabled(enabledTools, t.Name) {
			inline = append(inline, pluginInlineTool{name: t.Name, description: t.Description, parameters: t.Parameters, runner: t.Runner})
		}
	}
	return mcpTools, inline
}

// replaceTools registers tools and removes the earlier ones that are gone. It
// returns the registered names. A tool that stays is never missing in between.
func replaceTools(reg *common.ToolRegistry, earlier []string, tools []common.Tool) []string {
	names := make([]string, 0, len(tools))
	for _, t := range tools {
		reg.Register(t)
		names = append(names, t.Name())
	}
	for _, name := range earlier {
		if !slices.Contains(names, name) {
			reg.Unregister(name)
		}
	}
	return names
}
