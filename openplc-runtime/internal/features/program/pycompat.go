// SPDX-License-Identifier: GPL-3.0-only
// Copyright (c) 2026 Autonomy®

package program

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"math/big"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"unicode"
	"unicode/utf8"
)

// pyError is a Python exception other than OSError, answered as "Unexpected error: <message>".
type pyError struct{ msg string }

func (e *pyError) Error() string { return e.msg }

// isOSError reports whether err is what Python raises as OSError.
func isOSError(err error) bool {
	var pathErr *fs.PathError
	var linkErr *os.LinkError
	var sysErr *os.SyscallError
	var errno syscall.Errno
	return errors.As(err, &pathErr) || errors.As(err, &linkErr) || errors.As(err, &sysErr) || errors.As(err, &errno)
}

// pyOSError formats err the way str(OSError) does: "[Errno 2] No such file or directory: 'path'".
func pyOSError(err error) string {
	var errno syscall.Errno
	if !errors.As(err, &errno) {
		return err.Error()
	}
	text := errno.Error()
	if text != "" {
		r, size := utf8.DecodeRuneInString(text)
		text = string(unicode.ToUpper(r)) + text[size:]
	}
	head := fmt.Sprintf("[Errno %d] %s", int(errno), text)
	var pathErr *fs.PathError
	if errors.As(err, &pathErr) {
		return head + ": " + pyRepr(pathErr.Path)
	}
	var linkErr *os.LinkError
	if errors.As(err, &linkErr) {
		return head + ": " + pyRepr(linkErr.Old) + " -> " + pyRepr(linkErr.New)
	}
	return head
}

// pyErrorText is str(e) for an error raised from the Python code paths.
func pyErrorText(err error) string {
	if isOSError(err) {
		return pyOSError(err)
	}
	return err.Error()
}

// pyRepr is repr() of a str.
func pyRepr(s string) string {
	quote := byte('\'')
	if strings.ContainsRune(s, '\'') && !strings.ContainsRune(s, '"') {
		quote = '"'
	}
	var b strings.Builder
	b.WriteByte(quote)
	for _, r := range s {
		switch {
		case r == '\\':
			b.WriteString(`\\`)
		case r == rune(quote):
			b.WriteByte('\\')
			b.WriteRune(r)
		case r == '\t':
			b.WriteString(`\t`)
		case r == '\n':
			b.WriteString(`\n`)
		case r == '\r':
			b.WriteString(`\r`)
		case pyPrintable(r):
			b.WriteRune(r)
		case r < 0x100:
			fmt.Fprintf(&b, `\x%02x`, r)
		case r < 0x10000:
			fmt.Fprintf(&b, `\u%04x`, r)
		default:
			fmt.Fprintf(&b, `\U%08x`, r)
		}
	}
	b.WriteByte(quote)
	return b.String()
}

// pyPrintable is str.isprintable for one character.
func pyPrintable(r rune) bool {
	return r == ' ' || (unicode.IsPrint(r) && r != utf8.RuneError)
}

// pyBool is str(bool).
func pyBool(v bool) string {
	if v {
		return "True"
	}
	return "False"
}

// pyStrList is str(list_of_str).
func pyStrList(items []string) string {
	quoted := make([]string, len(items))
	for i, item := range items {
		quoted[i] = pyRepr(item)
	}
	return "[" + strings.Join(quoted, ", ") + "]"
}

// maxIntDigits is sys.get_int_max_str_digits(): int() refuses longer decimal strings.
const maxIntDigits = 4300

// pyInt is int(text) for a str: surrounding whitespace, a sign and single underscores between digits.
func pyInt(text string) (*big.Int, bool) {
	s := strings.TrimSpace(text)
	sign := ""
	if s != "" && (s[0] == '+' || s[0] == '-') {
		if s[0] == '-' {
			sign = "-"
		}
		s = s[1:]
	}
	if s == "" || s[0] == '_' || s[len(s)-1] == '_' || strings.Contains(s, "__") {
		return nil, false
	}
	digits := strings.ReplaceAll(s, "_", "")
	if len(digits) > maxIntDigits {
		return nil, false
	}
	for _, c := range digits {
		if c < '0' || c > '9' {
			return nil, false
		}
	}
	n, ok := new(big.Int).SetString(sign+digits, 10)
	return n, ok
}

// pyJoin is os.path.join for two POSIX paths, without the cleaning filepath.Join does.
func pyJoin(a, b string) string {
	if strings.HasPrefix(b, "/") || a == "" {
		return b
	}
	if strings.HasSuffix(a, "/") {
		return a + b
	}
	return a + "/" + b
}

// pyDirname is os.path.dirname.
func pyDirname(p string) string {
	i := strings.LastIndex(p, "/") + 1
	head := p[:i]
	if head != "" && head != strings.Repeat("/", len(head)) {
		head = strings.TrimRight(head, "/")
	}
	return head
}

// pyBasename is os.path.basename.
func pyBasename(p string) string { return p[strings.LastIndex(p, "/")+1:] }

// pySplitext is os.path.splitext: leading dots of the base name do not start an extension.
func pySplitext(p string) (string, string) {
	sep := strings.LastIndex(p, "/")
	dot := strings.LastIndex(p, ".")
	if dot > sep {
		filenameIndex := sep + 1
		for filenameIndex < dot {
			if p[filenameIndex] != '.' {
				return p[:dot], p[dot:]
			}
			filenameIndex++
		}
	}
	return p, ""
}

