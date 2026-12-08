// SPDX-License-Identifier: GPL-3.0-only
// Copyright (c) 2026 Autonomy®

package hmi

import (
	"archive/zip"
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Autonomy-Logic/openplc-runtime/openplc-runtime/internal/features/program"
)

var (
	installManifest = []byte(`{"format": 2}`)
	removeManifest  = []byte(`{"format": 2, "remove": true}`)
	sources         = []string{"hmi/src/hmi_access.h", "hmi/src/hmi_access.c"}
)

func with(names ...string) []string { return append(append([]string{}, sources...), names...) }

func mustClassify(t *testing.T, names []string, manifest []byte) Plan {
	t.Helper()
	plan, err := Classify(names, manifest)
	if err != nil {
		t.Fatal(err)
	}
	return plan
}

func refusedWith(t *testing.T, names []string, manifest []byte, fragment string) {
	t.Helper()
	_, err := Classify(names, manifest)
	var uploadErr *UploadError
	if !errors.As(err, &uploadErr) || !strings.Contains(err.Error(), fragment) {
		t.Fatalf("%v: %v", names, err)
	}
}

func TestInstallManifest(t *testing.T) {
	plan := mustClassify(t, append([]string{"program.cpp", "hmi/manifest.json"}, with("hmi/client/index.html")...), installManifest)
	if plan != (Plan{ActionInstall, 2, 1}) {
		t.Fatalf("plan %+v", plan)
	}
}

func TestRemoveManifestAlone(t *testing.T) {
	if mustClassify(t, []string{"program.cpp", "hmi/manifest.json"}, removeManifest).Action != ActionRemove {
		t.Fatal("not a removal")
	}
}

func TestNoHMIKeeps(t *testing.T) {
	if mustClassify(t, []string{"program.cpp", "conf/x.json"}, nil).Action != ActionKeep {
		t.Fatal("not kept")
	}
	if mustClassify(t, []string{"hmi/", "hmi/src/"}, nil).Action != ActionKeep {
		t.Fatal("directory entries counted")
	}
}

func TestBadManifestIsRefused(t *testing.T) {
	for _, manifest := range []string{
		`{"format": 1}`, `{"format": 3}`, `{"format": "2"}`, `{"format": true}`, `{"format": 2.0}`,
		`{"format": 2, "remove": false}`, `{"format": 2, "remove": 1}`, `{"format": 2, "extra": 0}`,
		`{"remove": true}`, `[1]`, `not json`, "\xff\xfe", `{"format": 2` + strings.Repeat(" ", 2000) + `}`,
	} {
		refusedWith(t, append([]string{"hmi/manifest.json"}, sources...), []byte(manifest), "hmi/manifest.json")
	}
}

func TestManifestMessages(t *testing.T) {
	refusedWith(t, with("hmi/manifest.json"), []byte(`{"format": 1}`), "format must be 2")
	refusedWith(t, with("hmi/manifest.json"), []byte(`[1]`), "hmi/manifest.json must be an object")
	refusedWith(t, with("hmi/manifest.json"), []byte(`{"format": 2, "x": 1}`), "has fields format 1 does not define")
	refusedWith(t, with("hmi/manifest.json"), []byte(strings.Repeat(" ", 1025)), "hmi/manifest.json is too large")
	refusedWith(t, with("hmi/manifest.json"), []byte("\xff"), "hmi/manifest.json is not valid JSON: 'utf-8' codec can't decode byte 0xff in position 0")
	refusedWith(t, sources, nil, "hmi/ has no manifest.json")
	refusedWith(t, []string{"hmi/manifest.json", "hmi/client/index.html"}, removeManifest, "an HMI removal carries nothing but hmi/manifest.json")
	refusedWith(t, []string{"hmi/manifest.json", "hmi/client/index.html"}, installManifest, "hmi/src/ has no sources")
	refusedWith(t, with("hmi/manifest.json", "hmi/other.txt"), installManifest, "hmi/other.txt is not allowed in an HMI")
}

func TestAllowedClientFiles(t *testing.T) {
	for _, name := range []string{
		"hmi/client/index.html", "hmi/client/hmi.js", "hmi/client/hmi.wasm", "hmi/client/style.css",
		"hmi/client/LICENSE.txt", "hmi/client/OpenPLCSans-Regular.ttf", "hmi/client/a-b_c.min.js",
		"hmi/client/" + strings.Repeat("x", 61) + ".js",
	} {
		if plan := mustClassify(t, with("hmi/manifest.json", name), installManifest); plan.ClientFiles != 1 {
			t.Errorf("%s: %+v", name, plan)
		}
	}
}

