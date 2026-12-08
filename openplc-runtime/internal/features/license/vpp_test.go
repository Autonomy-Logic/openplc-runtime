// SPDX-License-Identifier: GPL-3.0-only
// Copyright (c) 2026 Autonomy®

package license

import (
	"encoding/binary"
	"encoding/hex"
	"errors"
	"hash/crc32"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const goldenBlobHex = "4f504c430100659a3520540f803625ddc34081e893d329a17c7c2486d355" +
	"fbff79f73b679ce59fa93304507867e82d7b41b93acd98274dc48531299e" +
	"2215b1ae72881573bd800ba73a5c7731d13224772c90df806051d42d78b5" +
	"c97a046a2ae3a72d"

func goldenBlob(t *testing.T) []byte {
	t.Helper()
	blob, err := hex.DecodeString(goldenBlobHex)
	if err != nil || len(blob) != 98 {
		t.Fatalf("golden blob %d %v", len(blob), err)
	}
	return blob
}

func badCRC(t *testing.T) []byte {
	blob := goldenBlob(t)
	blob[40] ^= 0xFF
	return blob
}

func withoutMagic(t *testing.T) []byte {
	blob := goldenBlob(t)
	copy(blob[0:4], []byte{0, 0, 0, 0})
	binary.LittleEndian.PutUint32(blob[94:], crc32.ChecksumIEEE(blob[:94]))
	return blob
}

func writeCommand(blob []byte) string {
	return hexFromBytes(append([]byte{0x49, byte(len(blob) >> 8), byte(len(blob))}, blob...))
}

// installPlugin is a VPP whose vpp_plugins.conf lists the given plugins under a temporary runtime root.
func installPlugin(t *testing.T, configPaths ...string) *VPP {
	t.Helper()
	root := filepath.Join(t.TempDir(), "runtime")
	if err := os.MkdirAll(filepath.Join(root, "build", "vpp"), 0o755); err != nil {
		t.Fatal(err)
	}
	v := NewVPP(filepath.Join(filepath.Dir(root), "data"), discardLogger())
	v.RuntimeRoot = root
	v.ConfPath = filepath.Join(root, "vpp_plugins.conf")
	v.AnchorPath = filepath.Join(root, "missing-anchor")
	if len(configPaths) == 0 {
		configPaths = []string{filepath.Join(root, "build", "vpp", "rpi_gpio.json")}
	}
	var lines []string
	for i, path := range configPaths {
		lines = append(lines, "# comment", "plugin"+string(rune('a'+i))+",./lib.so,1,1,"+path)
	}
	write(t, v.ConfPath, strings.Join(lines, "\r\n")+"\n")
	return v
}

func handle(t *testing.T, v *VPP, command string) string {
	t.Helper()
	out, ok := v.HandleLicenseCommand(command)
	if !ok {
		t.Fatalf("%s is a licence command", command)
	}
	return out
}

func TestIsLicenseCommand(t *testing.T) {
	for command, want := range map[string]bool{
		"48": true, "49 00 62": true, "4A": true, "0x4a": true, "4_8": true, "41 00 00": false, "": false, "48 100": false, "48 -1": false,
	} {
		if IsLicenseCommand(command) != want {
			t.Errorf("%q", command)
		}
	}
	if _, ok := (&VPP{}).HandleLicenseCommand("41 00 00 00 01"); ok {
		t.Fatal("other function codes pass through")
	}
}

func TestGetBoardID(t *testing.T) {
	v := installPlugin(t)
	for content, want := range map[string]string{
		"8625807b0a83ae7d\x00":                               "48 7E 10 " + hexFromBytes([]byte("8625807b0a83ae7d")),
		"8625807b0a83ae7d\t\x00":                             "48 7E 11 " + hexFromBytes([]byte("8625807b0a83ae7d\t")),
		strings.Repeat("a", 64) + "\x00":                     "48 7E 40 " + hexFromBytes([]byte(strings.Repeat("a", 64))),
		strings.Repeat("b", 65):                              "48 81",
		strings.Repeat("c", 20) + strings.Repeat("\x00", 60): "48 7E 14 " + hexFromBytes([]byte(strings.Repeat("c", 20))),
	} {
		write(t, v.AnchorPath, content)
		if got := handle(t, v, "48"); got != want {
			t.Errorf("%q: %s", content, got)
		}
	}
	v.AnchorPath = filepath.Join(t.TempDir(), "nope")
	if got := handle(t, v, "48"); got != "48 85" {
		t.Fatalf("missing anchor: %s", got)
	}
	if AnchorStripBytes != "\x00\r\n " {
		t.Fatal("the strip set is the C one")
	}
}

func TestWriteThenReadRoundTrip(t *testing.T) {
	v := installPlugin(t)
	blob := goldenBlob(t)
	if got := handle(t, v, writeCommand(blob)); got != "49 7E" {
		t.Fatalf("write %s", got)
	}
	path := filepath.Join(v.RuntimeRoot, "build", "vpp", "rpi_gpio.license")
	if info, err := os.Stat(path); err != nil || info.Size() != 98 || info.Mode().Perm() != 0o644 {
		t.Fatalf("licence file %v %v", info, err)
	}
	if got := handle(t, v, "4A"); got != "4A 7E 00 62 "+hexFromBytes(blob) {
		t.Fatalf("read %s", got)
	}
}

func TestReadAndWriteStatuses(t *testing.T) {
	v := installPlugin(t)
	path := filepath.Join(v.RuntimeRoot, "build", "vpp", "rpi_gpio.license")
	if got := handle(t, v, "4A"); got != "4A 83" {
		t.Fatalf("no licence: %s", got)
	}
	for _, c := range []struct {
		content []byte
		want    string
	}{{badCRC(t), "4A 84"}, {withoutMagic(t), "4A 83"}, {make([]byte, 98), "4A 83"}, {goldenBlob(t)[:97], "4A 84"}} {
		write(t, path, string(c.content))
		if got := handle(t, v, "4A"); got != c.want {
			t.Errorf("read: %s, want %s", got, c.want)
		}
	}
	for _, c := range []struct {
		command string
		want    string
	}{
		{writeCommand([]byte{1, 2, 3, 4}), "49 84"}, {writeCommand(badCRC(t)), "49 84"}, {writeCommand(withoutMagic(t)), "49 83"},
		{"49 00", "49 84"}, {"49 00 62 4F", "49 84"},
	} {
		if got := handle(t, v, c.command); got != c.want {
			t.Errorf("write: %s, want %s", got, c.want)
		}
	}
}

func TestARefusedWriteLeavesThePreviousLicence(t *testing.T) {
	v := installPlugin(t)
	good := goldenBlob(t)
	handle(t, v, writeCommand(good))
	if got := handle(t, v, writeCommand(make([]byte, 98))); got != "49 83" {
		t.Fatalf("junk %s", got)
	}
	if got := handle(t, v, "4A"); !strings.HasPrefix(got, "4A 7E 00 62") {
		t.Fatalf("read %s", got)
	}
}

func TestWithoutAPluginWritesAreUnsupported(t *testing.T) {
	v := NewVPP(t.TempDir(), discardLogger())
	v.ConfPath = filepath.Join(t.TempDir(), "vpp_plugins.conf")
	if got := handle(t, v, writeCommand(goldenBlob(t))); got != "49 85" {
		t.Fatalf("write %s", got)
	}
	if got := handle(t, v, "4A"); got != "4A 83" {
		t.Fatalf("read %s", got)
	}
}

func TestWriteRefusesPathTraversal(t *testing.T) {
	base := t.TempDir()
	v := installPlugin(t, filepath.Join(base, "outside", "evil.json"))
	if got := handle(t, v, writeCommand(goldenBlob(t))); got != "49 85" {
		t.Fatalf("write %s", got)
	}
	if _, err := os.Stat(filepath.Join(base, "outside", "evil.license")); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("nothing may be written outside the roots")
	}
}

