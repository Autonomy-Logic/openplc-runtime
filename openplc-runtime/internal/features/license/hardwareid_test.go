// SPDX-License-Identifier: GPL-3.0-only
// Copyright (c) 2026 Autonomy®

package license

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"testing"
)

var (
	testID     = "hw2:" + strings.Repeat("a", 64)
	otherID    = "hw2:" + strings.Repeat("b", 64)
	testRecord = testID + "\nserial " + strings.Repeat("1", 64) + "\nmac " + strings.Repeat("2", 64) + "\ncpu " + strings.Repeat("3", 64) + "\n"
	repoRoot   = func() string {
		_, file, _, _ := runtime.Caller(0)
		return filepath.Join(filepath.Dir(file), "../../../..")
	}()
	hwidScript  = filepath.Join(repoRoot, "scripts", "hardware-id.sh")
	vectorsPath = filepath.Join(repoRoot, "tests", "pytest", "hardware_id", "vectors.json")
)

func newHardwareID(t *testing.T) *HardwareID {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "data")
	if err := os.Mkdir(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	return NewHardwareID(dir, hwidScript, discardLogger())
}

func write(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestParseRecord(t *testing.T) {
	record := ParseRecord(testRecord)
	if record == nil || record.Value != testID {
		t.Fatalf("record %+v", record)
	}
	var kinds []string
	for _, e := range record.Elements {
		kinds = append(kinds, e.Kind)
	}
	if !reflect.DeepEqual(kinds, []string{"serial", "mac", "cpu"}) {
		t.Fatalf("kinds %v", kinds)
	}
}

func TestMalformedRecordsAreIgnored(t *testing.T) {
	for _, text := range []string{
		"", "hw2:abc\n", strings.ToUpper(testID) + "\n", testID + "\nwifi " + strings.Repeat("1", 64) + "\n",
		testID + "\nmac 12\n", "\n\n", "mac " + strings.Repeat("2", 64) + "\n" + testID + "\n",
	} {
		if ParseRecord(text) != nil {
			t.Errorf("%q must be refused", text)
		}
	}
}

func TestRecordWhitespaceIsIgnored(t *testing.T) {
	for _, text := range []string{"  " + testID + " \r\n\n mac " + strings.Repeat("2", 64) + "\n", testID + "\n", testID + "\x0cmac " + strings.Repeat("2", 64)} {
		if ParseRecord(text) == nil {
			t.Errorf("%q must parse", text)
		}
	}
}

func TestStoredRecordIsAdvertised(t *testing.T) {
	h := newHardwareID(t)
	if h.Current() != nil {
		t.Fatal("no record means nil")
	}
	write(t, h.StoredPath, testRecord+"instance "+strings.Repeat("4", 64)+"\n")
	record := h.Current()
	if record == nil || record.Value != testID || record.Elements[len(record.Elements)-1].Kind != "instance" {
		t.Fatalf("record %+v", record)
	}
}

type recorder struct {
	calls  [][]string
	record string
	code   int
	err    error
}

func (r *recorder) run(_ context.Context, args []string) (int, error) {
	r.calls = append(r.calls, args)
	if r.err != nil {
		return 0, r.err
	}
	if r.code == 0 {
		if err := os.WriteFile(args[len(args)-1], []byte(r.record), 0o644); err != nil {
			return 0, err
		}
	}
	return r.code, nil
}

func TestEnsureStoredRunsTheScript(t *testing.T) {
	h := newHardwareID(t)
	rec := &recorder{record: testRecord}
	h.Run = rec.run
	h.EnsureStored(context.Background())
	want := [][]string{{"bash", hwidScript, "--store", h.StoredPath}}
	if !reflect.DeepEqual(rec.calls, want) || h.Current().Value != testID {
		t.Fatalf("calls %v", rec.calls)
	}
	h.EnsureStored(context.Background())
	if len(rec.calls) != 2 {
		t.Fatal("the record is recomputed on every start")
	}
}

func TestEnsureStoredReplacesAClonedRecord(t *testing.T) {
	h := newHardwareID(t)
	write(t, h.StoredPath, strings.Replace(testRecord, testID, otherID, 1))
	h.Run = (&recorder{record: testRecord}).run
	h.EnsureStored(context.Background())
	if h.Current().Value != testID {
		t.Fatal("the cloned record must be replaced")
	}
}

func TestEnsureStoredSurvivesAFailingScript(t *testing.T) {
	h := newHardwareID(t)
	write(t, h.StoredPath, testRecord)
	h.Run = (&recorder{err: errors.New("no bash")}).run
	h.EnsureStored(context.Background())
	h.Run = (&recorder{code: 2}).run
	h.EnsureStored(context.Background())
	if h.Current().Value != testID {
		t.Fatal("the stored record must be kept")
	}
}

// Real-script cases of test_hardware_id_endpoint.py; they need bash.

type vector struct {
	Name  string            `json:"name"`
	Files map[string]string `json:"files"`
	Links map[string]string `json:"links"`
	ID    *string           `json:"id"`
}

func buildVector(t *testing.T, root, name string) string {
	t.Helper()
	raw, err := os.ReadFile(vectorsPath)
	if err != nil {
		t.Fatal(err)
	}
	var doc struct{ Vectors []vector }
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatal(err)
	}
	for _, v := range doc.Vectors {
		if v.Name != name {
			continue
		}
		for rel, content := range v.Files {
			write(t, filepath.Join(root, rel), content)
		}
		for rel, target := range v.Links {
			path := filepath.Join(root, rel)
			if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(target, path); err != nil {
				t.Fatal(err)
			}
		}
		if v.ID == nil {
			return ""
		}
		return *v.ID
	}
	t.Fatalf("no vector %s", name)
	return ""
}

