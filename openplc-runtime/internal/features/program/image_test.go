// SPDX-License-Identifier: GPL-3.0-only
// Copyright (c) 2026 Autonomy®

package program

import (
	"fmt"
	"math/big"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

type imageFixture struct {
	p      *testProgram
	upload string
	dest   string
}

func newImageFixture(t *testing.T) imageFixture {
	p := newTestProgram(t)
	upload := filepath.Join(p.root, generatedRel)
	if err := os.MkdirAll(upload, 0o755); err != nil {
		t.Fatal(err)
	}
	return imageFixture{p: p, upload: upload, dest: p.imageConfPath()}
}

func (f imageFixture) writeConf(t *testing.T, version string, sizes ...any) {
	var lines []string
	if version != "" {
		lines = append(lines, "format_version="+version)
	}
	for i := 0; i+1 < len(sizes); i += 2 {
		key := fmt.Sprint(sizes[i])
		lines = append(lines, fmt.Sprintf("%s=%v %s", key, sizes[i+1], ImageTableUnits[key]))
	}
	writeFile(t, filepath.Join(f.upload, "image.conf"), strings.Join(lines, "\n")+"\n")
}

func (f imageFixture) apply(t *testing.T) {
	if err := f.p.applyImageConf(generatedRel); err != nil {
		t.Fatal(err)
	}
}

func (f imageFixture) installed(t *testing.T) map[string]*big.Int {
	return ReadImageConf(f.dest).Sizes
}

func TestImageUploadCarryingSizesInstallsThemWithEveryTable(t *testing.T) {
	f := newImageFixture(t)
	f.writeConf(t, "2", "int_output", 4096, "bool_output", 64, "int_memory", 20)
	f.apply(t)
	sizes := f.installed(t)
	if sizes["int_output"].Int64() != 4096 || sizes["bool_output"].Int64() != 64 || sizes["int_memory"].Int64() != 20 {
		t.Fatal(sizes)
	}
	body := readFile(t, f.dest)
	for _, key := range ImageTableKeys {
		if !strings.Contains(body, key+"=") {
			t.Fatal(key)
		}
		line := strings.Split(strings.Split(body, key+"=")[1], "\n")[0]
		if !strings.HasSuffix(line, ImageTableUnits[key]) {
			t.Fatal(line)
		}
	}
	if !strings.Contains(body, "bool_input=0") || !strings.Contains(body, "format_version=2") {
		t.Fatal(body)
	}
	logs := f.p.State.Logs()
	if logs[len(logs)-1] != "[INFO] Image: installed image.conf from upload (bool_output=64 bits, int_output=4096 words, int_memory=20 words)\n" {
		t.Fatalf("%q", logs)
	}
}

func TestImageUploadWithoutTheFileRemovesAStaleCopy(t *testing.T) {
	f := newImageFixture(t)
	f.apply(t)
	if exists(f.dest) {
		t.Fatal("no-op expected")
	}
	f.writeConf(t, "2", "int_output", 4096)
	f.apply(t)
	if err := os.Remove(filepath.Join(f.upload, "image.conf")); err != nil {
		t.Fatal(err)
	}
	f.apply(t)
	if exists(f.dest) {
		t.Fatal("stale copy kept")
	}
}

func TestImageRefusals(t *testing.T) {
	cases := map[string]func(t *testing.T, f imageFixture){
		"beyond abi":     func(t *testing.T, f imageFixture) { f.writeConf(t, "2", "int_output", MaxTableElements+1) },
		"negative":       func(t *testing.T, f imageFixture) { f.writeConf(t, "2", "int_memory", -1) },
		"all or none":    func(t *testing.T, f imageFixture) { f.writeConf(t, "2", "int_output", 8, "lint_memory", -3) },
		"no version":     func(t *testing.T, f imageFixture) { f.writeConf(t, "", "int_output", 8) },
		"future version": func(t *testing.T, f imageFixture) { f.writeConf(t, "3", "int_output", 8) },
		"bit ceiling":    func(t *testing.T, f imageFixture) { f.writeConf(t, "2", "bool_output", MaxTableElements*8+1) },
		"non utf8": func(t *testing.T, f imageFixture) {
			writeFile(t, filepath.Join(f.upload, "image.conf"), "int_output=\xff\xfe\n")
		},
		"directory": func(t *testing.T, f imageFixture) {
			if err := os.Mkdir(filepath.Join(f.upload, "image.conf"), 0o755); err != nil {
				t.Fatal(err)
			}
		},
		"garbled":    func(t *testing.T, f imageFixture) { writeFile(t, filepath.Join(f.upload, "image.conf"), "int_output=lots\n") },
		"wrong unit": func(t *testing.T, f imageFixture) { writeFile(t, filepath.Join(f.upload, "image.conf"), "format_version=2\nbool_output=64 bytes\n") },
		"no unit":    func(t *testing.T, f imageFixture) { writeFile(t, filepath.Join(f.upload, "image.conf"), "format_version=2\nint_output=8\n") },
	}
	for name, write := range cases {
		t.Run(name, func(t *testing.T) {
			f := newImageFixture(t)
			writeFile(t, f.dest, "format_version=2\nint_output=4096 words\n")
			write(t, f)
			f.apply(t)
			if exists(f.dest) {
				t.Fatal("refused stanza left the previous sizes in force")
			}
		})
	}
}

func TestImageAcceptedBoundaries(t *testing.T) {
	f := newImageFixture(t)
	f.writeConf(t, "2", "int_output", MaxTableElements, "bool_output", MaxTableElements*8)
	f.apply(t)
	sizes := f.installed(t)
	if sizes["int_output"].Int64() != MaxTableElements || sizes["bool_output"].Int64() != MaxTableElements*8 {
		t.Fatal(sizes)
	}
}

func TestImageParser(t *testing.T) {
	dir := t.TempDir()
	conf := ReadImageConf(filepath.Join(dir, "nope.conf"))
	for _, key := range ImageTableKeys {
		if conf.Sizes[key].Sign() != 0 {
			t.Fatal(key)
		}
	}
	path := filepath.Join(dir, "image.conf")
	writeFile(t, path, "# a comment\n\nint_output=12\n   \n")
	if ReadImageConf(path).Sizes["int_output"].Int64() != 12 {
		t.Fatal("comments and blank lines must be ignored")
	}
	f := newImageFixture(t)
	writeFile(t, filepath.Join(f.upload, "image.conf"), "format_version=2\nint_output=8 words\nbyte_memory=64 bytes\n")
	f.apply(t)
	if f.installed(t)["int_output"].Int64() != 8 || strings.Contains(readFile(t, f.dest), "byte_memory") {
		t.Fatal("unknown tables must be ignored")
	}
	f.writeConf(t, "2", "int_output", 8, "bool_output", 64)
	f.apply(t)
	first := readFile(t, f.dest)
	f.writeConf(t, "2", "bool_output", 64, "int_output", 8)
	f.apply(t)
	if readFile(t, f.dest) != first {
		t.Fatal("not byte stable")
	}
}

func TestImageRefusalMessages(t *testing.T) {
	_, err := ValidateTableCount("int_output", nil, "words")
	if err == nil || !strings.Contains(err.Error(), "whole number") || strings.Contains(err.Error(), "negative") {
		t.Fatal(err)
	}
	_, err = ValidateTableCount("int_output", big.NewInt(-3), "words")
	if err == nil || !strings.Contains(err.Error(), "negative") || !strings.Contains(err.Error(), "-3") {
		t.Fatal(err)
	}
	_, err = ValidateTableCount("bool_output", big.NewInt(MaxTableElements*8+1), "bits")
	if err == nil || !strings.Contains(err.Error(), "bits") {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "image.conf")
	writeFile(t, path, "format_version=2\nint_output=4.5 words\n")
	if _, err := ValidateImageConf(ReadImageConf(path)); err == nil || !strings.Contains(err.Error(), "whole number") {
		t.Fatal(err)
	}
	sizes := map[string]int64{}
	if DescribeImageConf(sizes) != "every table zero" {
		t.Fatal("empty image")
	}
	sizes["int_output"] = 4096
	if DescribeImageConf(sizes) != "int_output=4096 words" {
		t.Fatal(DescribeImageConf(sizes))
	}
}

// The checks of test_image_conf_contract.py that concern this port: the table order, units and format
// version agree with the C sources.
func TestImageConfContractWithTheCore(t *testing.T) {
	core := filepath.Join("..", "..", "..", "..", "core", "src", "plc_app")
	read := func(name string) string {
		data, err := os.ReadFile(filepath.Join(core, name))
		if err != nil {
			t.Skipf("core sources not reachable: %v", err)
		}
		return string(data)
	}
	cpp := read("image_tables.cpp")
	keys := regexp.MustCompile(`(?s)kImageTableKeys\[IMAGE_TABLE_COUNT\] = \{(.*?)\};`).FindStringSubmatch(cpp)
	units := regexp.MustCompile(`(?s)kImageTableUnits\[IMAGE_TABLE_COUNT\] = \{(.*?)\};`).FindStringSubmatch(cpp)
	if keys == nil || units == nil {
		t.Fatal("kImageTableKeys or kImageTableUnits not found")
	}
	var gotKeys, gotUnits []string
	for _, m := range regexp.MustCompile(`"([a-z_]+)"`).FindAllStringSubmatch(keys[1], -1) {
		gotKeys = append(gotKeys, m[1])
	}
	for _, m := range regexp.MustCompile(`"([a-z]+)"`).FindAllStringSubmatch(units[1], -1) {
		gotUnits = append(gotUnits, m[1])
	}
	var wantUnits []string
	for _, key := range ImageTableKeys {
		wantUnits = append(wantUnits, ImageTableUnits[key])
	}
	if strings.Join(gotKeys, ",") != strings.Join(ImageTableKeys, ",") || strings.Join(gotUnits, ",") != strings.Join(wantUnits, ",") {
		t.Fatalf("drift: %v %v", gotKeys, gotUnits)
	}
	version := regexp.MustCompile(`#define IMAGE_CONF_FORMAT_VERSION (\d+)`).FindStringSubmatch(read("image_tables.h"))
	if version == nil || version[1] != fmt.Sprint(ImageConfFormatVersion) {
		t.Fatal(version)
	}
	if MaxTableElements != 1<<16 || len(ImageTableKeys) != 14 {
		t.Fatal("abi")
	}
}
