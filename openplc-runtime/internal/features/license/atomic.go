// SPDX-License-Identifier: GPL-3.0-only
// Copyright (c) 2026 Autonomy®

package license

import (
	"os"
	"path/filepath"
)

// Seams for failure tests.
var (
	rename     = os.Rename
	createTemp = os.CreateTemp
)

// fsyncDirectory is atomic_file.fsync_directory: best effort, errors ignored.
func fsyncDirectory(dir string) {
	handle, err := os.Open(dir)
	if err != nil {
		return
	}
	_ = handle.Sync()
	_ = handle.Close()
}

// WriteFileAtomically is atomic_file.write_file_atomically: a fsynced ".license-*.tmp" sibling,
// mode 0644, renamed over path, then the directory fsynced. The temporary is removed on failure.
func WriteFileAtomically(path string, data []byte) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o777); err != nil {
		return err
	}
	tmp, err := createTemp(dir, ".license-*.tmp")
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	fail := func(err error) error {
		_ = tmp.Close()
		_ = os.Remove(tmpPath)
		return err
	}
	if _, err := tmp.Write(data); err != nil {
		return fail(err)
	}
	if err := tmp.Sync(); err != nil {
		return fail(err)
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpPath)
		return err
	}
	if err := os.Chmod(tmpPath, 0o644); err != nil {
		_ = os.Remove(tmpPath)
		return err
	}
	if err := rename(tmpPath, path); err != nil {
		_ = os.Remove(tmpPath)
		return err
	}
	fsyncDirectory(dir)
	return nil
}
