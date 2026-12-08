// SPDX-License-Identifier: GPL-3.0-only
// Copyright (c) 2026 Autonomy®

package program

import (
	"archive/zip"
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"
)

// fakeRuntime answers STATUS from a state and records the commands it receives.
type fakeRuntime struct {
	mu             sync.Mutex
	state          string
	stopsOnRequest bool
	calls          []string
	pluginReply    any
	pluginCalls    [][2]string
	resets         int
}

func (f *fakeRuntime) StopPLC() string {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, "stop")
	if f.stopsOnRequest {
		f.state = "STOPPED"
	}
	return "OK\n"
}

func (f *fakeRuntime) StatusPLC() string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return "STATUS:" + f.state + "\n"
}

func (f *fakeRuntime) ResetCrashTracking() {
	f.mu.Lock()
	f.resets++
	f.mu.Unlock()
}

func (f *fakeRuntime) SendPluginCommand(plugin, commandJSON string) any {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.pluginCalls = append(f.pluginCalls, [2]string{plugin, commandJSON})
	return f.pluginReply
}

func (f *fakeRuntime) record(call string) {
	f.mu.Lock()
	f.calls = append(f.calls, call)
	f.mu.Unlock()
}

func (f *fakeRuntime) recorded() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.calls...)
}

// fakeEtherDOG records apply_busconfig calls, or forwards them to onApply.
type fakeEtherDOG struct {
	mu      sync.Mutex
	sources []string
	onApply func(string)
}

func (f *fakeEtherDOG) ApplyBusconfig(source string) error {
	f.mu.Lock()
	f.sources = append(f.sources, source)
	f.mu.Unlock()
	if f.onApply != nil {
		f.onApply(source)
	}
	return nil
}

func (f *fakeEtherDOG) calls() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.sources...)
}

// fakeHMI follows webserver/hmi_upload.py closely enough for the upload flow.
type fakeHMI struct{}

var clientName = regexp.MustCompile(`^[A-Za-z0-9._-]{1,64}$`)
var srcName = regexp.MustCompile(`^[A-Za-z0-9._-]{1,128}$`)

func isClientFile(name string) bool {
	base, ok := strings.CutPrefix(name, "hmi/client/")
	if !ok || strings.Contains(base, "/") || !clientName.MatchString(base) || base == "." || base == ".." {
		return false
	}
	_, ext := pySplitext(base)
	switch ext {
	case ".html", ".js", ".css", ".wasm", ".txt", ".ttf":
		return true
	}
	return false
}

func (fakeHMI) ExtensionAllowed(name string, disallowed []string) bool {
	_, ext := pySplitext(name)
	ext = strings.ToLower(ext)
	if ext == ".js" || ext == ".wasm" || ext == ".html" {
		return isClientFile(name)
	}
	for _, d := range disallowed {
		if ext == d {
			return false
		}
	}
	return true
}

type hmiPlan struct{ action string }

func (fakeHMI) Check(entries []ExtractedEntry) (HMIPlan, error) {
	var hmi []string
	var manifest *zip.File
	for _, e := range entries {
		if e.Name == "hmi" || strings.HasPrefix(e.Name, "hmi/") {
			hmi = append(hmi, e.Name)
			if e.Name == "hmi/manifest.json" && manifest == nil {
				manifest = e.File
			}
		}
	}
	if len(hmi) == 0 {
		return hmiPlan{"keep"}, nil
	}
	if manifest == nil {
		return nil, errors.New("hmi/ has no manifest.json")
	}
	data, err := ReadEntryBounded(manifest, "hmi/manifest.json", 1024)
	if err != nil {
		return nil, errors.New("hmi/manifest.json is too large")
	}
	var m map[string]any
	if err := json.Unmarshal(data, &m); err != nil {
		return nil, errors.New("hmi/manifest.json is not valid JSON")
	}
	if f, ok := m["format"].(float64); !ok || f != 2 {
		return nil, errors.New("hmi/manifest.json format must be 2")
	}
	remove, _ := m["remove"].(bool)
	others := 0
	src := 0
	for _, name := range hmi {
		if name == "hmi/manifest.json" {
			continue
		}
		others++
		rel, isSrc := strings.CutPrefix(name, "hmi/src/")
		_, ext := pySplitext(rel)
		switch {
		case isSrc && !strings.Contains(rel, "/") && srcName.MatchString(rel) && (ext == ".c" || ext == ".h"):
			src++
		case isClientFile(name):
		default:
			return nil, errors.New(name + " is not allowed in an HMI")
		}
	}
	if remove {
		if others > 0 {
			return nil, errors.New("an HMI removal carries nothing but hmi/manifest.json")
		}
		return hmiPlan{"remove"}, nil
	}
	if src == 0 {
		return nil, errors.New("hmi/src/ has no sources")
	}
	return hmiPlan{"install"}, nil
}

