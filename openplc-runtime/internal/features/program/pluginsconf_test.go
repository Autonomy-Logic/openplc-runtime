// SPDX-License-Identifier: GPL-3.0-only
// Copyright (c) 2026 Autonomy®

package program

import (
	"path/filepath"
	"strings"
	"testing"
)

func TestPluginsConfRoundTripKeepsCommentsAndOrder(t *testing.T) {
	p := newTestProgram(t)
	body := "# header\nmodbus,./core/plugins/modbus/plugin.py,1,0,./core/plugins/modbus/modbus.json,./venvs/modbus\n\n" +
		"bad line\ns7,./build/s7.so,0,1,\n"
	writeFile(t, filepath.Join(p.root, "plugins.conf"), body)
	conf := LoadPluginsConfiguration(p.root, "plugins.conf", p.logger)
	if len(conf.Plugins) != 2 || conf.Plugins[0].VenvPath != "./venvs/modbus" || conf.Plugins[1].Type != PluginNative {
		t.Fatal(conf.Plugins)
	}
	if !conf.Save("plugins.conf", p.logger) {
		t.Fatal("save failed")
	}
	want := "# header\nmodbus,./core/plugins/modbus/plugin.py,1,0,./core/plugins/modbus/modbus.json,./venvs/modbus\n\n" +
		"bad line\ns7,./build/s7.so,0,1,\n"
	if got := readFile(t, filepath.Join(p.root, "plugins.conf")); got != want {
		t.Fatalf("%q", got)
	}
}

func TestMissingPluginsConfIsCopiedFromTheDefault(t *testing.T) {
	p := newTestProgram(t)
	writeFile(t, filepath.Join(p.root, "plugins_default.conf"), "a,./a.py,0,0,\n")
	conf := LoadPluginsConfiguration(p.root, "plugins.conf", p.logger)
	if len(conf.Plugins) != 1 || !exists(filepath.Join(p.root, "plugins.conf")) {
		t.Fatal("default not copied")
	}
}

func TestParsePluginLineRefusesAnUnknownType(t *testing.T) {
	for _, line := range []string{"a,b,1,2,c", "a,b,1", "a,b,1,x"} {
		if _, ok := ParsePluginLine(line); ok {
			t.Fatal(line)
		}
	}
	if plugin, ok := ParsePluginLine(" a , b , 1 , 1 "); !ok || plugin.Name != "a" || !plugin.Enabled || plugin.Line() != "a,b,1,1," {
		t.Fatal(plugin)
	}
}

func TestUpdatePluginConfigurationsCopiesConfigsAndHonoursAliases(t *testing.T) {
	p := newTestProgram(t)
	writeFile(t, filepath.Join(p.root, "plugins.conf"),
		"modbus,./plugins/modbus/plugin.py,0,0,\nethercat,./plugins/ethercat/ec.so,1,1,old.json\nopcua,./plugins/opcua/o.py,1,0,x.json\n")
	writeFile(t, filepath.Join(p.root, "plugins", "modbus", "plugin.py"), "")
	gen := filepath.Join(p.root, generatedRel)
	writeFile(t, filepath.Join(gen, "conf", "modbus.json"), "{}")
	writeFile(t, filepath.Join(gen, "conf", "ethercat.json"), "[]")
	writeFile(t, filepath.Join(gen, "conf", "ethercat_iomapping.json"), "{}")
	writeFile(t, filepath.Join(gen, "conf", ".hidden.json"), "{}")
	if err := p.UpdatePluginConfigurations(generatedRel); err != nil {
		t.Fatal(err)
	}
	got := readFile(t, filepath.Join(p.root, "plugins.conf"))
	want := "modbus,./plugins/modbus/plugin.py,1,0,./plugins/modbus/modbus.json\n" +
		"ethercat,./plugins/ethercat/ec.so,1,1,./plugins/ethercat/ethercat_iomapping.json\n" +
		"opcua,./plugins/opcua/o.py,0,0,x.json\n"
	if got != want {
		t.Fatalf("%q", got)
	}
	logs := strings.Join(p.State.Logs(), "")
	for _, line := range []string{
		"[DEBUG] Initial state - modbus: enabled=False, config_path=''\n",
		"[INFO] Copied config file from core/generated/conf/modbus.json to ./plugins/modbus/modbus.json\n",
		"[INFO] Disabled plugin 'opcua' (no config file found)\n",
		"[INFO] Plugin configuration update complete. 3 plugins updated.\n",
		"[INFO] Plugin summary: 2/3 enabled (2 Python, 1 Native)\n",
		"[WARNING] Plugin 'ethercat': Path does not exist: ./plugins/ethercat/ec.so\n",
	} {
		if !strings.Contains(logs, line) {
			t.Fatalf("missing %q in\n%s", line, logs)
		}
	}
}

func TestNoConfDirectoryDisablesEveryPlugin(t *testing.T) {
	p := newTestProgram(t)
	writeFile(t, filepath.Join(p.root, "plugins.conf"), "a,./a.py,1,0,a.json\nb,./b.py,0,0,\n")
	if err := p.UpdatePluginConfigurations(generatedRel); err != nil {
		t.Fatal(err)
	}
	if got := readFile(t, filepath.Join(p.root, "plugins.conf")); got != "a,./a.py,0,0,a.json\nb,./b.py,0,0,\n" {
		t.Fatalf("%q", got)
	}
	if !strings.Contains(strings.Join(p.State.Logs(), ""), "[INFO] Disabled plugin 'a' (no conf directory found)\n") {
		t.Fatal(p.State.Logs())
	}
}
