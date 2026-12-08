// SPDX-License-Identifier: GPL-3.0-only
// Copyright (c) 2026 Autonomy®

package program

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestPyIntFollowsPythonInt(t *testing.T) {
	for text, want := range map[string]string{" 5 ": "5", "+7": "7", "-3": "-3", "1_000": "1000", "007": "7"} {
		n, ok := pyInt(text)
		if !ok || n.String() != want {
			t.Fatalf("%q: %v %v", text, n, ok)
		}
	}
	for _, text := range []string{"", "4.5", "lots", "_1", "1_", "1__0", "0x10", strings.Repeat("9", 4301)} {
		if _, ok := pyInt(text); ok {
			t.Fatalf("%q parsed", text)
		}
	}
}

func TestPyPathHelpers(t *testing.T) {
	cases := [][2]string{
		{pyNormpath("/a//b/./c/"), "/a/b/c"}, {pyNormpath("//a"), "//a"}, {pyNormpath("///a/../b"), "/b"},
		{pyDirname("/a/b"), "/a"}, {pyDirname("/a"), "/"}, {pyDirname("a"), ""}, {pyDirname("./x/y"), "./x"},
		{pyJoin("./core/x", "m.json"), "./core/x/m.json"}, {pyJoin("a/", "b"), "a/b"}, {pyJoin("a", "/b"), "/b"},
		{pyBasename("a/b.json"), "b.json"},
	}
	for _, c := range cases {
		if c[0] != c[1] {
			t.Fatalf("%q != %q", c[0], c[1])
		}
	}
	for path, ext := range map[string]string{"a.b.json": ".json", ".bashrc": "", "dir.x/file": "", "app.JS": ".JS"} {
		if _, got := pySplitext(path); got != ext {
			t.Fatalf("%s: %q", path, got)
		}
	}
}

func TestPyReprAndPyOSError(t *testing.T) {
	if got := pyRepr("it's"); got != `"it's"` {
		t.Fatal(got)
	}
	if got := pyRepr("a\nb\x01"); got != `'a\nb\x01'` {
		t.Fatal(got)
	}
	_, err := os.Open("/definitely/missing")
	if got := pyOSError(err); got != "[Errno 2] No such file or directory: '/definitely/missing'" {
		t.Fatal(got)
	}
}

func TestPythonJSONRoundTrip(t *testing.T) {
	value, err := parseJSON([]byte(`{"b": 1, "a": [1.0, 1e16, 1.5e-5, -0, "é\u0001"], "b": true, "c": {}}`))
	if err != nil {
		t.Fatal(err)
	}
	want := `{"b": true, "a": [1.0, 1e+16, 1.5e-05, 0, "\u00e9\u0001"], "c": {}}`
	if got := value.dumps(); got != want {
		t.Fatalf("%s", got)
	}
	if _, err := parseJSON([]byte(`{} x`)); err == nil {
		t.Fatal("extra data accepted")
	}
	if got := jsonStr("😀").dumps(); got != `"\ud83d\ude00"` {
		t.Fatal(got)
	}
}

func TestIsInsideRootResolvesLinksAndSiblings(t *testing.T) {
	dir := t.TempDir()
	root := filepath.Join(dir, "runtime")
	if err := os.MkdirAll(filepath.Join(root, "build"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(dir, filepath.Join(root, "build", "out")); err != nil {
		t.Fatal(err)
	}
	if !isInsideRoot(filepath.Join(root, "build", "new", "x"), root) {
		t.Fatal("a path not yet written inside the root must count")
	}
	if isInsideRoot(filepath.Join(root, "build", "out", "x"), root) {
		t.Fatal("a link out of the root must not count")
	}
	if isInsideRoot(root+"-evil/x", root) {
		t.Fatal("a sibling sharing the prefix must not count")
	}
}

func TestEachTextLineUsesUniversalNewlinesAndReportsBadUTF8(t *testing.T) {
	path := filepath.Join(t.TempDir(), "f")
	writeFile(t, path, "a\r\nb\rc\n\nd")
	var lines []string
	if err := eachTextLine(path, func(l string) { lines = append(lines, l) }); err != nil {
		t.Fatal(err)
	}
	if strings.Join(lines, "|") != "a|b|c||d" {
		t.Fatalf("%q", lines)
	}
	writeFile(t, path, "int_output=\xff\xfe\n")
	err := eachTextLine(path, func(string) {})
	if err == nil || err.Error() != "'utf-8' codec can't decode byte 0xff in position 11: invalid start byte" {
		t.Fatalf("%v", err)
	}
}
