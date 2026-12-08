// SPDX-License-Identifier: GPL-3.0-only
// Copyright (c) 2026 Autonomy®

package program

import (
	"fmt"
	"path/filepath"
	"strings"
	"testing"
)

type retainFixture struct {
	p      *testProgram
	upload string
	dest   string
}

func newRetainFixture(t *testing.T) retainFixture {
	p := newTestProgram(t)
	return retainFixture{p: p, upload: filepath.Join(p.root, generatedRel), dest: p.retainConfPath()}
}

func (f retainFixture) writeConf(t *testing.T, enabled bool, path *string, flush int) string {
	store := filepath.Join(f.upload, "retain.bin")
	if path != nil {
		store = *path
	}
	flag := "0"
	if enabled {
		flag = "1"
	}
	writeFile(t, filepath.Join(f.upload, "retain.conf"), fmt.Sprintf("enabled=%s\npath=%s\nflush_seconds=%d\n", flag, store, flush))
	return store
}

func (f retainFixture) apply(t *testing.T) {
	if err := f.p.applyRetainConf(generatedRel); err != nil {
		t.Fatal(err)
	}
}

func (f retainFixture) installed(t *testing.T) RetainConf {
	cfg, err := ReadRetainConf(f.dest, f.p.defaultRetainPath())
	if err != nil {
		t.Fatal(err)
	}
	return cfg
}

func strPtr(s string) *string { return &s }

func TestRetainResolvesAnEmptyPathToThisDevicesDefault(t *testing.T) {
	f := newRetainFixture(t)
	f.writeConf(t, true, strPtr(""), 5)
	f.apply(t)
	body := readFile(t, f.dest)
	if strings.Contains(body, "path=\n") || !strings.Contains(body, "path="+f.p.defaultRetainPath()+"\n") {
		t.Fatal(body)
	}
}

func TestRetainInstallsTheSettingsTheUploadCarries(t *testing.T) {
	f := newRetainFixture(t)
	writeFile(t, f.dest, "enabled=1\npath=/tmp/old.bin\nflush_seconds=99\n")
	store := f.writeConf(t, true, nil, 7)
	f.apply(t)
	cfg := f.installed(t)
	if !cfg.Enabled || cfg.Path != store || cfg.FlushSeconds.Int64() != 7 {
		t.Fatal(cfg)
	}
}

func TestRetainWithoutSettingsRemovesTheDevicesCopy(t *testing.T) {
	f := newRetainFixture(t)
	f.apply(t)
	if exists(f.dest) {
		t.Fatal("no-op expected")
	}
	writeFile(t, f.dest, "enabled=1\npath=/tmp/old.bin\nflush_seconds=5\n")
	f.apply(t)
	if exists(f.dest) {
		t.Fatal("copy kept")
	}
}

func TestRetainRefusalsRemoveThePreviousProject(t *testing.T) {
	for name, write := range map[string]func(t *testing.T, f retainFixture){
		"missing directory": func(t *testing.T, f retainFixture) {
			f.writeConf(t, true, strPtr("/nonexistent-directory-xyz/retain.bin"), 5)
		},
		"relative": func(t *testing.T, f retainFixture) { f.writeConf(t, true, strPtr("relative/not/absolute.bin"), 5) },
		"flush":    func(t *testing.T, f retainFixture) { f.writeConf(t, true, nil, MaxFlushSeconds+1) },
	} {
		t.Run(name, func(t *testing.T) {
			f := newRetainFixture(t)
			writeFile(t, f.dest, "enabled=1\npath=/tmp/old.bin\nflush_seconds=5\n")
			write(t, f)
			f.apply(t)
			if exists(f.dest) {
				t.Fatal("refused stanza left the previous settings")
			}
		})
	}
}

func TestRetainDisabledStanzaIsInstalledWithoutValidation(t *testing.T) {
	f := newRetainFixture(t)
	f.writeConf(t, false, strPtr("/nonexistent-directory-xyz/retain.bin"), MaxFlushSeconds+1)
	f.apply(t)
	if !exists(f.dest) || f.installed(t).Enabled {
		t.Fatal("disabled stanza must be installed")
	}
}

func TestValidateRetainPathMessages(t *testing.T) {
	dir := t.TempDir()
	for path, want := range map[string]string{
		"":                "A storage path is required when retention is enabled.",
		"rel":             "The storage path must be absolute.",
		dir + "/./x":      "The storage path must be given in normalised form (did you mean " + dir + "/x?).",
		dir:               "The storage path names a directory, not a file.",
		dir + "/no/x.bin": "The directory " + dir + "/no does not exist, so nothing could be written there.",
	} {
		_, err := ValidateRetainPath(path)
		if err == nil || err.Error() != want {
			t.Fatalf("%q: %v", path, err)
		}
	}
	if got, err := ValidateRetainPath(dir + "/x.bin/"); err != nil || got != dir+"/x.bin" {
		t.Fatalf("%q %v", got, err)
	}
}
