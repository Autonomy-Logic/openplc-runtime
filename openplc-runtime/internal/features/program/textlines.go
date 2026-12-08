// SPDX-License-Identifier: GPL-3.0-only
// Copyright (c) 2026 Autonomy®

package program

import (
	"errors"
	"io"
	"os"
	"syscall"
	"unicode/utf8"
)

// maxConfLine bounds one line of an uploaded configuration file; the rest of a longer line is dropped.
const maxConfLine = 64 << 10

// eachTextLine reads path the way iterating open(path, encoding="utf-8") does: universal newlines,
// each line without its end, and the UnicodeDecodeError text for bytes that are not UTF-8.
func eachTextLine(path string, fn func(line string)) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return err
	}
	if info.IsDir() {
		return &os.PathError{Op: "open", Path: path, Err: syscall.EISDIR}
	}
	var (
		buf     = make([]byte, 32<<10)
		carry   []byte
		line    []byte
		offset  int
		afterCR bool
		pending bool
	)
	flush := func() {
		fn(string(line))
		line = line[:0]
		pending = false
	}
	for {
		n, readErr := f.Read(buf)
		chunk := append(carry, buf[:n]...)
		carry = nil
		if readErr == nil {
			cut := len(chunk)
			for back := 1; back <= 3 && back <= len(chunk); back++ {
				if utf8.RuneStart(chunk[len(chunk)-back]) {
					if !utf8.FullRune(chunk[len(chunk)-back:]) {
						cut = len(chunk) - back
					}
					break
				}
			}
			carry = append([]byte(nil), chunk[cut:]...)
			chunk = chunk[:cut]
		}
		if !utf8.Valid(chunk) {
			return utf8ErrorAt(chunk, offset)
		}
		offset += len(chunk)
		for _, c := range chunk {
			switch {
			case c == '\n' && afterCR:
				afterCR = false
			case c == '\n' || c == '\r':
				flush()
				afterCR = c == '\r'
			default:
				afterCR = false
				pending = true
				if len(line) < maxConfLine {
					line = append(line, c)
				}
			}
		}
		if readErr != nil {
			if pending {
				flush()
			}
			if errors.Is(readErr, io.EOF) {
				return nil
			}
			return readErr
		}
	}
}