func TestAFailedRenameLeavesThePreviousLicenceAndNoDebris(t *testing.T) {
	v := installPlugin(t)
	good := goldenBlob(t)
	handle(t, v, writeCommand(good))
	rename = func(string, string) error { return errors.New("no space left on device") }
	defer func() { rename = os.Rename }()
	other := goldenBlob(t)
	other[6] ^= 0x01
	binary.LittleEndian.PutUint32(other[94:], crc32.ChecksumIEEE(other[:94]))
	if got := handle(t, v, writeCommand(other)); got != "49 82" {
		t.Fatalf("write %s", got)
	}
	dir := filepath.Join(v.RuntimeRoot, "build", "vpp")
	raw, err := os.ReadFile(filepath.Join(dir, "rpi_gpio.license"))
	if err != nil || string(raw) != string(good) {
		t.Fatal("the previous licence must be intact")
	}
	entries, _ := os.ReadDir(dir)
	for _, e := range entries {
		if strings.HasSuffix(e.Name(), ".tmp") {
			t.Fatalf("debris %s", e.Name())
		}
	}
}

func TestFilesystemFailuresMapToIOError(t *testing.T) {
	v := installPlugin(t)
	createTemp = func(string, string) (*os.File, error) { return nil, errors.New("read-only file system") }
	got := handle(t, v, writeCommand(goldenBlob(t)))
	createTemp = os.CreateTemp
	if got != "49 82" {
		t.Fatalf("write %s", got)
	}
	path := filepath.Join(v.RuntimeRoot, "build", "vpp", "rpi_gpio.license")
	if err := os.Mkdir(path, 0o755); err != nil {
		t.Fatal(err)
	}
	if got := handle(t, v, "4A"); got != "4A 82" {
		t.Fatalf("read %s", got)
	}
}