func needBash(t *testing.T) {
	t.Helper()
	if _, err := exec.LookPath("bash"); err != nil {
		t.Skip("bash is not installed")
	}
}

func TestRealScriptReplacesAClonedRecord(t *testing.T) {
	needBash(t)
	h := newHardwareID(t)
	root := filepath.Join(t.TempDir(), "hw")
	id := buildVector(t, root, "raspberry-pi")
	t.Setenv("OPENPLC_HWID_ROOT", root)
	t.Setenv("OPENPLC_HWID_ELEMENTS_FILE", filepath.Join(root, "none"))
	write(t, h.StoredPath, testRecord)
	h.EnsureStored(context.Background())
	if record := h.Current(); record == nil || record.Value != id {
		t.Fatalf("record %+v, want %s", record, id)
	}
}

func TestRealScriptKeepsTheRecordWhenNothingIsComputable(t *testing.T) {
	needBash(t)
	h := newHardwareID(t)
	empty := t.TempDir()
	t.Setenv("OPENPLC_HWID_ROOT", empty)
	t.Setenv("OPENPLC_HWID_ELEMENTS_FILE", filepath.Join(empty, "none"))
	write(t, h.StoredPath, testRecord)
	h.EnsureStored(context.Background())
	raw, err := os.ReadFile(h.StoredPath)
	if err != nil || string(raw) != testRecord {
		t.Fatalf("record changed: %q %v", raw, err)
	}
	write(t, h.StoredPath, "garbage\n")
	h.EnsureStored(context.Background())
	if h.Current() != nil {
		t.Fatal("garbage must not become a record")
	}
}

func TestRealScriptAddsTheElementsFile(t *testing.T) {
	needBash(t)
	h := newHardwareID(t)
	empty := t.TempDir()
	elements := filepath.Join(t.TempDir(), "elements")
	write(t, elements, "instance "+strings.Repeat("4", 64)+"\n")
	t.Setenv("OPENPLC_HWID_ROOT", empty)
	t.Setenv("OPENPLC_HWID_ELEMENTS_FILE", elements)
	h.EnsureStored(context.Background())
	record := h.Current()
	if record == nil || len(record.Elements) != 1 || record.Elements[0].Kind != "instance" {
		t.Fatalf("record %+v", record)
	}
}

func TestShellAndGoAgreeOnWellFormedRecords(t *testing.T) {
	needBash(t)
	for _, text := range []string{
		testRecord, "  " + testID + " \r\n\n mac " + strings.Repeat("2", 64) + "\n", testID + "\n", "", "\n\n",
		"hw2:abc\n", strings.ToUpper(testID) + "\n", testID + "\nwifi " + strings.Repeat("1", 64) + "\n",
		testID + "\nmac 12\n", "mac " + strings.Repeat("2", 64) + "\n" + testID + "\n",
	} {
		target := filepath.Join(t.TempDir(), "hardware-id")
		write(t, target, text)
		script := `set -euo pipefail; source "` + hwidScript + `"; hw2_record_ok "` + target + `"`
		shellOK := exec.Command("bash", "-c", script).Run() == nil
		if shellOK != (ParseRecord(text) != nil) {
			t.Errorf("%q: shell %v", text, shellOK)
		}
	}
}
