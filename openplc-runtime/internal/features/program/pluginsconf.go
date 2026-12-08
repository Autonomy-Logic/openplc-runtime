// SPDX-License-Identifier: GPL-3.0-only
// Copyright (c) 2026 Autonomy®

package program

import (
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
)

// PluginConfigAliases is PLUGIN_CONFIG_ALIASES: plugins whose config file is named differently.
var PluginConfigAliases = [][2]string{{"ethercat", "ethercat_iomapping"}}

// Plugin types of plugin_config_model.PluginType.
const (
	PluginPython = 0
	PluginNative = 1
)

// PluginConfig is one plugins.conf line: name,path,enabled,type,config_path,venv_path.
type PluginConfig struct {
	Name       string
	Path       string
	Enabled    bool
	Type       int
	ConfigPath string
	VenvPath   string
}

// ParsePluginLine is PluginConfig.from_line; ok is false for comments, empty and malformed lines.
func ParsePluginLine(raw string) (PluginConfig, bool) {
	line := strings.TrimSpace(raw)
	if strings.HasPrefix(line, "#") || line == "" {
		return PluginConfig{}, false
	}
	parts := strings.Split(line, ",")
	if len(parts) < 4 {
		return PluginConfig{}, false
	}
	kind, ok := pyInt(strings.TrimSpace(parts[3]))
	if !ok || !kind.IsInt64() || (kind.Int64() != PluginPython && kind.Int64() != PluginNative) {
		return PluginConfig{}, false
	}
	plugin := PluginConfig{
		Name:    strings.TrimSpace(parts[0]),
		Path:    strings.TrimSpace(parts[1]),
		Enabled: strings.TrimSpace(parts[2]) == "1",
		Type:    int(kind.Int64()),
	}
	if len(parts) > 4 {
		plugin.ConfigPath = strings.TrimSpace(parts[4])
	}
	if len(parts) > 5 {
		plugin.VenvPath = strings.TrimSpace(parts[5])
	}
	return plugin, true
}

// Line is PluginConfig.to_line.
func (c PluginConfig) Line() string {
	enabled := "0"
	if c.Enabled {
		enabled = "1"
	}
	line := fmt.Sprintf("%s,%s,%s,%d,%s", c.Name, c.Path, enabled, c.Type, c.ConfigPath)
	if c.VenvPath != "" {
		line += "," + c.VenvPath
	}
	return line
}

type keptLine struct {
	index int
	text  string
}

// PluginsConfiguration is plugin_config_model.PluginsConfiguration. Relative paths resolve against Root.
type PluginsConfiguration struct {
	Root    string
	Plugins []*PluginConfig
	kept    []keptLine
}

func (c *PluginsConfiguration) at(path string) string {
	if filepath.IsAbs(path) {
		return path
	}
	return filepath.Join(c.Root, path)
}

// LoadPluginsConfiguration is PluginsConfiguration.from_file; plugins_default.conf is copied when the
// file is missing, and an unreadable file gives an empty configuration.
func LoadPluginsConfiguration(root, file string, logger *slog.Logger) *PluginsConfiguration {
	config := &PluginsConfiguration{Root: root}
	path := config.at(file)
	if !exists(path) {
		defaultFile := "plugins_default.conf"
		logger.Info(fmt.Sprintf("Config file %s not found, copying from %s", file, defaultFile))
		if !exists(config.at(defaultFile)) {
			logger.Error(fmt.Sprintf("Default config file %s not found", defaultFile))
			return config
		}
		if err := copy2(config.at(defaultFile), path); err != nil {
			logger.Error(fmt.Sprintf("Failed to copy %s: %s", defaultFile, pyErrorText(err)))
			return config
		}
		logger.Info(fmt.Sprintf("Successfully copied %s to %s", defaultFile, file))
	}
	if !exists(path) {
		return config
	}
	var lines []string
	if err := eachTextLine(path, func(line string) { lines = append(lines, line) }); err != nil {
		logger.Warn(fmt.Sprintf("Failed to load plugin configuration from %s: %s", file, pyErrorText(err)))
		return config
	}
	for i, line := range lines {
		if plugin, ok := ParsePluginLine(line); ok {
			config.Plugins = append(config.Plugins, &plugin)
		} else {
			config.kept = append(config.kept, keptLine{i, line})
		}
	}
	return config
}

