// SPDX-License-Identifier: GPL-3.0-only
// Copyright (c) 2026 Autonomy®

package program

import (
	"archive/zip"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

// upload runs the use case with blob as the "file" part; the compile goroutine is awaited.
func (p *testProgram) upload(t *testing.T, blob []byte, extra ...func(*Form)) map[string]string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "program.zip")
	if err := os.WriteFile(path, blob, 0o644); err != nil {
		t.Fatal(err)
	}
	form := &Form{File: &FilePart{Path: path, Size: int64(len(blob))}}
	for _, f := range extra {
		f(form)
	}
	done := make(chan struct{}, 1)
	p.compileDone = func() { done <- struct{}{} }
	reply, err := p.Upload(func() (*Form, error) { return form, nil })
	if err != nil {
		t.Fatal(err)
	}
	if reply["CompilationStatus"] == string(StatusCompiling) && reply["UploadFileFail"] == "" {
		<-done
	}
	return reply
}

// quiet makes the build a no-op that succeeds.
func quiet(t *testing.T, p *testProgram) {
	writeFile(t, filepath.Join(p.root, "scripts", "compile.sh"), "exit 0\n")
	writeFile(t, filepath.Join(p.root, "scripts", "compile-clean.sh"), "exit 0\n")
	writeFile(t, filepath.Join(p.root, "plugins.conf"), "")
}

func program(t *testing.T, extra ...string) []byte {
	pairs := append([]string{"program.cpp", "// program", "generated.hpp", ""}, extra...)
	return makeZip(t, zip.Store, files(pairs...)...)
}

const (
	installManifest = `{"format": 2}`
	removeManifest  = `{"format": 2, "remove": true}`
)

var hmiFiles = []string{
	"hmi/manifest.json", installManifest, "hmi/src/hmi_access.h", "", "hmi/src/hmi_access.c", "// unit v1",
	"hmi/client/index.html", "<html>", "hmi/client/hmi.js", "export {};",
}

func TestUploadInstallsKeepsAndRemovesTheHMI(t *testing.T) {
	p := newTestProgram(t)
	quiet(t, p)
	hmi := filepath.Join(p.root, generatedRel, "hmi")
	if r := p.upload(t, program(t, hmiFiles...)); r["UploadFileFail"] != "" {
		t.Fatal(r)
	}
	if readFile(t, filepath.Join(hmi, "src", "hmi_access.c")) != "// unit v1" || !exists(filepath.Join(hmi, "client", "hmi.js")) {
		t.Fatal("not installed")
	}
	if r := p.upload(t, program(t)); r["UploadFileFail"] != "" {
		t.Fatal(r)
	}
	if readFile(t, filepath.Join(hmi, "src", "hmi_access.c")) != "// unit v1" || !exists(filepath.Join(p.root, generatedRel, "program.cpp")) {
		t.Fatal("kept without hmi/")
	}
	v2 := []string{"hmi/manifest.json", installManifest, "hmi/src/hmi_access.h", "", "hmi/src/hmi_access.c", "// unit v2",
		"hmi/client/index.html", "<html>"}
	if r := p.upload(t, program(t, v2...)); r["UploadFileFail"] != "" {
		t.Fatal(r)
	}
	if readFile(t, filepath.Join(hmi, "src", "hmi_access.c")) != "// unit v2" || exists(filepath.Join(hmi, "client", "hmi.js")) {
		t.Fatal("not replaced")
	}
	if r := p.upload(t, program(t, "hmi/manifest.json", removeManifest)); r["UploadFileFail"] != "" {
		t.Fatal(r)
	}
	if exists(hmi) {
		t.Fatal("not removed")
	}
}

func TestABadHMIIsRefusedBeforeAnythingChanges(t *testing.T) {
	for _, bad := range [][]string{
		{"hmi/manifest.json", `{"format": 1}`, "hmi/src/u.c", ""},
		{"hmi/manifest.json", installManifest, "hmi/src/unit.cpp", ""},
		{"hmi/src/u.c", ""},
		{"hmi/manifest.json", installManifest, "hmi/src/u.c", "", "hmi/client/sub/x.js", ""},
		{"hmi/manifest.json", removeManifest, "hmi/src/u.c", ""},
	} {
		p := newTestProgram(t)
		quiet(t, p)
		if r := p.upload(t, program(t, hmiFiles...)); r["UploadFileFail"] != "" {
			t.Fatal(r)
		}
		r := p.upload(t, program(t, bad...))
		if !(strings.HasPrefix(r["UploadFileFail"], "HMI: ") || strings.Contains(r["UploadFileFail"], "safety checks")) ||
			r["CompilationStatus"] != "FAILED" {
			t.Fatal(r)
		}
		if readFile(t, filepath.Join(p.root, generatedRel, "hmi", "src", "hmi_access.c")) != "// unit v1" {
			t.Fatal("installed HMI touched")
		}
	}
}

