// SPDX-License-Identifier: GPL-3.0-only
// Copyright (c) 2026 Autonomy®

package program

import (
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func newSnapshots(t *testing.T) (*Snapshots, *strings.Builder) {
	logs := &strings.Builder{}
	return NewSnapshots(filepath.Join(t.TempDir(), "project_snapshot"), slog.New(slog.NewTextHandler(logs, nil))), logs
}

func metadata(t *testing.T, overrides string) jsonValue {
	t.Helper()
	raw, err := parseJSON([]byte(`{"formatVersion": 1, "projectName": "Traffic Light", "editorVersion": "4.2.0", ` +
		`"uploadedBy": "admin", "timestamp": "2026-08-31T12:00:00Z", ` +
		`"libraries": [{"name": "Motion", "version": "1.2.0", "hash": "abc123"}]` + overrides + `}`))
	if err != nil {
		t.Fatal(err)
	}
	record, err := NormalizeMetadata(raw)
	if err != nil {
		t.Fatal(err)
	}
	return record
}

func stage(t *testing.T, s *Snapshots, blob string, meta jsonValue) {
	t.Helper()
	if err := s.Stage(strings.NewReader(blob), int64(len(blob)), meta); err != nil {
		t.Fatal(err)
	}
}

func storeSnapshot(t *testing.T, s *Snapshots, blob, overrides string) {
	t.Helper()
	stage(t, s, blob, metadata(t, overrides))
	if !s.Promote() {
		t.Fatal("promote failed")
	}
}

func TestSnapshotCycle(t *testing.T) {
	s, _ := newSnapshots(t)
	if s.HasSnapshot() || len(s.AdvertisedFields()) != 0 {
		t.Fatal("fresh device")
	}
	stage(t, s, "payload", metadata(t, ""))
	if s.HasSnapshot() {
		t.Fatal("a staged snapshot is not yet readable")
	}
	if !s.Promote() || readFile(t, s.BlobPath()) != "payload" {
		t.Fatal("promote")
	}
	record, _ := s.ReadMetadata()
	if record.vals["projectName"].str != "Traffic Light" || record.vals["sizeBytes"].num != "7" {
		t.Fatal(record.dumps())
	}
	want := `{"formatVersion": 1, "projectName": "Traffic Light", "editorVersion": "4.2.0", "uploadedBy": "admin", ` +
		`"timestamp": "2026-08-31T12:00:00Z", "libraries": [{"name": "Motion", "version": "1.2.0", "hash": "abc123"}], "sizeBytes": 7}`
	if got := readFile(t, filepath.Join(s.Dir, "project.json")); got != want {
		t.Fatalf("%s", got)
	}
	s.Clear()
	if s.HasSnapshot() || s.Promote() {
		t.Fatal("clear")
	}
}

func TestDiscardAndStrandedSnapshots(t *testing.T) {
	s, _ := newSnapshots(t)
	storeSnapshot(t, s, "first", `, "projectName": "First"`)
	s.Clear()
	stage(t, s, "second", metadata(t, `, "projectName": "Second"`))
	s.DiscardStaged()
	if s.HasSnapshot() || s.Promote() {
		t.Fatal("a failed build after a successful one leaves nothing")
	}
	stage(t, s, "stranded", metadata(t, ""))
	s.Clear()
	if s.Promote() {
		t.Fatal("a stranded staged snapshot must not be promoted")
	}
}

func TestAnOversizedSnapshotIsRefused(t *testing.T) {
	s, _ := newSnapshots(t)
	err := s.Stage(strings.NewReader(""), MaxSnapshotBytes+1, metadata(t, ""))
	if _, ok := err.(*SnapshotError); !ok || s.HasSnapshot() {
		t.Fatal(err)
	}
}

func TestMetadataWithoutItsBlobDescribesNothingAndABlobWithoutMetadataIsLogged(t *testing.T) {
	s, logs := newSnapshots(t)
	storeSnapshot(t, s, "x", "")
	if err := os.Remove(s.BlobPath()); err != nil {
		t.Fatal(err)
	}
	if s.HasSnapshot() {
		t.Fatal("metadata alone is not a snapshot")
	}
	storeSnapshot(t, s, "x", "")
	if err := os.Remove(filepath.Join(s.Dir, "project.json")); err != nil {
		t.Fatal(err)
	}
	if _, ok := s.ReadMetadata(); ok || !strings.Contains(logs.String(), "no metadata beside it") {
		t.Fatal(logs.String())
	}
}

func TestNormalizeMetadata(t *testing.T) {
	for _, raw := range []string{`{"formatVersion": 1, "projectName": "  "}`, `{"projectName": "P"}`, `["not"]`,
		`{"formatVersion": 0, "projectName": "P"}`, `{"formatVersion": 1.0, "projectName": "P"}`} {
		value, _ := parseJSON([]byte(raw))
		if _, err := NormalizeMetadata(value); err == nil {
			t.Fatal(raw)
		}
	}
	value, _ := parseJSON([]byte(`{"formatVersion": 1, "projectName": "Line\nBreak\tProject", "somethingElse": 1, ` +
		`"libraries": ["x", {"version": "1.0"}, {"name": "Real"}]}`))
	record, err := NormalizeMetadata(value)
	if err != nil {
		t.Fatal(err)
	}
	want := `{"formatVersion": 1, "projectName": "LineBreakProject", "editorVersion": "", "uploadedBy": "", ` +
		`"timestamp": "", "libraries": [{"name": "Real", "version": "", "hash": ""}]}`
	if got := record.dumps(); got != want {
		t.Fatal(got)
	}
	value, _ = parseJSON([]byte(`{"formatVersion": true, "projectName": "P"}`))
	if _, err := NormalizeMetadata(value); err != nil {
		t.Fatal("a bool is an int in Python")
	}
}

func TestAdvertisedFieldsFollowEveryChange(t *testing.T) {
	s, _ := newSnapshots(t)
	storeSnapshot(t, s, "a", `, "projectName": "First"`)
	if got := s.AdvertisedFields(); got["project_name"] != "First" || got["project_timestamp"] != "2026-08-31T12:00:00Z" || len(got) != 2 {
		t.Fatal(got)
	}
	s.Clear()
	storeSnapshot(t, s, "b", `, "projectName": "Second"`)
	if s.AdvertisedFields()["project_name"] != "Second" {
		t.Fatal("cache not refreshed")
	}
	stage(t, s, "c", metadata(t, `, "projectName": "Building"`))
	if len(s.AdvertisedFields()) != 0 {
		t.Fatal("a staged project is never advertised")
	}
	fields := s.AdvertisedFields()
	fields["project_name"] = "tampered"
	if len(s.AdvertisedFields()) != 0 {
		t.Fatal("caller mutated the cache")
	}
}