func TestMoreThanOneCandidateWritesTheFirstAndWarns(t *testing.T) {
	root := filepath.Join(t.TempDir(), "runtime")
	free := filepath.Join(root, "build", "vpp", "free_gpio.json")
	paid := filepath.Join(root, "build", "vpp", "paid_rpi.json")
	v := installPlugin(t, free, paid)
	v.RuntimeRoot = filepath.Dir(root)
	records := &recordingHandler{}
	v.Logger = slog.New(records)
	if got := handle(t, v, writeCommand(goldenBlob(t))); got != "49 7E" {
		t.Fatalf("write %s", got)
	}
	if _, err := os.Stat(strings.TrimSuffix(free, ".json") + ".license"); err != nil {
		t.Fatal("the first candidate gets the licence")
	}
	if _, err := os.Stat(strings.TrimSuffix(paid, ".json") + ".license"); err == nil {
		t.Fatal("the second candidate gets nothing")
	}
	if len(records.warnings) == 0 || !strings.Contains(records.warnings[0], "plugina") {
		t.Fatalf("warnings %v", records.warnings)
	}

	single := installPlugin(t)
	records = &recordingHandler{}
	single.Logger = slog.New(records)
	handle(t, single, writeCommand(goldenBlob(t)))
	if len(records.warnings) != 0 {
		t.Fatalf("a single candidate must not warn: %v", records.warnings)
	}
}

func TestPluginsConfParsing(t *testing.T) {
	v := installPlugin(t)
	write(t, v.ConfPath, "a,b,1\nbad,x,1,2,/c.json\nok, ./x.so , 0 , +1 , "+filepath.Join(v.RuntimeRoot, "p.json")+" \n")
	plugins := v.plugins()
	if len(plugins) != 1 || plugins[0].name != "ok" {
		t.Fatalf("plugins %+v", plugins)
	}
}