// pyNormpath is posixpath.normpath.
func pyNormpath(p string) string {
	if p == "" {
		return "."
	}
	initial := 0
	if strings.HasPrefix(p, "/") {
		initial = 1
		if strings.HasPrefix(p, "//") && !strings.HasPrefix(p, "///") {
			initial = 2
		}
	}
	var out []string
	for _, comp := range strings.Split(p, "/") {
		if comp == "" || comp == "." {
			continue
		}
		if comp != ".." || (initial == 0 && len(out) == 0) || (len(out) > 0 && out[len(out)-1] == "..") {
			out = append(out, comp)
		} else if len(out) > 0 {
			out = out[:len(out)-1]
		}
	}
	result := strings.Repeat("/", initial) + strings.Join(out, "/")
	if result == "" {
		return "."
	}
	return result
}

// realpath is os.path.realpath: links of the existing prefix resolved, the rest appended.
func realpath(p string) string {
	abs, err := filepath.Abs(p)
	if err != nil {
		return filepath.Clean(p)
	}
	rest := ""
	current := abs
	for {
		if resolved, err := filepath.EvalSymlinks(current); err == nil {
			if rest == "" {
				return resolved
			}
			return filepath.Join(resolved, rest)
		}
		parent := filepath.Dir(current)
		if parent == current {
			return abs
		}
		rest = filepath.Join(filepath.Base(current), rest)
		current = parent
	}
}

// isInsideRoot is vpp_license_debug.is_inside_root.
func isInsideRoot(path, root string) bool {
	r := realpath(root)
	candidate := realpath(path)
	if candidate == r {
		return true
	}
	if r == string(filepath.Separator) {
		return strings.HasPrefix(candidate, r)
	}
	return strings.HasPrefix(candidate, r+string(filepath.Separator))
}

// exists is os.path.exists.
func exists(p string) bool {
	_, err := os.Stat(p)
	return err == nil
}

// lexists is os.path.lexists.
func lexists(p string) bool {
	_, err := os.Lstat(p)
	return err == nil
}

// isDir is os.path.isdir.
func isDir(p string) bool {
	info, err := os.Stat(p)
	return err == nil && info.IsDir()
}

// isFile is os.path.isfile.
func isFile(p string) bool {
	info, err := os.Stat(p)
	return err == nil && info.Mode().IsRegular()
}

// copy2 is shutil.copy2 between two files: content, permission bits and modification time.
func copy2(src, dst string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	info, err := in.Stat()
	if err != nil {
		return err
	}
	if info.IsDir() {
		return &fs.PathError{Op: "open", Path: src, Err: syscall.EISDIR}
	}
	if isDir(dst) {
		dst = filepath.Join(dst, filepath.Base(src))
	}
	out, err := os.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o666)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		_ = out.Close()
		return err
	}
	if err := out.Close(); err != nil {
		return err
	}
	if err := os.Chmod(dst, info.Mode().Perm()); err != nil {
		return err
	}
	return os.Chtimes(dst, info.ModTime(), info.ModTime())
}

// removeIfExists is the "if os.path.exists(p): os.remove(p)" pattern; true when a file was removed.
func removeIfExists(p string) (bool, error) {
	if !exists(p) {
		return false, nil
	}
	return true, os.Remove(p)
}

// readDirNames lists a directory in the order os.listdir gives.
func readDirNames(dir string) ([]string, error) {
	f, err := os.Open(dir)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	return f.Readdirnames(-1)
}

// splitLines splits text the way Python's universal newlines read it, without the line ends.
func splitLines(text string) []string {
	text = strings.ReplaceAll(text, "\r\n", "\n")
	text = strings.ReplaceAll(text, "\r", "\n")
	lines := strings.Split(text, "\n")
	if len(lines) > 0 && lines[len(lines)-1] == "" {
		lines = lines[:len(lines)-1]
	}
	return lines
}

// utf8Error is the UnicodeDecodeError text of bytes.decode("utf-8") for invalid data.
func utf8Error(data []byte) error { return utf8ErrorAt(data, 0) }

// utf8ErrorAt is utf8Error for data that starts at offset base of the file.
func utf8ErrorAt(data []byte, base int) error {
	for i := 0; i < len(data); {
		r, size := utf8.DecodeRune(data[i:])
		if r != utf8.RuneError || size > 1 {
			i += size
			continue
		}
		reason := "invalid start byte"
		b := data[i]
		if b >= 0xC2 && b <= 0xF4 {
			if utf8.FullRune(data[i:]) {
				reason = "invalid continuation byte"
			} else {
				reason = "unexpected end of data"
			}
		}
		return &pyError{fmt.Sprintf("'utf-8' codec can't decode byte 0x%02x in position %d: %s", b, base+i, reason)}
	}
	return nil
}

// replaceInvalidUTF8 is bytes.decode("utf-8", errors="replace").
func replaceInvalidUTF8(data []byte) string {
	if utf8.Valid(data) {
		return string(data)
	}
	var b strings.Builder
	for i := 0; i < len(data); {
		r, size := utf8.DecodeRune(data[i:])
		if r == utf8.RuneError && size <= 1 {
			b.WriteRune(utf8.RuneError)
			i++
			continue
		}
		b.Write(data[i : i+size])
		i += size
	}
	return b.String()
}