// Save is PluginsConfiguration.to_file; it reports failures to logger and returns false.
func (c *PluginsConfiguration) Save(file string, logger *slog.Logger) bool {
	kept := map[int]string{}
	maxLine := -1
	for _, line := range c.kept {
		kept[line.index] = line.text
		if line.index > maxLine {
			maxLine = line.index
		}
	}
	if len(c.Plugins)-1 > maxLine {
		maxLine = len(c.Plugins) - 1
	}
	var b strings.Builder
	next := 0
	for i := 0; i <= maxLine; i++ {
		if text, ok := kept[i]; ok {
			b.WriteString(text + "\n")
		} else if next < len(c.Plugins) {
			b.WriteString(c.Plugins[next].Line() + "\n")
			next++
		}
	}
	for ; next < len(c.Plugins); next++ {
		b.WriteString(c.Plugins[next].Line() + "\n")
	}
	if err := os.WriteFile(c.at(file), []byte(b.String()), 0o666); err != nil {
		logger.Error(fmt.Sprintf("Failed to save plugin configuration to %s: %s", file, pyErrorText(err)))
		return false
	}
	return true
}

// Summary is get_config_summary.
func (c *PluginsConfiguration) Summary() (total, enabled, python, native int) {
	for _, plugin := range c.Plugins {
		if plugin.Enabled {
			enabled++
		}
		switch plugin.Type {
		case PluginPython:
			python++
		case PluginNative:
			native++
		}
	}
	return len(c.Plugins), enabled, python, native
}

// Validate is validate_plugins.
func (c *PluginsConfiguration) Validate() []string {
	var issues []string
	for _, plugin := range c.Plugins {
		if !exists(c.at(plugin.Path)) {
			issues = append(issues, fmt.Sprintf("Plugin '%s': Path does not exist: %s", plugin.Name, plugin.Path))
		}
		if plugin.Enabled && plugin.ConfigPath != "" && !exists(c.at(plugin.ConfigPath)) {
			issues = append(issues, fmt.Sprintf("Plugin '%s': Config file does not exist: %s", plugin.Name, plugin.ConfigPath))
		}
		if plugin.Type == PluginPython && plugin.VenvPath != "" && !exists(c.at(plugin.VenvPath)) {
			issues = append(issues, fmt.Sprintf("Plugin '%s': Virtual environment does not exist: %s", plugin.Name, plugin.VenvPath))
		}
	}
	return issues
}

// jsonConfigs is glob(os.path.join(dir, "*.json")) as {stem: path}, in directory order.
func (c *PluginsConfiguration) jsonConfigs(dir string) ([]string, map[string]string) {
	names, err := readDirNames(c.at(dir))
	if err != nil {
		return nil, map[string]string{}
	}
	var order []string
	configs := map[string]string{}
	for _, name := range names {
		if strings.HasPrefix(name, ".") || !strings.HasSuffix(name, ".json") {
			continue
		}
		stem, _ := pySplitext(name)
		if _, seen := configs[stem]; !seen {
			order = append(order, stem)
		}
		configs[stem] = pyJoin(dir, name)
	}
	return order, configs
}

// UpdateFromConfigDir is update_plugins_from_config_dir with copy_to_plugin_dirs=True.
func (c *PluginsConfiguration) UpdateFromConfigDir(configDir string) (int, []string, error) {
	if !exists(c.at(configDir)) {
		return 0, []string{"Configuration directory does not exist: " + configDir}, nil
	}
	_, available := c.jsonConfigs(configDir)
	for _, alias := range PluginConfigAliases {
		if path, ok := available[alias[1]]; ok {
			available[alias[0]] = path
		} else {
			delete(available, alias[0])
		}
	}
	var updates []string
	updated := 0
	for _, plugin := range c.Plugins {
		oldEnabled, oldConfig := plugin.Enabled, plugin.ConfigPath
		source, ok := available[plugin.Name]
		if !ok {
			if oldEnabled {
				plugin.Enabled = false
				updated++
				updates = append(updates, fmt.Sprintf("Disabled plugin '%s' (no config file found)", plugin.Name))
			}
			continue
		}
		target := pyBasename(source)
		if dir := pyDirname(plugin.Path); dir != "" && dir != "." {
			if err := os.MkdirAll(c.at(dir), 0o777); err != nil {
				return updated, updates, err
			}
			target = pyJoin(dir, pyBasename(source))
		}
		if err := copy2(c.at(source), c.at(target)); err != nil {
			updates = append(updates, fmt.Sprintf("Failed to copy config file for plugin '%s': %s", plugin.Name, pyErrorText(err)))
			plugin.ConfigPath = source
		} else {
			plugin.ConfigPath = target
			updates = append(updates, fmt.Sprintf("Copied config file from %s to %s", source, target))
		}
		plugin.Enabled = true
		if !oldEnabled || oldConfig != plugin.ConfigPath {
			updated++
			updates = append(updates, fmt.Sprintf("Enabled plugin '%s' with config: %s", plugin.Name, plugin.ConfigPath))
		}
	}
	return updated, updates, nil
}