func TestRefusedHMIEntries(t *testing.T) {
	for _, name := range []string{
		"hmi/client/sub/app.js", "hmi/client/app.exe", "hmi/client/app.php", "hmi/client/app.svg",
		"hmi/client/my app.js", "hmi/client/" + strings.Repeat("x", 62) + ".js", "hmi/client/café.js",
		"hmi/client/app.JS", "hmi/client/Index.HTML", "hmi/client/style.Css", "hmi/src/notes.md",
		"hmi/src/unit.cpp", "hmi/src/unit.hpp", "hmi/src/core/hmi_core.c", "hmi/src/ACCESS.C",
		"hmi/src/build.py", "hmi/src/sub dir/a.c", "hmi/src/core/../a.c", "hmi/src/app.js",
		"hmi/other.txt", "hmi/manifest.json.bak", "hmi",
	} {
		if _, err := Classify(with("hmi/manifest.json", name), installManifest); err == nil {
			t.Errorf("%s accepted", name)
		}
	}
}

func TestExtensionRule(t *testing.T) {
	cases := map[string]bool{
		"hmi/client/app.js": true, "hmi/client/index.html": true, "hmi/client/hmi.wasm": true,
		"hmi/client/app.JS": false, "app.js": false, "web/index.html": false, "lib/x.wasm": false,
		"hmi/src/app.js": false, "hmi/client/sub/app.js": false, "hmi/client/setup.sh": false,
		"conf/setup.sh": false, "program.cpp": true, "conf/modbus.json": true,
	}
	for name, want := range cases {
		if got := ExtensionAllowed(name, program.DisallowedExt); got != want {
			t.Errorf("%s: %v", name, got)
		}
	}
}

