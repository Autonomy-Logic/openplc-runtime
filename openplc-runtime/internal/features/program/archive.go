// SPDX-License-Identifier: GPL-3.0-only
// Copyright (c) 2026 Autonomy®

package program

import (
	"archive/zip"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"unicode"
)

// ArchiveEntry is one zipfile.ZipInfo of an upload.
type ArchiveEntry struct {
	File     *zip.File
	Filename string // ZipInfo.filename: cp437 unless the UTF-8 flag is set, cut at a NUL
}

// Archive is an opened program.zip.
type Archive struct {
	Reader  *zip.Reader
	Entries []ArchiveEntry
}

// cp437High is code page 437 from 0x80 to 0xFF.
const cp437High = "ÇüéâäàåçêëèïîìÄÅÉæÆôöòûùÿÖÜ¢£¥₧ƒáíóúñÑªº¿⌐¬½¼¡«»░▒▓│┤╡╢╖╕╣║╗╝╜╛┐└┴┬├─┼╞╟╚╔╩╦╠═╬╧╨╤╥╙╘╒╓╫╪┘┌█▄▌▐▀αßΓπΣσµτΦΘΩδ∞φε∩≡±≥≤⌠⌡÷≈°∙·√ⁿ²■ "

var cp437Table = []rune(cp437High)

// zipFilename is the ZipInfo.filename zipfile gives an entry.
func zipFilename(f *zip.File) string {
	name := f.Name
	if f.Flags&0x800 == 0 {
		var b strings.Builder
		for i := 0; i < len(name); i++ {
			if c := name[i]; c < 0x80 {
				b.WriteByte(c)
			} else {
				b.WriteRune(cp437Table[c-0x80])
			}
		}
		name = b.String()
	}
	if i := strings.IndexByte(name, 0); i >= 0 {
		name = name[:i]
	}
	return name
}

// OpenArchive opens size bytes of r as a ZIP file; an error means zipfile.is_zipfile would say no.
func OpenArchive(r io.ReaderAt, size int64) (*Archive, error) {
	reader, err := zip.NewReader(r, size)
	if err != nil && !errors.Is(err, zip.ErrInsecurePath) {
		return nil, err
	}
	archive := &Archive{Reader: reader}
	for _, f := range reader.File {
		archive.Entries = append(archive.Entries, ArchiveEntry{File: f, Filename: zipFilename(f)})
	}
	return archive, nil
}

func isMacOSJunk(name string) bool {
	return strings.HasPrefix(name, "__MACOSX/") || strings.HasSuffix(name, ".DS_Store")
}