func TestAScriptOutsideTheClientIsRefused(t *testing.T) {
	p := newTestProgram(t)
	r := p.upload(t, program(t, "tools/run.js", ""))
	if r["UploadFileFail"] != "Uploaded ZIP file failed safety checks; tools/run.js: file type not allowed in a program" {
		t.Fatal(r)
	}
}

func TestALegacyEtherCATUploadIsRefusedWithVersions(t *testing.T) {
	p := newTestProgram(t)
	r := p.upload(t, program(t, "conf/ethercat.json", `[{"name": "m0", "protocol": "ETHERCAT", "config": {}}]`))
	if !strings.Contains(r["UploadFileFail"], "conf/ethercat.json") || !strings.Contains(r["UploadFileFail"], "4.3.0") ||
		!strings.Contains(r["UploadFileFail"], "OpenPLC Editor 4.3.2") || r["CompilationStatus"] != "FAILED" ||
		len(p.etherdog.calls()) != 0 {
		t.Fatal(r)
	}
}

func TestAnEmptyLegacyFileIsNotRefused(t *testing.T) {
	p := newTestProgram(t)
	quiet(t, p)
	if r := p.upload(t, program(t, "conf/ethercat.json", "")); r["UploadFileFail"] != "" {
		t.Fatal(r)
	}
}

func TestAnEtherCATFileOverItsLimitIsRefused(t *testing.T) {
	p := newTestProgram(t)
	p.etherCATMaxBytes = 1024
	r := p.upload(t, program(t, "conf/ethercat.json", "["+strings.Repeat(" ", 2048)+"]"))
	if r["UploadFileFail"] != "conf/ethercat.json is over the 1 KB limit" || r["CompilationStatus"] != "FAILED" || len(p.etherdog.calls()) != 0 {
		t.Fatal(r)
	}
}

func TestUploadStopsARunningPLCBeforeStaging(t *testing.T) {
	p := newTestProgram(t)
	quiet(t, p)
	p.runtime.state = "RUNNING"
	p.etherdog.onApply = func(string) { p.runtime.record("busconfig") }
	if r := p.upload(t, program(t)); r["UploadFileFail"] != "" {
		t.Fatal(r)
	}
	if calls := p.runtime.recorded(); !reflect.DeepEqual(calls[:2], []string{"stop", "busconfig"}) {
		t.Fatal(calls)
	}
}

func TestUploadIsCancelledWhenThePLCDoesNotStop(t *testing.T) {
	p := newTestProgram(t)
	p.runtime.state, p.runtime.stopsOnRequest = "RUNNING", false
	r := p.upload(t, program(t))
	if !strings.Contains(r["UploadFileFail"], "could not be stopped") || r["CompilationStatus"] != "FAILED" || len(p.etherdog.calls()) != 0 {
		t.Fatal(r)
	}
}

func TestUploadWithThePLCStoppedSendsNoStopBeforeTheBuild(t *testing.T) {
	p := newTestProgram(t)
	writeFile(t, filepath.Join(p.root, "scripts", "compile.sh"), "exit 3\n")
	r := p.upload(t, program(t))
	if r["UploadFileFail"] != "" || len(p.runtime.recorded()) != 0 {
		t.Fatal(r, p.runtime.recorded())
	}
	if p.State.Status() != StatusFailed {
		t.Fatal(p.State.Status())
	}
}

func TestASecondUploadIsRefusedWhileOneIsInProgress(t *testing.T) {
	p := newTestProgram(t)
	p.uploadLock.Lock()
	reply, err := p.Upload(func() (*Form, error) { t.Fatal("the form must not be read"); return nil, nil })
	p.uploadLock.Unlock()
	if err != nil || reply["UploadFileFail"] != "Another upload is in progress, please wait" {
		t.Fatal(reply, err)
	}
}

func TestAnUploadWhileCompilingIsRefused(t *testing.T) {
	p := newTestProgram(t)
	p.State.SetStatus(StatusCompiling)
	reply, _ := p.Upload(func() (*Form, error) { return &Form{}, nil })
	if reply["UploadFileFail"] != "Runtime is compiling another program, please wait" || reply["CompilationStatus"] != "COMPILING" {
		t.Fatal(reply)
	}
}

