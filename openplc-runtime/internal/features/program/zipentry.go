// SPDX-License-Identifier: GPL-3.0-only
// Copyright (c) 2026 Autonomy®

package program

import (
	"archive/zip"
	"bytes"
	"errors"
	"fmt"
	"io"
)

const mb = 1 << 20

// EntryTooLargeError is zip_entry.EntryTooLargeError.
type EntryTooLargeError struct{ msg string }

func (e *EntryTooLargeError) Error() string { return e.msg }

// SizeLabel is zip_entry.size_label: MB from 1 MB, KB from 1 KB, bytes below; one decimal unless whole.
func SizeLabel(size int64) string {
	for _, unit := range []struct {
		size int64
		name string
	}{{mb, "MB"}, {1024, "KB"}} {
		if size >= unit.size {
			if size%unit.size == 0 {
				return fmt.Sprintf("%d %s", size/unit.size, unit.name)
			}
			return fmt.Sprintf("%s %s", pyRound1(float64(size)/float64(unit.size)), unit.name)
		}
	}
	return fmt.Sprintf("%d bytes", size)
}

// pyRound1 is f"{value:.1f}".
func pyRound1(value float64) string { return fmt.Sprintf("%.1f", value) }

// ReadEntryBounded is zip_entry.read_entry_bounded: at most limit+1 bytes are decompressed.
func ReadEntryBounded(entry *zip.File, name string, limit int64) ([]byte, error) {
	tooLarge := &EntryTooLargeError{fmt.Sprintf("%s is over the %s limit", name, SizeLabel(limit))}
	if entry.UncompressedSize64 > uint64(limit) {
		return nil, tooLarge
	}
	rc, err := entry.Open()
	if err != nil {
		return nil, zipReadError(err, name)
	}
	defer rc.Close()
	var buf bytes.Buffer
	if _, err := io.Copy(&buf, io.LimitReader(rc, limit+1)); err != nil {
		return nil, zipReadError(err, name)
	}
	if int64(buf.Len()) > limit {
		return nil, tooLarge
	}
	return buf.Bytes(), nil
}

// zipReadError is the BadZipFile zipfile raises for an entry whose data does not match its header.
func zipReadError(err error, name string) error {
	if errors.Is(err, zip.ErrChecksum) || errors.Is(err, zip.ErrFormat) {
		return &pyError{"Bad CRC-32 for file " + pyRepr(name)}
	}
	return &pyError{err.Error()}
}
