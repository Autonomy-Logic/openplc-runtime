// SPDX-License-Identifier: GPL-3.0-only
// Copyright (c) 2026 Autonomy®

package program

import (
	"errors"
	"fmt"
	"io/fs"
	"math/big"
	"strings"
)

// ImageConfFormatVersion and MaxTableElements are those of image_config.py.
const (
	ImageConfFormatVersion = 2
	MaxTableElements       = 65536
)

// ImageTableKeys are the fourteen tables of image_tables.h in declaration order.
var ImageTableKeys = []string{
	"bool_input", "bool_output", "byte_input", "byte_output", "int_input", "int_output",
	"dint_input", "dint_output", "lint_input", "lint_output", "int_memory", "dint_memory",
	"lint_memory", "bool_memory",
}

// ImageTableUnits is IMAGE_TABLE_UNITS.
var ImageTableUnits = map[string]string{
	"bool_input": "bits", "bool_output": "bits", "byte_input": "bytes", "byte_output": "bytes",
	"int_input": "words", "int_output": "words", "dint_input": "dwords", "dint_output": "dwords",
	"lint_input": "lwords", "lint_output": "lwords", "int_memory": "words", "dint_memory": "dwords",
	"lint_memory": "lwords", "bool_memory": "bits",
}

// ImageConfigError is image_config.ImageConfigError.
type ImageConfigError struct{ msg string }

func (e *ImageConfigError) Error() string { return e.msg }

// ImageConf is what read_image_conf_file returns. Version nil means unreadable, -1 not a whole number;
// a nil size is a count that is not a whole number.
type ImageConf struct {
	Version *big.Int
	Sizes   map[string]*big.Int
	Units   map[string]string
}

// MaxInFileUnit is max_in_file_unit: the ceiling of one table in the unit of its file value.
func MaxInFileUnit(key string) int64 {
	if ImageTableUnits[key] == "bits" {
		return MaxTableElements * 8
	}
	return MaxTableElements
}

// ReadImageConf is read_image_conf_file.
func ReadImageConf(path string) ImageConf {
	conf := ImageConf{Sizes: map[string]*big.Int{}, Units: map[string]string{}}
	for _, key := range ImageTableKeys {
		conf.Sizes[key] = big.NewInt(0)
		conf.Units[key] = ImageTableUnits[key]
	}
	version := big.NewInt(0)
	err := eachTextLine(path, func(raw string) {
		line := strings.TrimSpace(raw)
		if line == "" || strings.HasPrefix(line, "#") || !strings.Contains(line, "=") {
			return
		}
		key, value, _ := strings.Cut(line, "=")
		key, value = strings.TrimSpace(key), strings.TrimSpace(value)
		if key == "format_version" {
			if n, ok := pyInt(value); ok {
				version = n
			} else {
				version = big.NewInt(-1)
			}
			return
		}
		if _, known := conf.Sizes[key]; !known {
			return
		}
		count, unit, _ := strings.Cut(value, " ")
		conf.Units[key] = strings.TrimSpace(unit)
		if n, ok := pyInt(count); ok {
			conf.Sizes[key] = n
		} else {
			conf.Sizes[key] = nil
		}
	})
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		units := conf.Units
		conf = ImageConf{Sizes: map[string]*big.Int{}, Units: units}
		for _, key := range ImageTableKeys {
			conf.Sizes[key] = nil
		}
		return conf
	}
	conf.Version = version
	return conf
}

// ValidateTableCount is validate_table_count; count nil is a value that is not a whole number.
func ValidateTableCount(key string, count *big.Int, unit string) (*big.Int, error) {
	expected := ImageTableUnits[key]
	if unit != expected {
		got := unit
		if got == "" {
			got = "no unit"
		}
		return nil, &ImageConfigError{fmt.Sprintf("%s must be given in %s (got %s).", key, expected, got)}
	}
	if count == nil {
		return nil, &ImageConfigError{fmt.Sprintf("%s must be a whole number of %s.", key, expected)}
	}
	if count.Sign() < 0 {
		return nil, &ImageConfigError{fmt.Sprintf("%s cannot be negative (got %s).", key, count)}
	}
	ceiling := MaxInFileUnit(key)
	if count.Cmp(big.NewInt(ceiling)) > 0 {
		return nil, &ImageConfigError{fmt.Sprintf(
			"%s asks for %s %s; the located-variable ABI addresses at most %d elements, which is %d %s.",
			key, count, expected, MaxTableElements, ceiling, expected)}
	}
	return count, nil
}

