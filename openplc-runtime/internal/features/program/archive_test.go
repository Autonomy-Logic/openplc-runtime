// SPDX-License-Identifier: GPL-3.0-only
// Copyright (c) 2026 Autonomy®

package program

import (
	"archive/zip"
	"bytes"
	"crypto/rand"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func random(t *testing.T, n int) []byte {
	t.Helper()
	buf := make([]byte, n)
	if _, err := rand.Read(buf); err != nil {
		t.Fatal(err)
	}
	return buf
}

func analyze(p *testProgram, blob []byte) (bool, *Archive) {
	return p.AnalyzeZip(bytes.NewReader(blob), int64(len(blob)))
}

func TestLimitsFitTheDebugFilesOfALargeProject(t *testing.T) {
	if MaxFileSize != 128*mb || MaxTotalSize != 512*mb {
		t.Fatal("limits changed")
	}
}

func TestADebugMapOverTenMegabytesIsAccepted(t *testing.T) {
	p := newTestProgram(t)
	blob := makeZip(t, zip.Deflate, zipFile{name: "program.cpp"}, zipFile{name: "debug-map.json", data: random(t, 12*mb)})
	if safe, _ := analyze(p, blob); !safe || len(p.State.Refusals()) != 0 {
		t.Fatalf("refused: %v", p.State.Refusals())
	}
}

func TestAFileOverTheLimitIsRefusedWithItsNameAndSize(t *testing.T) {
	p := newTestProgram(t)
	p.maxFileSize = mb
	blob := makeZip(t, zip.Deflate, zipFile{name: "program.cpp"}, zipFile{name: "debug-map.json", data: random(t, 2*mb)})
	safe, _ := analyze(p, blob)
	want := []string{"debug-map.json is 2 MB, over the 1 MB limit per file"}
	if safe || !reflect.DeepEqual(p.State.Refusals(), want) {
		t.Fatalf("%v %v", safe, p.State.Refusals())
	}
}

func TestAProgramOverTheTotalLimitIsRefusedWithItsSize(t *testing.T) {
	p := newTestProgram(t)
	p.maxTotalSize = 3 * mb
	var parts []zipFile
	for i := 0; i < 4; i++ {
		parts = append(parts, zipFile{name: "part" + string(rune('0'+i)) + ".cpp", data: random(t, mb)})
	}
	safe, _ := analyze(p, makeZip(t, zip.Deflate, parts...))
	want := []string{"the program unpacks to 4 MB, over the 3 MB limit"}
	if safe || !reflect.DeepEqual(p.State.Refusals(), want) {
		t.Fatalf("%v %v", safe, p.State.Refusals())
	}
}

func TestADisallowedFileTypeIsNamed(t *testing.T) {
	p := newTestProgram(t)
	safe, _ := analyze(p, makeZip(t, zip.Deflate, files("program.cpp", "", "tools/run.sh", "")...))
	want := []string{"tools/run.sh: file type not allowed in a program"}
	if safe || !reflect.DeepEqual(p.State.Refusals(), want) {
		t.Fatalf("%v %v", safe, p.State.Refusals())
	}
}

func TestClearForgetsTheRefusals(t *testing.T) {
	p := newTestProgram(t)
	analyze(p, makeZip(t, zip.Deflate, files("run.sh", "")...))
	p.State.Clear()
	if len(p.State.Refusals()) != 0 {
		t.Fatal("refusals kept")
	}
}

func TestExtractionWritesEveryEntry(t *testing.T) {
	p := newTestProgram(t)
	payload := random(t, 5*ExtractChunkSize+123)
	blob := makeZip(t, zip.Deflate, zipFile{name: "debug-map.json", data: payload}, zipFile{name: "program.cpp", data: []byte("int x;")})
	safe, archive := analyze(p, blob)
	if !safe {
		t.Fatal("refused")
	}
	dest := t.TempDir()
	if err := p.SafeExtract(archive, dest); err != nil {
		t.Fatal(err)
	}
	if got, _ := os.ReadFile(filepath.Join(dest, "debug-map.json")); !bytes.Equal(got, payload) {
		t.Fatal("payload differs")
	}
	if readFile(t, filepath.Join(dest, "program.cpp")) != "int x;" {
		t.Fatal("program differs")
	}
}

func TestAnEntryCompressedOtherThanStoredOrDeflateIsRefused(t *testing.T) {
	for method, label := range map[uint16]string{12: "bzip2", 14: "lzma", 99: "method 99"} {
		p := newTestProgram(t)
		var buf bytes.Buffer
		zw := zip.NewWriter(&buf)
		zw.RegisterCompressor(method, func(w io.Writer) (io.WriteCloser, error) { return nopWriteCloser{w}, nil })
		for _, f := range []zipFile{{name: "program.cpp", method: zip.Store}, {name: "debug-map.json", data: make([]byte, 4096), method: method}} {
			w, err := zw.CreateHeader(&zip.FileHeader{Name: f.name, Method: f.method})
			if err != nil {
				t.Fatal(err)
			}
			if _, err := w.Write(f.data); err != nil {
				t.Fatal(err)
			}
		}
		if err := zw.Close(); err != nil {
			t.Fatal(err)
		}
		safe, _ := analyze(p, buf.Bytes())
		want := []string{"debug-map.json: compression method " + label + " not allowed; use stored or deflate"}
		if safe || !reflect.DeepEqual(p.State.Refusals(), want) {
			t.Fatalf("%v %v", safe, p.State.Refusals())
		}
	}
}

type nopWriteCloser struct{ io.Writer }

func (nopWriteCloser) Close() error { return nil }

func TestStoredEntriesAreAccepted(t *testing.T) {
	p := newTestProgram(t)
	if safe, _ := analyze(p, makeZip(t, zip.Store, files("program.cpp", "int x;")...)); !safe {
		t.Fatal(p.State.Refusals())
	}
}

func TestASizeThatIsNotWholeIsGivenWithOneDecimal(t *testing.T) {
	p := newTestProgram(t)
	p.maxFileSize = mb
	blob := makeZip(t, zip.Deflate, zipFile{name: "program.cpp"}, zipFile{name: "debug-map.json", data: random(t, mb+mb/2)})
	safe, _ := analyze(p, blob)
	want := []string{"debug-map.json is 1.5 MB, over the 1 MB limit per file"}
	if safe || !reflect.DeepEqual(p.State.Refusals(), want) {
		t.Fatalf("%v %v", safe, p.State.Refusals())
	}
}

func TestControlCharactersInAnEntryNameAreEscapedInTheReasonAndTheLog(t *testing.T) {
	p := newTestProgram(t)
	name := "ok\n[ERROR] Compilation finished.sh"
	safe, _ := analyze(p, makeZip(t, zip.Deflate, files("program.cpp", "", name, "")...))
	expected := `ok\n[ERROR] Compilation finished.sh: file type not allowed in a program`
	if safe || !reflect.DeepEqual(p.State.Refusals(), []string{expected}) {
		t.Fatalf("%v %v", safe, p.State.Refusals())
	}
	if !reflect.DeepEqual(p.State.Logs(), []string{"[ERROR] " + expected + "\n"}) {
		t.Fatalf("%q", p.State.Logs())
	}
}

func TestPathsOutsideTheProgramFolderAreRefused(t *testing.T) {
	for _, name := range []string{"/etc/x.cpp", "../x.cpp", "a/../../x.cpp", "c:x.cpp"} {
		p := newTestProgram(t)
		safe, _ := analyze(p, makeZip(t, zip.Deflate, files("program.cpp", "", name, "")...))
		if safe || p.State.Refusals()[0] != name+": path outside the program folder" {
			t.Fatalf("%s: %v", name, p.State.Refusals())
		}
	}
}

func TestACompressionRatioOverTheLimitIsRefused(t *testing.T) {
	p := newTestProgram(t)
	safe, _ := analyze(p, makeZip(t, zip.Deflate, zipFile{name: "zeros.bin", data: make([]byte, 8*mb)}))
	if safe || p.State.Refusals()[0] != "zeros.bin: compression ratio over 1000:1" {
		t.Fatalf("%v", p.State.Refusals())
	}
}

func TestNotAZipIsRefusedWithoutReasons(t *testing.T) {
	p := newTestProgram(t)
	safe, _ := analyze(p, []byte("not a zip"))
	if safe || len(p.State.Refusals()) != 0 || p.State.Logs()[0] != "[ERROR] Not a valid PLC Program file.\n" {
		t.Fatalf("%v %q", p.State.Refusals(), p.State.Logs())
	}
}

func TestAnalyzeZipAcceptsClientScriptsOnlyInHMIClient(t *testing.T) {
	p := newTestProgram(t)
	blob := makeZip(t, zip.Store, files("program.cpp", "", "hmi/manifest.json", `{"format": 2}`, "hmi/src/u.c", "",
		"hmi/client/hmi.js", "", "hmi/client/hmi.wasm", "\x00asm", "hmi/client/index.html", "")...)
	if safe, _ := analyze(p, blob); !safe {
		t.Fatal(p.State.Refusals())
	}
	for _, name := range []string{"tools/app.js", "page.html", "x/mod.wasm"} {
		p := newTestProgram(t)
		if safe, _ := analyze(p, makeZip(t, zip.Store, files("program.cpp", "", name, "")...)); safe {
			t.Fatalf("%s accepted", name)
		}
	}
}

func TestSingleRootFolderIsStrippedBeforeTheRules(t *testing.T) {
	p := newTestProgram(t)
	blob := makeZip(t, zip.Store, files("proj/program.cpp", "", "proj/hmi/manifest.json", `{"format": 2}`,
		"proj/hmi/src/u.c", "", "proj/hmi/client/hmi.js", "")...)
	safe, archive := analyze(p, blob)
	if !safe {
		t.Fatal(p.State.Refusals())
	}
	var names []string
	for _, e := range ExtractedNames(archive.Entries) {
		names = append(names, e.Name)
	}
	if !strings.Contains(strings.Join(names, ","), "hmi/client/hmi.js") {
		t.Fatal(names)
	}
}

// A backslash name counts as its own root before separators are normalised, as in Python.
func TestExtractedNamesSkipsJunkAndDirectoriesAndKeepsTwoRoots(t *testing.T) {
	blob := makeZip(t, zip.Store, files("proj/", "", "proj/a.cpp", "", `proj\b.cpp`, "", "__MACOSX/proj/._a.cpp", "",
		"proj/.DS_Store", "")...)
	archive, err := OpenArchive(bytes.NewReader(blob), int64(len(blob)))
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, e := range ExtractedNames(archive.Entries) {
		names = append(names, e.Name)
	}
	if !reflect.DeepEqual(names, []string{"proj/a.cpp", "proj/b.cpp"}) {
		t.Fatalf("%q", names)
	}
	blob = makeZip(t, zip.Store, files("a.cpp", "", "b/c.cpp", "")...)
	archive, _ = OpenArchive(bytes.NewReader(blob), int64(len(blob)))
	names = nil
	for _, e := range ExtractedNames(archive.Entries) {
		names = append(names, e.Name)
	}
	if !reflect.DeepEqual(names, []string{"a.cpp", "b/c.cpp"}) {
		t.Fatalf("%q", names)
	}
}

func TestNamesWithoutTheUTF8FlagAreReadAsCP437(t *testing.T) {
	if len(cp437Table) != 128 {
		t.Fatalf("cp437 table has %d entries", len(cp437Table))
	}
	f := &zip.File{FileHeader: zip.FileHeader{Name: "caf\x82\x00tail"}}
	if got := zipFilename(f); got != "café" {
		t.Fatalf("%q", got)
	}
	f.Flags = 0x800
	f.Name = "café"
	if got := zipFilename(f); got != "café" {
		t.Fatalf("%q", got)
	}
}