func TestUploadWithoutAFileOrTooLarge(t *testing.T) {
	p := newTestProgram(t)
	reply, _ := p.Upload(func() (*Form, error) { return &Form{}, nil })
	if reply["UploadFileFail"] != "No file part in the request" || reply["CompilationStatus"] != "FAILED" {
		t.Fatal(reply)
	}
	reply, _ = p.Upload(func() (*Form, error) { return &Form{File: &FilePart{Declared: MaxFileSize + 1}}, nil })
	if reply["UploadFileFail"] != "File is too large (limit 128 MB)" {
		t.Fatal(reply)
	}
}

func TestUploadAppliesTheConfigurationAndStagesTheSnapshot(t *testing.T) {
	p := newTestProgram(t)
	quiet(t, p)
	writeFile(t, filepath.Join(p.root, "plugins.conf"), "modbus,./plugins/modbus/p.py,0,0,\n")
	snapshot := filepath.Join(t.TempDir(), "snap")
	writeFile(t, snapshot, "project-archive")
	meta := `{"formatVersion": 1, "projectName": "Traffic Light"}`
	blob := program(t, "conf/modbus.json", "{}", "conf/ethercat_busconfig.json", "{}", "retain.conf", "enabled=0\n",
		"image.conf", "format_version=2\nint_output=8 words\n")
	r := p.upload(t, blob, func(f *Form) {
		f.Snapshot = &FilePart{Path: snapshot, Size: 15}
		f.SnapshotMetadata = &meta
	})
	if r["UploadFileFail"] != "" || r["ProjectSnapshotWarning"] != "" {
		t.Fatal(r)
	}
	if !exists(filepath.Join(p.root, "retain.conf")) || !exists(filepath.Join(p.root, "image.conf")) ||
		!strings.Contains(readFile(t, filepath.Join(p.root, "plugins.conf")), "modbus,./plugins/modbus/p.py,1,0,") {
		t.Fatal("configuration not applied")
	}
	if calls := p.etherdog.calls(); len(calls) != 1 || !strings.HasSuffix(calls[0], "conf/ethercat_busconfig.json") {
		t.Fatal(calls)
	}
	if p.Snapshots.AdvertisedFields()["project_name"] != "Traffic Light" {
		t.Fatal("snapshot not promoted")
	}
	_ = p.upload(t, program(t))
	if p.Snapshots.HasSnapshot() || exists(filepath.Join(p.root, "retain.conf")) || p.etherdog.calls()[1] != "" {
		t.Fatal("an upload without them must remove them")
	}
}

func TestSnapshotWarnings(t *testing.T) {
	snapshot := filepath.Join(t.TempDir(), "snap")
	writeFile(t, snapshot, "x")
	text := func(s string) *string { return &s }
	for meta, want := range map[*string]string{
		nil:                     "Snapshot ignored: the upload carried an archive but no snapshot_metadata",
		text("{"):               "Snapshot ignored: snapshot_metadata is not valid JSON (",
		text(`{"projectName":1}`): "Snapshot ignored: Snapshot metadata needs an integer formatVersion of 1 or more",
	} {
		p := newTestProgram(t)
		got, err := p.stageProjectSnapshot(&Form{Snapshot: &FilePart{Path: snapshot, Size: 1}, SnapshotMetadata: meta})
		if err != nil || !strings.HasPrefix(got, want) {
			t.Fatalf("%q %v", got, err)
		}
	}
	p := newTestProgram(t)
	valid := `{"formatVersion": 1, "projectName": "P"}`
	got, _ := p.stageProjectSnapshot(&Form{Snapshot: &FilePart{Path: snapshot, Size: MaxSnapshotBytes + 1}, SnapshotMetadata: &valid})
	if got != "Snapshot ignored: archive is too large (limit 104857600 bytes)" || p.Snapshots.HasSnapshot() {
		t.Fatal(got)
	}
	got, _ = p.stageProjectSnapshot(&Form{Snapshot: &FilePart{Path: snapshot, Size: 1, Declared: MaxSnapshotBytes + 5}, SnapshotMetadata: &valid})
	if got != "Snapshot ignored: archive is too large (104857605 bytes, limit 104857600)" {
		t.Fatal(got)
	}
}

func TestAnExtractionFailureIsAFileSystemError(t *testing.T) {
	p := newTestProgram(t)
	quiet(t, p)
	writeFile(t, filepath.Join(p.root, "core"), "a file where a directory goes")
	r := p.upload(t, program(t))
	if !strings.HasPrefix(r["UploadFileFail"], "File system error: [Errno 20] Not a directory: ") || r["CompilationStatus"] != "FAILED" {
		t.Fatal(r)
	}
}