func zipEntries(t *testing.T, files map[string]string) []Entry {
	t.Helper()
	var buf bytes.Buffer
	w := zip.NewWriter(&buf)
	for name, data := range files {
		f, err := w.Create(name)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := f.Write([]byte(data)); err != nil {
			t.Fatal(err)
		}
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	r, err := zip.NewReader(bytes.NewReader(buf.Bytes()), int64(buf.Len()))
	if err != nil {
		t.Fatal(err)
	}
	entries := make([]Entry, len(r.File))
	for i, f := range r.File {
		entries[i] = Entry{File: f, Name: f.Name}
	}
	return entries
}

func TestPlanFromZipReadsTheManifest(t *testing.T) {
	plan, err := PlanFromZip(zipEntries(t, map[string]string{"program.cpp": "", "hmi/manifest.json": string(removeManifest)}))
	if err != nil || plan.Action != ActionRemove {
		t.Fatalf("%+v %v", plan, err)
	}
	adapted, err := ProgramUpload{}.Check([]program.ExtractedEntry{})
	if kept, isPlan := adapted.(Plan); err != nil || !isPlan || kept.Action != ActionKeep {
		t.Fatalf("adapter %+v %v", adapted, err)
	}
}

func TestPlanFromZipReadsTheManifestWithABound(t *testing.T) {
	huge := `{"format": 2` + strings.Repeat(" ", 1<<20) + `}`
	_, err := PlanFromZip(zipEntries(t, map[string]string{"hmi/manifest.json": huge, "hmi/src/a.c": ""}))
	if err == nil || err.Error() != "hmi/manifest.json is too large" {
		t.Fatalf("%v", err)
	}
}

func installed(t *testing.T, generated, marker string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Join(generated, "hmi", "src"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(generated, "hmi", "src", "u.c"), []byte(marker), 0o644); err != nil {
		t.Fatal(err)
	}
}

func replaceGenerated(t *testing.T, generated, withHMI string) {
	t.Helper()
	if err := os.RemoveAll(generated); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(generated, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(generated, "program.cpp"), []byte("new"), 0o644); err != nil {
		t.Fatal(err)
	}
	if withHMI != "" {
		installed(t, generated, withHMI)
	}
}

func read(t *testing.T, path string) string {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

func generatedDir(t *testing.T) string {
	t.Helper()
	generated := filepath.Join(t.TempDir(), "core", "generated")
	installed(t, generated, "old")
	return generated
}

func TestUploadWithoutHMIKeepsThePreviousOne(t *testing.T) {
	generated := generatedDir(t)
	err := KeepPrevious(generated, Plan{Action: ActionKeep}, func() error {
		replaceGenerated(t, generated, "")
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if read(t, filepath.Join(generated, "hmi", "src", "u.c")) != "old" || read(t, filepath.Join(generated, "program.cpp")) != "new" {
		t.Fatal("previous HMI lost")
	}
	if lexists(filepath.Join(filepath.Dir(generated), StashName)) {
		t.Fatal("stash left behind")
	}
	var lines []string
	if err := Apply(generated, Plan{Action: ActionKeep}, func(s string) { lines = append(lines, s) }); err != nil {
		t.Fatal(err)
	}
	if len(lines) != 1 || lines[0] != "[INFO] HMI: kept the installed HMI (this upload carries none)\n" {
		t.Fatalf("log %q", lines)
	}
}

func TestUploadWithHMIReplacesThePreviousOne(t *testing.T) {
	generated := generatedDir(t)
	plan := Plan{Action: ActionInstall, SrcFiles: 1}
	if err := plan.Keep(generated, func() error {
		replaceGenerated(t, generated, "new")
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	var lines []string
	if err := plan.Install(generated, func(s string) { lines = append(lines, s) }); err != nil {
		t.Fatal(err)
	}
	if read(t, filepath.Join(generated, "hmi", "src", "u.c")) != "new" {
		t.Fatal("not replaced")
	}
	if lines[0] != "[INFO] HMI: installed from upload (1 sources, 0 client files)\n" {
		t.Fatalf("log %q", lines)
	}
}

func TestRemoveFormDeletesTheHMI(t *testing.T) {
	generated := generatedDir(t)
	plan := Plan{Action: ActionRemove}
	if err := KeepPrevious(generated, plan, func() error {
		replaceGenerated(t, generated, "")
		if err := os.MkdirAll(filepath.Join(generated, "hmi"), 0o755); err != nil {
			return err
		}
		return os.WriteFile(filepath.Join(generated, "hmi", "manifest.json"), removeManifest, 0o644)
	}); err != nil {
		t.Fatal(err)
	}
	var lines []string
	if err := Apply(generated, plan, func(s string) { lines = append(lines, s) }); err != nil {
		t.Fatal(err)
	}
	if lexists(filepath.Join(generated, "hmi")) || !strings.Contains(strings.Join(lines, ""), "removed") {
		t.Fatalf("not removed: %q", lines)
	}
}

func TestPreviousHMISurvivesAFailedExtract(t *testing.T) {
	generated := generatedDir(t)
	diskFull := errors.New("disk full")
	err := KeepPrevious(generated, Plan{Action: ActionKeep}, func() error {
		if err := os.RemoveAll(generated); err != nil {
			return err
		}
		return diskFull
	})
	if !errors.Is(err, diskFull) {
		t.Fatalf("error %v", err)
	}
	if read(t, filepath.Join(generated, "hmi", "src", "u.c")) != "old" {
		t.Fatal("previous HMI lost")
	}
}

func TestStaleStashIsDiscarded(t *testing.T) {
	root := t.TempDir()
	generated := filepath.Join(root, "core", "generated")
	if err := os.MkdirAll(generated, 0o755); err != nil {
		t.Fatal(err)
	}
	stale := filepath.Join(root, "core", StashName)
	if err := os.MkdirAll(stale, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(stale, "junk"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := KeepPrevious(generated, Plan{Action: ActionKeep}, func() error {
		replaceGenerated(t, generated, "")
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	entries, err := os.ReadDir(generated)
	if err != nil {
		t.Fatal(err)
	}
	if lexists(stale) || len(entries) != 1 || entries[0].Name() != "program.cpp" {
		t.Fatalf("stale %v, entries %v", lexists(stale), entries)
	}
}

func TestSplitextIsPythons(t *testing.T) {
	cases := map[string][2]string{
		"a.js": {"a", ".js"}, ".bashrc": {".bashrc", ""}, "..x": {"..x", ""}, "x/.hidden.js": {"x/.hidden", ".js"},
		"a.b/c": {"a.b/c", ""}, "noext": {"noext", ""}, "a.": {"a", "."}, "...": {"...", ""},
	}
	for in, want := range cases {
		if root, ext := splitext(in); root != want[0] || ext != want[1] {
			t.Errorf("%q: %q %q", in, root, ext)
		}
	}
}