func (h hmiPlan) Keep(generatedDir string, replace func() error) error {
	hmiDir := filepath.Join(generatedDir, "hmi")
	stash := filepath.Join(filepath.Dir(generatedDir), ".hmi_previous")
	_ = os.RemoveAll(stash)
	stashed := false
	if h.action == "keep" && isDir(hmiDir) {
		if err := os.Rename(hmiDir, stash); err != nil {
			return err
		}
		stashed = true
	}
	err := replace()
	if stashed {
		if lexists(hmiDir) {
			_ = os.RemoveAll(stash)
		} else {
			if mkErr := os.MkdirAll(generatedDir, 0o777); mkErr != nil {
				return mkErr
			}
			if mvErr := os.Rename(stash, hmiDir); mvErr != nil {
				return mvErr
			}
		}
	}
	return err
}

func (h hmiPlan) Install(generatedDir string, log func(string)) error {
	if h.action == "remove" {
		log("[INFO] HMI: removed by this upload\n")
		return os.RemoveAll(filepath.Join(generatedDir, "hmi"))
	}
	return nil
}

// testProgram is a Program rooted in a scratch runtime root.
type testProgram struct {
	*Program
	root     string
	data     string
	runtime  *fakeRuntime
	etherdog *fakeEtherDOG
	logs     *bytes.Buffer
}

func newTestProgram(t *testing.T) *testProgram {
	t.Helper()
	base := t.TempDir()
	root := filepath.Join(base, "runtime")
	data := filepath.Join(base, "data")
	for _, dir := range []string{root, data} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	logs := &bytes.Buffer{}
	runtime := &fakeRuntime{state: "STOPPED", stopsOnRequest: true}
	etherdog := &fakeEtherDOG{}
	p, err := New(Config{
		Root: root, PersistentDataDir: data, Runtime: runtime, EtherDOG: etherdog, HMI: fakeHMI{},
		Logger: slog.New(slog.NewTextHandler(&lockedWriter{w: logs}, &slog.HandlerOptions{Level: slog.LevelDebug})),
	})
	if err != nil {
		t.Fatal(err)
	}
	p.poll = time.Millisecond
	p.stopTimeout = 300 * time.Millisecond
	p.idleTimeout = 300 * time.Millisecond
	p.shell = "sh"
	return &testProgram{Program: p, root: root, data: data, runtime: runtime, etherdog: etherdog, logs: logs}
}

type lockedWriter struct {
	mu sync.Mutex
	w  io.Writer
}

func (l *lockedWriter) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.w.Write(p)
}

type zipFile struct {
	name   string
	data   []byte
	method uint16
}

// makeZip builds a ZIP file; files keep their order.
func makeZip(t *testing.T, method uint16, files ...zipFile) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	for _, f := range files {
		m := method
		if f.method != 0 {
			m = f.method
		}
		w, err := zw.CreateHeader(&zip.FileHeader{Name: f.name, Method: m})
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
	return buf.Bytes()
}

func files(pairs ...string) []zipFile {
	var out []zipFile
	for i := 0; i+1 < len(pairs); i += 2 {
		out = append(out, zipFile{name: pairs[i], data: []byte(pairs[i+1])})
	}
	return out
}

func writeFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func readFile(t *testing.T, path string) string {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}
