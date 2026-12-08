// SPDX-License-Identifier: GPL-3.0-only
// Copyright (c) 2026 Autonomy®

package program

import (
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"testing"
	"time"
)

type vppFixture struct {
	p       *testProgram
	persist string
	gen     string
}

func newVPPFixture(t *testing.T) vppFixture {
	p := newTestProgram(t)
	gen := filepath.Join(p.root, generatedRel)
	if err := os.MkdirAll(filepath.Join(gen, "conf"), 0o755); err != nil {
		t.Fatal(err)
	}
	return vppFixture{p: p, persist: p.vppDataDir(), gen: gen}
}

func confLine(name string) string {
	return name + ",./build/vpp/lib" + name + "_plugin.so,1,1,build/vpp/" + name + ".json,\n"
}

func (f vppFixture) apply(t *testing.T) {
	if err := f.p.applyVPPPluginConf(generatedRel); err != nil {
		t.Fatal(err)
	}
}

func (f vppFixture) persisted(t *testing.T) []string {
	names, err := readDirNames(f.persist)
	if err != nil {
		t.Fatal(err)
	}
	sort.Strings(names)
	return names
}

var license98 = "OPLC" + strings.Repeat("\x00", 94)

func TestDeliveryPathMatchesPluginDerivation(t *testing.T) {
	for in, want := range map[string]string{
		"/opt/runtime/build/vpp/rpi_gpio.json": "/opt/runtime/build/vpp/rpi_gpio.license",
		"rpi_gpio":                             "rpi_gpio.license",
		".json":                                ".json.license",
		"":                                     "",
		"rpi_gpio.JSON":                        "rpi_gpio.JSON.license",
	} {
		if got := DeriveLicensePath(in); got != want {
			t.Fatalf("%q: %q", in, got)
		}
	}
}

func TestApplyVPPPluginConfRelocatesToPersistentDir(t *testing.T) {
	f := newVPPFixture(t)
	writeFile(t, filepath.Join(f.gen, "vpp_plugins.conf"), confLine("rpi_gpio"))
	writeFile(t, filepath.Join(f.gen, "conf", "rpi_gpio.json"), "{}\n")
	writeFile(t, filepath.Join(f.gen, "conf", "rpi_gpio.license"), license98)
	f.apply(t)
	if readFile(t, filepath.Join(f.persist, "rpi_gpio.license")) != license98 || !exists(filepath.Join(f.persist, "rpi_gpio.json")) {
		t.Fatal("not delivered")
	}
	if exists(filepath.Join(f.p.root, "build", "vpp", "rpi_gpio.license")) {
		t.Fatal("license left under build/")
	}
	conf := LoadPluginsConfiguration(f.p.root, "vpp_plugins.conf", f.p.logger)
	if conf.Plugins[0].ConfigPath != filepath.Join(f.persist, "rpi_gpio.json") || conf.Plugins[0].Path != "./build/vpp/librpi_gpio_plugin.so" {
		t.Fatal(conf.Plugins[0])
	}

	if err := os.Remove(filepath.Join(f.gen, "conf", "rpi_gpio.license")); err != nil {
		t.Fatal(err)
	}
	f.apply(t)
	if readFile(t, filepath.Join(f.persist, "rpi_gpio.license")) != license98 {
		t.Fatal("persistent license must survive a license-less upload")
	}
}

func TestMigrationRescuesAPreChangeLicenseFromBuildVPP(t *testing.T) {
	f := newVPPFixture(t)
	writeFile(t, filepath.Join(f.p.root, "build", "vpp", "rpi_gpio.license"), license98)
	writeFile(t, filepath.Join(f.gen, "vpp_plugins.conf"), confLine("rpi_gpio"))
	writeFile(t, filepath.Join(f.gen, "conf", "rpi_gpio.json"), "{}\n")
	f.apply(t)
	if readFile(t, filepath.Join(f.persist, "rpi_gpio.license")) != license98 {
		t.Fatal("not migrated")
	}
}

