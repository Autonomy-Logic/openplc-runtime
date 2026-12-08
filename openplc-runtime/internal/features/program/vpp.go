// SPDX-License-Identifier: GPL-3.0-only
// Copyright (c) 2026 Autonomy®

package program

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

const (
	vppConfDest = "vpp_plugins.conf"
	vppBuildDir = "build/vpp"
)

// DeriveLicensePath is vpp_license_debug.derive_license_path.
func DeriveLicensePath(configPath string) string {
	if configPath == "" {
		return ""
	}
	base := configPath
	if len(configPath) > len(".json") && strings.HasSuffix(configPath, ".json") {
		base = strings.TrimSuffix(configPath, ".json")
	}
	return base + ".license"
}

// ValidateVPPPluginsConf is validate_vpp_plugins_conf: every path inside runtimeRoot/build/vpp and every
// config_path inside runtimeRoot; the reason names the first entry that is not.
func (p *Program) ValidateVPPPluginsConf(confPath, runtimeRoot string) (bool, string) {
	conf := LoadPluginsConfiguration(p.cfg.Root, confPath, p.logger)
	vppRoot, err := filepath.Abs(filepath.Join(runtimeRoot, vppBuildDir))
	if err != nil {
		return false, err.Error()
	}
	for _, plugin := range conf.Plugins {
		if plugin.Path == "" {
			return false, fmt.Sprintf("plugin '%s' has an empty path", plugin.Name)
		}
		if strings.HasPrefix(plugin.Path, "/") {
			return false, fmt.Sprintf("plugin '%s' path '%s' is absolute -- plugin paths "+
				"must be relative to the runtime root (./build/vpp/...)", plugin.Name, plugin.Path)
		}
		pluginPath := pyJoin(runtimeRoot, plugin.Path)
		if !isInsideRoot(pluginPath, runtimeRoot) {
			return false, fmt.Sprintf("plugin '%s' path '%s' escapes the runtime root", plugin.Name, plugin.Path)
		}
		if !isInsideRoot(pluginPath, vppRoot) {
			return false, fmt.Sprintf("plugin '%s' path '%s' is outside %s/ "+
				"(VPP plugins may only load objects built by this upload)", plugin.Name, plugin.Path, vppBuildDir)
		}
		if plugin.ConfigPath != "" && !isInsideRoot(pyJoin(runtimeRoot, plugin.ConfigPath), runtimeRoot) {
			return false, fmt.Sprintf("plugin '%s' config_path '%s' escapes the runtime root", plugin.Name, plugin.ConfigPath)
		}
	}
	return true, ""
}

// applyVPPPluginConf is apply_vpp_plugin_conf.
func (p *Program) applyVPPPluginConf(generatedDir string) error {
	uploaded := pyJoin(generatedDir, "vpp_plugins.conf")
	dest := p.at(vppConfDest)
	if !exists(p.at(uploaded)) {
		removed, err := removeIfExists(dest)
		if err != nil {
			return err
		}
		if removed {
			p.State.Log("[INFO] VPP: removed stale vpp_plugins.conf (no VPP in upload)\n")
		}
		return nil
	}
	runtimeRoot := p.root
	if ok, reason := p.ValidateVPPPluginsConf(uploaded, runtimeRoot); !ok {
		p.State.Log("[ERROR] VPP: refusing vpp_plugins.conf from upload: " + reason + "\n")
		removed, err := removeIfExists(dest)
		if err != nil {
			return err
		}
		if removed {
			p.State.Log("[INFO] VPP: removed previous vpp_plugins.conf\n")
		}
		return nil
	}
	if err := copy2(p.at(uploaded), dest); err != nil {
		return err
	}
	p.State.Log("[INFO] VPP: installed vpp_plugins.conf from upload\n")

	confDir := pyJoin(generatedDir, "conf")
	entries, err := readDirNames(p.at(confDir))
	if err != nil {
		entries = nil
	}
	dataDir := p.vppDataDir()
	conf := LoadPluginsConfiguration(p.cfg.Root, vppConfDest, p.logger)
	rewrote := false
	for _, plugin := range conf.Plugins {
		if plugin.ConfigPath == "" {
			continue
		}
		srcConfig := pyJoin(confDir, plugin.Name+".json")
		if !exists(p.at(srcConfig)) {
			p.State.Log(fmt.Sprintf("[WARNING] VPP: conf/%s.json not found in upload, skipping\n", plugin.Name))
			continue
		}
		if plugin.Name == "" || pyBasename(plugin.Name) != plugin.Name {
			p.State.Log(fmt.Sprintf("[WARNING] VPP: suspicious plugin name '%s', skipping\n", plugin.Name))
			continue
		}
		destConfig := pyJoin(dataDir, plugin.Name+".json")
		if !isInsideRoot(destConfig, dataDir) {
			p.State.Log(fmt.Sprintf("[WARNING] VPP: config dest '%s' escapes the persistent dir, skipping\n", destConfig))
			continue
		}
		oldLicense := pyJoin(pyJoin(runtimeRoot, vppBuildDir), plugin.Name+".license")
		if err := os.MkdirAll(pyDirname(destConfig), 0o777); err != nil {
			return err
		}
		if err := copy2(p.at(srcConfig), destConfig); err != nil {
			return err
		}
		p.State.Log(fmt.Sprintf("[INFO] VPP: copied %s.json to %s\n", plugin.Name, destConfig))
		plugin.ConfigPath = destConfig
		rewrote = true
		destLicense := DeriveLicensePath(destConfig)

		srcLicense := pyJoin(confDir, plugin.Name+".license")
		if exists(p.at(srcLicense)) {
			if err := copy2(p.at(srcLicense), destLicense); err != nil {
				return err
			}
			p.State.Log(fmt.Sprintf("[INFO] VPP: copied %s.license to %s\n", plugin.Name, destLicense))
		} else if exists(oldLicense) && !exists(destLicense) {
			if err := copy2(oldLicense, destLicense); err != nil {
				p.State.Log(fmt.Sprintf("[WARNING] VPP: could not migrate %s.license: %s\n", plugin.Name, pyErrorText(err)))
			} else {
				p.State.Log(fmt.Sprintf("[INFO] VPP: migrated %s.license %s -> %s\n", plugin.Name, oldLicense, destLicense))
			}
		}

		for _, sibling := range entries {
			if !strings.HasPrefix(sibling, plugin.Name+".") ||
				sibling == plugin.Name+".json" || sibling == plugin.Name+".license" {
				continue
			}
			srcSibling := pyJoin(confDir, sibling)
			if !isFile(p.at(srcSibling)) {
				continue
			}
			destSibling := pyJoin(dataDir, sibling)
			if !isInsideRoot(destSibling, dataDir) {
				p.State.Log(fmt.Sprintf("[WARNING] VPP: sibling dest '%s' escapes the persistent dir, skipping\n", destSibling))
				continue
			}
			if err := copy2(p.at(srcSibling), destSibling); err != nil {
				p.State.Log(fmt.Sprintf("[WARNING] VPP: could not copy %s: %s\n", sibling, pyErrorText(err)))
			} else {
				p.State.Log(fmt.Sprintf("[INFO] VPP: copied %s to %s\n", sibling, destSibling))
			}
		}
	}
	if rewrote {
		conf.Save(vppConfDest, p.logger)
		p.State.Log("[INFO] VPP: rewrote vpp_plugins.conf config_path to the persistent dir\n")
	}
	return nil
}
