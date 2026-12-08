// SPDX-License-Identifier: GPL-3.0-only
// Copyright (c) 2026 Autonomy®

package program

import (
	"errors"
	"fmt"
	"io/fs"
	"math/big"
	"os"
	"path/filepath"
	"strings"
)

// Retain flush period bounds of retain_config.py.
const (
	DefaultFlushSeconds = 5
	MinFlushSeconds     = 1
	MaxFlushSeconds     = 3600
)

// RetainConfigError is retain_config.RetainConfigError.
type RetainConfigError struct{ msg string }

func (e *RetainConfigError) Error() string { return e.msg }

// RetainConf is the dict read_retain_conf_file returns.
type RetainConf struct {
	Enabled      bool
	Path         string
	FlushSeconds *big.Int
}

// ReadRetainConf is read_retain_conf_file: defaults for anything unset, defaults for a missing file.
func ReadRetainConf(path, defaultPath string) (RetainConf, error) {
	cfg := RetainConf{Path: defaultPath, FlushSeconds: big.NewInt(DefaultFlushSeconds)}
	err := eachTextLine(path, func(raw string) {
		line := strings.TrimSpace(raw)
		if line == "" || strings.HasPrefix(line, "#") || !strings.Contains(line, "=") {
			return
		}
		key, value, _ := strings.Cut(line, "=")
		key, value = strings.TrimSpace(key), strings.TrimSpace(value)
		switch key {
		case "enabled":
			cfg.Enabled = value == "1" || value == "true" || value == "True"
		case "path":
			if value != "" {
				cfg.Path = value
			}
		case "flush_seconds":
			if n, ok := pyInt(value); ok {
				cfg.FlushSeconds = n
			}
		}
	})
	if errors.Is(err, fs.ErrNotExist) {
		return cfg, nil
	}
	return cfg, err
}

// WriteRetainConf is write_retain_conf_file: the stanza through a ".conf.tmp" sibling, fsynced and renamed.
func WriteRetainConf(path string, enabled bool, pathValue string, flushSeconds *big.Int) error {
	flag := "0"
	if enabled {
		flag = "1"
	}
	body := "# Persistent storage for RETAIN variables.\n" +
		"# Installed from the program upload; the project's Persistent Storage\n" +
		"# settings are the source. Read by the PLC application at program load.\n" +
		"# Edits here are overwritten on the next upload.\n" +
		"enabled=" + flag + "\n" +
		"path=" + pathValue + "\n" +
		"flush_seconds=" + flushSeconds.String() + "\n"
	return writeReplacing(path, body)
}

// writeReplacing writes body to path with Path.with_suffix(".conf.tmp"), fsync and os.replace.
func writeReplacing(path, body string) error {
	tmp := strings.TrimSuffix(path, filepath.Ext(path)) + ".conf.tmp"
	f, err := os.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o666)
	if err != nil {
		return err
	}
	if _, err := f.WriteString(body); err != nil {
		_ = f.Close()
		return err
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

// ValidateRetainPath is validate_retain_path.
func ValidateRetainPath(path string) (string, error) {
	candidate := strings.TrimSpace(path)
	if candidate == "" {
		return "", &RetainConfigError{"A storage path is required when retention is enabled."}
	}
	if !strings.HasPrefix(candidate, "/") {
		return "", &RetainConfigError{"The storage path must be absolute."}
	}
	normalised := pyNormpath(candidate)
	if normalised != strings.TrimRight(candidate, "/") && normalised != candidate {
		return "", &RetainConfigError{fmt.Sprintf(
			"The storage path must be given in normalised form (did you mean %s?).", normalised)}
	}
	if isDir(normalised) {
		return "", &RetainConfigError{"The storage path names a directory, not a file."}
	}
	parent := pyDirname(normalised)
	if !isDir(parent) {
		return "", &RetainConfigError{fmt.Sprintf(
			"The directory %s does not exist, so nothing could be written there.", parent)}
	}
	return normalised, nil
}

// ValidateFlushSeconds is validate_flush_seconds.
func ValidateFlushSeconds(seconds *big.Int) error {
	if seconds.Cmp(big.NewInt(MinFlushSeconds)) < 0 || seconds.Cmp(big.NewInt(MaxFlushSeconds)) > 0 {
		return &RetainConfigError{fmt.Sprintf(
			"The flush period must be between %d and %d seconds.", MinFlushSeconds, MaxFlushSeconds)}
	}
	return nil
}

// applyRetainConf is plcapp_management.apply_retain_conf.
func (p *Program) applyRetainConf(generatedDir string) error {
	uploaded := pyJoin(generatedDir, "retain.conf")
	dest := p.retainConfPath()
	if !exists(p.at(uploaded)) {
		removed, err := removeIfExists(dest)
		if err != nil {
			return err
		}
		if removed {
			p.State.Log("[INFO] Retain: removed stale retain.conf (persistent storage not " +
				"configured in this project)\n")
		}
		return nil
	}
	cfg, err := ReadRetainConf(p.at(uploaded), p.defaultRetainPath())
	if err != nil {
		return err
	}
	if cfg.Enabled {
		_, err := ValidateRetainPath(cfg.Path)
		if err == nil {
			err = ValidateFlushSeconds(cfg.FlushSeconds)
		}
		if err != nil {
			p.State.Log("[ERROR] Retain: refusing retain.conf from upload: " + err.Error() + "\n")
			removed, rmErr := removeIfExists(dest)
			if rmErr != nil {
				return rmErr
			}
			if removed {
				p.State.Log("[INFO] Retain: removed previous retain.conf\n")
			}
			return nil
		}
	}
	if err := WriteRetainConf(dest, cfg.Enabled, cfg.Path, cfg.FlushSeconds); err != nil {
		return err
	}
	state := "off"
	if cfg.Enabled {
		state = "on"
	}
	p.State.Log("[INFO] Retain: installed retain.conf from upload (persistent storage " + state + ")\n")
	return nil
}