func TestIsInsideRoot(t *testing.T) {
	base := t.TempDir()
	root := filepath.Join(base, "runtime")
	for _, dir := range []string{filepath.Join(root, "core"), filepath.Join(base, "runtime-evil"), filepath.Join(base, "elsewhere")} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if IsInsideRoot(filepath.Join(base, "runtime-evil", "payload.json"), root) {
		t.Fatal("a string-prefix sibling is outside")
	}
	if err := os.Symlink(filepath.Join(base, "elsewhere"), filepath.Join(root, "build")); err != nil {
		t.Fatal(err)
	}
	if IsInsideRoot(filepath.Join(root, "build", "payload.json"), root) {
		t.Fatal("a symlink out of the root is outside")
	}
	if !IsInsideRoot(filepath.Join(root, "core", "vpp.license"), root) {
		t.Fatal("a path that does not exist yet is inside")
	}
	if !IsInsideRoot(filepath.Join(base, "anything.license"), "/") {
		t.Fatal("everything is inside /")
	}
	if !IsInsideRoot(filepath.Join(root, "core", "..", "core", "x"), root) || IsInsideRoot(filepath.Join(root, "..", "x"), root) {
		t.Fatal("dot-dot is resolved")
	}
}

func TestResolveLicensePath(t *testing.T) {
	base := t.TempDir()
	v := NewVPP(filepath.Join(base, "data"), discardLogger())
	v.RuntimeRoot = filepath.Join(base, "runtime")
	for _, dir := range []string{v.RuntimeRoot, filepath.Join(base, "runtime-evil"), v.DataDir} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if v.ResolveLicensePath(filepath.Join(base, "runtime-evil", "plugin.json")) != "" {
		t.Fatal("a prefix sibling is refused")
	}
	if got := v.ResolveLicensePath(filepath.Join(v.RuntimeRoot, "plugin.json")); got != filepath.Join(v.RuntimeRoot, "plugin.license") {
		t.Fatal(got)
	}
	if got := v.ResolveLicensePath(filepath.Join(v.DataDir, "rpi.json")); got != filepath.Join(v.DataDir, "rpi.license") {
		t.Fatal(got)
	}
	if v.ResolveLicensePath(filepath.Join(base, "elsewhere", "x.json")) != "" || v.ResolveLicensePath("") != "" {
		t.Fatal("outside both roots is refused")
	}
}

func TestWriteThenReadInThePersistentDir(t *testing.T) {
	v := installPlugin(t)
	config := filepath.Join(v.DataDir, "rpi_gpio.json")
	if err := os.MkdirAll(v.DataDir, 0o755); err != nil {
		t.Fatal(err)
	}
	write(t, v.ConfPath, "rpi_gpio,./x.so,1,1,"+config+"\n")
	blob := goldenBlob(t)
	if got := handle(t, v, writeCommand(blob)); got != "49 7E" {
		t.Fatalf("write %s", got)
	}
	if _, err := os.Stat(filepath.Join(v.DataDir, "rpi_gpio.license")); err != nil {
		t.Fatal(err)
	}
	if got := handle(t, v, "4A"); got != "4A 7E 00 62 "+hexFromBytes(blob) {
		t.Fatalf("read %s", got)
	}
}

func TestDeriveLicensePath(t *testing.T) {
	for in, want := range map[string]string{
		"/opt/runtime/build/vpp/rpi_gpio.json": "/opt/runtime/build/vpp/rpi_gpio.license",
		"build/vpp/rpi_gpio.json":              "build/vpp/rpi_gpio.license",
		"rpi_gpio":                             "rpi_gpio.license",
		"a/b.c/rpi_gpio.json":                  "a/b.c/rpi_gpio.license",
		".json":                                ".json.license",
		"":                                     "",
		"rpi_gpio.JSON":                        "rpi_gpio.JSON.license",
	} {
		if got := DeriveLicensePath(in); got != want {
			t.Errorf("%q: %q", in, got)
		}
	}
}
