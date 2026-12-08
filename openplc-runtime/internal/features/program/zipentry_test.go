// SPDX-License-Identifier: GPL-3.0-only
// Copyright (c) 2026 Autonomy®

package program

import (
	"archive/zip"
	"bytes"
	"encoding/binary"
	"errors"
	"strings"
	"testing"
)

func singleEntry(t *testing.T, blob []byte) *zip.File {
	t.Helper()
	reader, err := zip.NewReader(bytes.NewReader(blob), int64(len(blob)))
	if err != nil {
		t.Fatal(err)
	}
	return reader.File[0]
}

func TestAnEntryWithinTheLimitIsReturnedWhole(t *testing.T) {
	data := strings.Repeat("x", 1000)
	f := singleEntry(t, makeZip(t, zip.Deflate, files("conf/a.json", data)...))
	got, err := ReadEntryBounded(f, "conf/a.json", 1000)
	if err != nil || string(got) != data {
		t.Fatalf("%v", err)
	}
}

func TestAnEntryPastTheLimitIsRefusedWithItsNameAndLimit(t *testing.T) {
	f := singleEntry(t, makeZip(t, zip.Deflate, files("conf/a.json", strings.Repeat("x", 2048))...))
	_, err := ReadEntryBounded(f, "conf/a.json", 1024)
	var tooLarge *EntryTooLargeError
	if !errors.As(err, &tooLarge) || err.Error() != "conf/a.json is over the 1 KB limit" {
		t.Fatalf("%v", err)
	}
}

func TestAnEntryThatDeclaresLessThanItHoldsIsNeverReadUnbounded(t *testing.T) {
	raw := makeZip(t, zip.Deflate, zipFile{name: "conf/a.json", data: make([]byte, 4*mb)})
	local := bytes.Index(raw, []byte("PK\x03\x04"))
	central := bytes.Index(raw, []byte("PK\x01\x02"))
	binary.LittleEndian.PutUint32(raw[central+24:], 200)
	if local >= 0 {
		binary.LittleEndian.PutUint32(raw[local+22:], 200)
	}
	f := singleEntry(t, raw)
	_, err := ReadEntryBounded(f, "conf/a.json", 1024)
	var tooLarge *EntryTooLargeError
	if err == nil || errors.As(err, &tooLarge) || err.Error() != "Bad CRC-32 for file 'conf/a.json'" {
		t.Fatalf("%v", err)
	}
}

func TestSizeLabel(t *testing.T) {
	for size, label := range map[int64]string{128 * mb: "128 MB", 3 * mb / 2: "1.5 MB", 16 * 1024: "16 KB", 1536: "1.5 KB", 1000: "1000 bytes"} {
		if got := SizeLabel(size); got != label {
			t.Fatalf("%d: %q", size, got)
		}
	}
}