// ExtractedNames is extracted_names: each file entry with the path safe_extract gives it.
func ExtractedNames(entries []ArchiveEntry) []ExtractedEntry {
	roots := map[string]bool{}
	for _, entry := range entries {
		if isMacOSJunk(entry.Filename) {
			continue
		}
		if first, _, _ := strings.Cut(entry.Filename, "/"); first != "" {
			roots[first] = true
		}
	}
	stripRoot := len(roots) == 1
	var out []ExtractedEntry
	for _, entry := range entries {
		name := strings.ReplaceAll(entry.Filename, `\`, "/")
		if isMacOSJunk(name) || strings.HasSuffix(name, "/") {
			continue
		}
		if stripRoot {
			if _, rest, found := strings.Cut(name, "/"); found {
				name = rest
			}
		}
		out = append(out, ExtractedEntry{File: entry.File, Original: entry.Filename, Name: name})
	}
	return out
}

// printable is _printable: control characters escaped the way unicode_escape writes them.
func printable(text string) string {
	var b strings.Builder
	for _, r := range text {
		if !unicode.Is(unicode.Cc, r) {
			b.WriteRune(r)
			continue
		}
		switch r {
		case '\t':
			b.WriteString(`\t`)
		case '\n':
			b.WriteString(`\n`)
		case '\r':
			b.WriteString(`\r`)
		default:
			fmt.Fprintf(&b, `\x%02x`, r)
		}
	}
	return b.String()
}

func (p *Program) refuse(reason string) {
	reason = printable(reason)
	p.logger.Warn(reason)
	p.State.Log("[ERROR] " + reason + "\n")
	p.State.refuse(reason)
}

var compressionNames = map[uint16]string{12: "bzip2", 14: "lzma"}

// AnalyzeZip is analyze_zip; the reasons for a refusal are in State.Refusals().
func (p *Program) AnalyzeZip(r io.ReaderAt, size int64) (bool, *Archive) {
	p.State.SetStatus(StatusUnzipping)
	archive, err := OpenArchive(r, size)
	if err != nil {
		p.State.Log("[ERROR] Not a valid PLC Program file.\n")
		return false, nil
	}
	safe := true
	var total int64
	for _, entry := range archive.Entries {
		name := entry.Filename
		uncompressed := int64(entry.File.UncompressedSize64)
		compressed := int64(entry.File.CompressedSize64)
		if strings.HasPrefix(name, "/") || strings.Contains(name, "..") || strings.Contains(name, ":") {
			p.refuse(name + ": path outside the program folder")
			safe = false
		}
		if method := entry.File.Method; method != zip.Store && method != zip.Deflate {
			label, ok := compressionNames[method]
			if !ok {
				label = fmt.Sprintf("method %d", method)
			}
			p.refuse(fmt.Sprintf("%s: compression method %s not allowed; use stored or deflate", name, label))
			safe = false
		}
		if uncompressed > p.maxFileSize {
			p.refuse(fmt.Sprintf("%s is %s, over the %s limit per file", name, SizeLabel(uncompressed), SizeLabel(p.maxFileSize)))
			safe = false
		}
		if compressed > 0 && uncompressed > MaxCompression*compressed {
			p.refuse(fmt.Sprintf("%s: compression ratio over %d:1", name, MaxCompression))
			safe = false
		}
		total += uncompressed
	}
	for _, entry := range ExtractedNames(archive.Entries) {
		if !p.cfg.HMI.ExtensionAllowed(entry.Name, DisallowedExt) {
			p.refuse(entry.Name + ": file type not allowed in a program")
			safe = false
		}
	}
	if total > p.maxTotalSize {
		p.refuse(fmt.Sprintf("the program unpacks to %s, over the %s limit", SizeLabel(total), SizeLabel(p.maxTotalSize)))
		safe = false
	}
	if safe {
		p.logger.Debug("ZIP file looks safe to extract (based on static checks).")
	} else {
		p.logger.Warn("ZIP file failed safety checks.")
	}
	return safe, archive
}

// SafeExtract is safe_extract: every extracted name inside destDir, copied in bounded chunks.
func (p *Program) SafeExtract(archive *Archive, destDir string) error {
	p.State.SetStatus(StatusUnzipping)
	buf := make([]byte, ExtractChunkSize)
	for _, entry := range ExtractedNames(archive.Entries) {
		out, err := filepath.Abs(filepath.Join(destDir, entry.Name))
		if err != nil {
			return err
		}
		if !isInsideRoot(out, destDir) {
			continue
		}
		if err := os.MkdirAll(filepath.Dir(out), 0o777); err != nil {
			return err
		}
		if err := extractEntry(entry, out, buf); err != nil {
			return err
		}
		p.logger.Debug("Extracted: " + out)
	}
	return nil
}

func extractEntry(entry ExtractedEntry, out string, buf []byte) error {
	src, err := entry.File.Open()
	if err != nil {
		return zipReadError(err, entry.Original)
	}
	defer src.Close()
	dst, err := os.OpenFile(out, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o666)
	if err != nil {
		return err
	}
	_, copyErr := io.CopyBuffer(onlyWriter{dst}, onlyReader{src}, buf)
	closeErr := dst.Close()
	var writeErr *os.PathError
	if copyErr != nil && !errors.As(copyErr, &writeErr) {
		return zipReadError(copyErr, entry.Original)
	}
	if copyErr != nil {
		return copyErr
	}
	return closeErr
}

// onlyReader and onlyWriter hide ReadFrom and WriteTo so io.CopyBuffer uses the bounded buffer.
type onlyReader struct{ io.Reader }
type onlyWriter struct{ io.Writer }