// ValidateImageConf is validate_image_conf: the version first, then all fourteen tables or none.
func ValidateImageConf(conf ImageConf) (map[string]int64, error) {
	if conf.Version == nil {
		return nil, &ImageConfigError{"image.conf could not be read (it is not UTF-8 text, or it is not a " +
			"file). Re-upload the project."}
	}
	version := conf.Version
	if version.Sign() < 0 {
		return nil, &ImageConfigError{fmt.Sprintf("image.conf declares a format_version that is not a whole "+
			"number; this runtime reads format_version %d. Re-upload the project from a current editor.",
			ImageConfFormatVersion)}
	}
	if version.Cmp(big.NewInt(ImageConfFormatVersion)) != 0 {
		return nil, &ImageConfigError{fmt.Sprintf("image.conf declares format_version %s; this runtime reads "+
			"format_version %d. Re-upload the project from a current editor.", version, ImageConfFormatVersion)}
	}
	sizes := map[string]int64{}
	for _, key := range ImageTableKeys {
		count, err := ValidateTableCount(key, conf.Sizes[key], conf.Units[key])
		if err != nil {
			return nil, err
		}
		sizes[key] = count.Int64()
	}
	return sizes, nil
}

// WriteImageConf is write_image_conf_file.
func WriteImageConf(path string, sizes map[string]int64) error {
	lines := []string{
		"# I/O image sizes for this program.",
		"# Installed from the program upload; the project is the source, and the",
		"# editor derives these from what the project actually contains.",
		"# Read by the PLC application at program load.",
		"# Edits here are overwritten on the next upload.",
		"#",
		"# One key per table in core/src/plc_app/image_tables.h. Every value",
		"# carries the unit of the ADDRESS it stores: the three BOOL tables are",
		"# in bits, because %QX addresses bits, and the core converts to the",
		"# [N][8] shape its storage actually has. Zero means the program",
		"# addresses nothing there and the runtime allocates nothing for it.",
		fmt.Sprintf("format_version=%d", ImageConfFormatVersion),
	}
	for _, key := range ImageTableKeys {
		lines = append(lines, fmt.Sprintf("%s=%d %s", key, sizes[key], ImageTableUnits[key]))
	}
	return writeReplacing(path, strings.Join(lines, "\n")+"\n")
}

// DescribeImageConf is describe_image_conf.
func DescribeImageConf(sizes map[string]int64) string {
	var used []string
	for _, key := range ImageTableKeys {
		if sizes[key] > 0 {
			used = append(used, fmt.Sprintf("%s=%d %s", key, sizes[key], ImageTableUnits[key]))
		}
	}
	if len(used) == 0 {
		return "every table zero"
	}
	return strings.Join(used, ", ")
}

// applyImageConf is plcapp_management.apply_image_conf.
func (p *Program) applyImageConf(generatedDir string) error {
	uploaded := pyJoin(generatedDir, "image.conf")
	dest := p.imageConfPath()
	if !exists(p.at(uploaded)) {
		removed, err := removeIfExists(dest)
		if err != nil {
			return err
		}
		if removed {
			p.State.Log("[INFO] Image: removed stale image.conf (this upload carries no " +
				"sizes; the runtime will size the image from the program)\n")
		}
		return nil
	}
	conf := ReadImageConf(p.at(uploaded))
	if conf.Version == nil {
		p.logger.Warn(fmt.Sprintf("Image: could not read %s; treating as no sizes", uploaded))
	}
	sizes, err := ValidateImageConf(conf)
	if err != nil {
		p.State.Log("[ERROR] Image: refusing image.conf from upload: " + err.Error() + "\n")
		removed, rmErr := removeIfExists(dest)
		if rmErr != nil {
			return rmErr
		}
		if removed {
			p.State.Log("[INFO] Image: removed previous image.conf\n")
		}
		return nil
	}
	if err := WriteImageConf(dest, sizes); err != nil {
		return err
	}
	p.State.Log("[INFO] Image: installed image.conf from upload (" + DescribeImageConf(sizes) + ")\n")
	return nil
}