func TestMigrationIgnoresALicenseAForgedConfigPathPointsAt(t *testing.T) {
	f := newVPPFixture(t)
	writeFile(t, filepath.Join(f.p.root, "secrets", "target.license"), license98)
	writeFile(t, filepath.Join(f.gen, "vpp_plugins.conf"), "rpi_gpio,./build/vpp/librpi_gpio_plugin.so,1,1,secrets/target.json,\n")
	writeFile(t, filepath.Join(f.gen, "conf", "rpi_gpio.json"), "{}\n")
	f.apply(t)
	if exists(filepath.Join(f.persist, "rpi_gpio.license")) {
		t.Fatal("forged license copied")
	}
}

func TestSiblingsLandInThePersistentDir(t *testing.T) {
	f := newVPPFixture(t)
	writeFile(t, filepath.Join(f.gen, "vpp_plugins.conf"), confLine("weidmuller")+confLine("acme"))
	writeFile(t, filepath.Join(f.gen, "conf", "weidmuller.json"), "{}\n")
	writeFile(t, filepath.Join(f.gen, "conf", "weidmuller.station.bin"), "WWWW")
	writeFile(t, filepath.Join(f.gen, "conf", "weidmuller.license"), license98)
	writeFile(t, filepath.Join(f.gen, "conf", "acme.json"), "{}\n")
	writeFile(t, filepath.Join(f.gen, "conf", "acme.station.bin"), "AAAA")
	writeFile(t, filepath.Join(f.gen, "conf", "other.station.bin"), "xx")
	writeFile(t, filepath.Join(f.gen, "conf", "weidmuller.d", "inner.bin"), "X")
	past := time.Now().Add(-time.Hour).Truncate(time.Second)
	if err := os.Chtimes(filepath.Join(f.gen, "conf", "weidmuller.station.bin"), past, past); err != nil {
		t.Fatal(err)
	}
	f.apply(t)
	want := []string{"acme.json", "acme.station.bin", "weidmuller.json", "weidmuller.license", "weidmuller.station.bin"}
	if got := f.persisted(t); !reflect.DeepEqual(got, want) {
		t.Fatal(got)
	}
	info, err := os.Stat(filepath.Join(f.persist, "weidmuller.station.bin"))
	if err != nil || !info.ModTime().Equal(past) {
		t.Fatal("copy2 keeps the modification time")
	}
	writeFile(t, filepath.Join(f.gen, "conf", "weidmuller.station.bin"), "new-and-longer")
	f.apply(t)
	if readFile(t, filepath.Join(f.persist, "weidmuller.station.bin")) != "new-and-longer" {
		t.Fatal("not replaced")
	}
}

func TestNoVPPInTheUploadRemovesTheStaleConf(t *testing.T) {
	f := newVPPFixture(t)
	writeFile(t, filepath.Join(f.p.root, "vpp_plugins.conf"), confLine("old"))
	f.apply(t)
	if exists(filepath.Join(f.p.root, "vpp_plugins.conf")) {
		t.Fatal("stale conf kept")
	}
}

func TestAnEscapingVPPConfIsRefusedWhole(t *testing.T) {
	for line, reason := range map[string]string{
		"x,/usr/lib/evil.so,1,1,,\n":          "plugin 'x' path '/usr/lib/evil.so' is absolute",
		"x,./build/vpp/../../../e.so,1,1,,\n": "plugin 'x' path './build/vpp/../../../e.so' escapes the runtime root",
		"x,./build/other/e.so,1,1,,\n":        "plugin 'x' path './build/other/e.so' is outside build/vpp/",
		"x,./build/vpp/e.so,1,1,../c.json\n":  "plugin 'x' config_path '../c.json' escapes the runtime root",
	} {
		f := newVPPFixture(t)
		writeFile(t, filepath.Join(f.p.root, "vpp_plugins.conf"), confLine("old"))
		writeFile(t, filepath.Join(f.gen, "vpp_plugins.conf"), line)
		f.apply(t)
		logs := strings.Join(f.p.State.Logs(), "")
		if exists(filepath.Join(f.p.root, "vpp_plugins.conf")) || !strings.Contains(logs, "[ERROR] VPP: refusing vpp_plugins.conf from upload: "+reason) {
			t.Fatalf("%s: %s", line, logs)
		}
	}
}
