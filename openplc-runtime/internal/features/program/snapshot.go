// SPDX-License-Identifier: GPL-3.0-only
// Copyright (c) 2026 Autonomy®

package program

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"unicode/utf8"
)

const (
	snapshotMaxStringLen = 512
	snapshotMaxLibraries = 256
)

// SnapshotError is project_snapshot.SnapshotError.
type SnapshotError struct{ msg string }

func (e *SnapshotError) Error() string { return e.msg }

// Snapshots is project_snapshot.py: the staged and the promoted source project of the running program.
type Snapshots struct {
	Dir    string
	logger *slog.Logger

	mu         sync.Mutex
	advertised map[string]string
}

// NewSnapshots stores snapshots in dir (PERSISTENT_DATA_DIR/project_snapshot).
func NewSnapshots(dir string, logger *slog.Logger) *Snapshots {
	return &Snapshots{Dir: dir, logger: logger}
}

func (s *Snapshots) promotedBlob() string { return filepath.Join(s.Dir, "project.zip") }
func (s *Snapshots) promotedMeta() string { return filepath.Join(s.Dir, "project.json") }
func (s *Snapshots) stagedBlob() string   { return filepath.Join(s.Dir, "staged.zip") }
func (s *Snapshots) stagedMeta() string   { return filepath.Join(s.Dir, "staged.json") }

// BlobPath is blob_path.
func (s *Snapshots) BlobPath() string { return s.promotedBlob() }

func (s *Snapshots) forget() {
	s.mu.Lock()
	s.advertised = nil
	s.mu.Unlock()
}

// cleanString is _clean_string: printable characters only, trimmed, at most 512 characters.
func cleanString(value jsonValue, present bool) string {
	if !present || value.kind != jsonString {
		return ""
	}
	var b strings.Builder
	for _, r := range value.str {
		if pyPrintable(r) {
			b.WriteRune(r)
		}
	}
	cleaned := strings.Trim(b.String(), " ")
	if utf8.RuneCountInString(cleaned) > snapshotMaxStringLen {
		cleaned = string([]rune(cleaned)[:snapshotMaxStringLen])
	}
	return cleaned
}

// NormalizeMetadata is normalize_metadata: the record the device serves, unknown keys dropped.
func NormalizeMetadata(raw jsonValue) (jsonValue, error) {
	if raw.kind != jsonObject {
		return jsonValue{}, &SnapshotError{"Snapshot metadata must be a JSON object"}
	}
	libraries := jsonValue{kind: jsonArray, items: []jsonValue{}}
	if list, ok := raw.get("libraries"); ok && list.kind == jsonArray {
		items := list.items
		if len(items) > snapshotMaxLibraries {
			items = items[:snapshotMaxLibraries]
		}
		for _, entry := range items {
			if entry.kind != jsonObject {
				continue
			}
			name := cleanString(entry.get("name"))
			if name == "" {
				continue
			}
			lib := newJSONObject()
			lib.set("name", jsonStr(name))
			lib.set("version", jsonStr(cleanString(entry.get("version"))))
			lib.set("hash", jsonStr(cleanString(entry.get("hash"))))
			libraries.items = append(libraries.items, lib)
		}
	}
	formatVersion, ok := raw.get("formatVersion")
	if !ok || !isPositiveInt(formatVersion) {
		return jsonValue{}, &SnapshotError{"Snapshot metadata needs an integer formatVersion of 1 or more"}
	}
	projectName := cleanString(raw.get("projectName"))
	if projectName == "" {
		return jsonValue{}, &SnapshotError{"Snapshot metadata needs a projectName"}
	}
	record := newJSONObject()
	record.set("formatVersion", formatVersion)
	record.set("projectName", jsonStr(projectName))
	record.set("editorVersion", jsonStr(cleanString(raw.get("editorVersion"))))
	record.set("uploadedBy", jsonStr(cleanString(raw.get("uploadedBy"))))
	record.set("timestamp", jsonStr(cleanString(raw.get("timestamp"))))
	record.set("libraries", libraries)
	return record, nil
}

// isPositiveInt is isinstance(v, int) and v >= 1; a bool is an int in Python, so true passes.
func isPositiveInt(v jsonValue) bool {
	if v.kind == jsonBool {
		return v.b
	}
	if !v.isInt() {
		return false
	}
	return !strings.HasPrefix(v.num, "-") && strings.Trim(v.num, "0") != ""
}

// Clear is clear: the stored and any staged snapshot are removed.
func (s *Snapshots) Clear() {
	s.forget()
	if err := os.RemoveAll(s.Dir); err != nil {
		s.logger.Warn("Could not clear the stored project snapshot: " + pyErrorText(err))
	}
}

// Stage is stage: size bytes of blob, with metadata, await a successful build.
func (s *Snapshots) Stage(blob io.Reader, size int64, metadata jsonValue) error {
	s.forget()
	if size > MaxSnapshotBytes {
		return &SnapshotError{fmt.Sprintf("Project snapshot is too large (%d bytes, limit %d)", size, MaxSnapshotBytes)}
	}
	record := newJSONObject()
	for _, key := range metadata.keys {
		record.set(key, metadata.vals[key])
	}
	record.set("sizeBytes", jsonInt(size))
	s.Clear()
	if err := os.MkdirAll(s.Dir, 0o777); err != nil {
		return err
	}
	if err := s.writeStaged(blob, record); err != nil {
		s.Clear()
		return &SnapshotError{"Could not store the project snapshot: " + pyErrorText(err)}
	}
	s.logger.Info(fmt.Sprintf("Project snapshot staged (%d bytes)", size))
	return nil
}

func (s *Snapshots) writeStaged(blob io.Reader, record jsonValue) error {
	out, err := os.Create(s.stagedBlob())
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, blob); err != nil {
		_ = out.Close()
		return err
	}
	if err := out.Close(); err != nil {
		return err
	}
	return os.WriteFile(s.stagedMeta(), []byte(record.dumps()), 0o666)
}

// Promote is promote: the staged snapshot becomes the stored one; false when none was staged.
func (s *Snapshots) Promote() bool {
	s.forget()
	if !exists(s.stagedBlob()) || !exists(s.stagedMeta()) {
		return false
	}
	if err := os.Rename(s.stagedBlob(), s.promotedBlob()); err == nil {
		err = os.Rename(s.stagedMeta(), s.promotedMeta())
		if err == nil {
			s.logger.Info("Project snapshot promoted")
			return true
		}
		s.logger.Error("Could not promote the staged project snapshot: " + pyErrorText(err))
	} else {
		s.logger.Error("Could not promote the staged project snapshot: " + pyErrorText(err))
	}
	s.DiscardStaged()
	return false
}

// DiscardStaged is discard_staged.
func (s *Snapshots) DiscardStaged() {
	s.forget()
	for _, path := range []string{s.stagedBlob(), s.stagedMeta()} {
		if err := os.Remove(path); err != nil && !errors.Is(err, fs.ErrNotExist) {
			s.logger.Warn("Could not discard the staged project snapshot: " + pyErrorText(err))
		}
	}
}

// maxMetadataBytes bounds the stored metadata file read; normalize_metadata keeps it far smaller.
const maxMetadataBytes = 4 << 20

// ReadMetadata is read_metadata: the stored record, ok false when none is stored.
func (s *Snapshots) ReadMetadata() (jsonValue, bool) {
	f, err := os.Open(s.promotedMeta())
	if errors.Is(err, fs.ErrNotExist) {
		if exists(s.promotedBlob()) {
			s.logger.Warn(fmt.Sprintf("A stored project archive exists with no metadata beside it "+
				"(%s). It is being reported as no stored project; the next "+
				"upload will clear it. This is what an interrupted promote "+
				"leaves behind.", s.promotedBlob()))
		}
		return jsonValue{}, false
	}
	if err != nil {
		s.logger.Warn("Stored project snapshot metadata is unreadable: " + pyErrorText(err))
		return jsonValue{}, false
	}
	data, err := io.ReadAll(io.LimitReader(f, maxMetadataBytes))
	_ = f.Close()
	if err == nil {
		err = utf8Error(data)
	}
	var record jsonValue
	if err == nil {
		record, err = parseJSON(data)
	}
	if err != nil {
		s.logger.Warn("Stored project snapshot metadata is unreadable: " + pyErrorText(err))
		return jsonValue{}, false
	}
	if record.kind != jsonObject || !exists(s.promotedBlob()) {
		return jsonValue{}, false
	}
	return record, true
}

// HasSnapshot is has_snapshot.
func (s *Snapshots) HasSnapshot() bool {
	_, ok := s.ReadMetadata()
	return ok
}

// AdvertisedFields is advertised_fields: project_name and project_timestamp for the discovery reply,
// empty when no project is stored. The caller gets its own copy.
func (s *Snapshots) AdvertisedFields() map[string]string {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.advertised == nil {
		fields := map[string]string{}
		if record, ok := s.ReadMetadata(); ok {
			fields["project_name"] = advertisedString(record, "projectName")
			fields["project_timestamp"] = advertisedString(record, "timestamp")
		}
		s.advertised = fields
	}
	out := make(map[string]string, len(s.advertised))
	for k, v := range s.advertised {
		out[k] = v
	}
	return out
}

func advertisedString(record jsonValue, key string) string {
	value, ok := record.get(key)
	if !ok {
		return ""
	}
	return value.pyStr()
}
