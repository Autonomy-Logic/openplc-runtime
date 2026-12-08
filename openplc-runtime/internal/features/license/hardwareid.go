// SPDX-License-Identifier: GPL-3.0-only
// Copyright (c) 2026 Autonomy®

package license

import (
	"context"
	"errors"
	"io/fs"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"time"
)

// ComputeTimeout is hardware_id.COMPUTE_TIMEOUT_S.
const ComputeTimeout = 30 * time.Second

var (
	idPattern      = regexp.MustCompile(`^hw2:[0-9a-f]{64}$`)
	elementPattern = regexp.MustCompile(`^(serial|uuid|board|mac|cpu|instance) ([0-9a-f]{64})$`)
)

// Element is one "<kind> <hash>" line of a hardware ID record.
type Element struct {
	Kind string
	Hash string
}

// HardwareIDRecord is the stored record: the ID line, then the element lines.
type HardwareIDRecord struct {
	Value    string
	Elements []Element
}

// ParseRecord is hardware_id.parse_record; nil when text is not a well-formed record.
func ParseRecord(text string) *HardwareIDRecord {
	var lines []string
	for _, line := range pySplitLines(text) {
		if stripped := pyStrip(line); stripped != "" {
			lines = append(lines, stripped)
		}
	}
	if len(lines) == 0 || !idPattern.MatchString(lines[0]) {
		return nil
	}
	record := &HardwareIDRecord{Value: lines[0], Elements: []Element{}}
	for _, line := range lines[1:] {
		match := elementPattern.FindStringSubmatch(line)
		if match == nil {
			return nil
		}
		record.Elements = append(record.Elements, Element{Kind: match[1], Hash: match[2]})
	}
	return record
}

// ScriptRunner runs the hardware ID script with args and returns its exit code.
type ScriptRunner func(ctx context.Context, args []string) (int, error)

// HardwareID reads and refreshes the hardware ID v2 record (webserver/hardware_id.py).
type HardwareID struct {
	StoredPath string // <persistent data dir>/hardware-id
	ScriptPath string // scripts/hardware-id.sh
	Logger     *slog.Logger
	Run        ScriptRunner
}

// NewHardwareID uses the record under dataDir and the script at scriptPath, run with bash.
func NewHardwareID(dataDir, scriptPath string, logger *slog.Logger) *HardwareID {
	return &HardwareID{
		StoredPath: filepath.Join(dataDir, "hardware-id"),
		ScriptPath: scriptPath,
		Logger:     logger,
		Run:        runScript,
	}
}

func runScript(ctx context.Context, args []string) (int, error) {
	ctx, cancel := context.WithTimeout(ctx, ComputeTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, args[0], args[1:]...)
	err := cmd.Run()
	if ctx.Err() != nil {
		return 0, ctx.Err()
	}
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) {
		return exitErr.ExitCode(), nil
	}
	if err != nil {
		return 0, err
	}
	return 0, nil
}

func (h *HardwareID) read() *HardwareIDRecord {
	raw, err := os.ReadFile(h.StoredPath)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		h.Logger.Warn("Cannot read hardware ID record", "path", h.StoredPath, "err", err)
		return nil
	}
	record := ParseRecord(string(raw))
	if record == nil {
		h.Logger.Warn("Ignoring malformed hardware ID record", "path", h.StoredPath)
	}
	return record
}

// Current is hardware_id.current: the stored record, nil when missing or malformed.
func (h *HardwareID) Current() *HardwareIDRecord { return h.read() }

// EnsureStored is hardware_id.ensure_stored: recompute the record at boot and store it when it changed.
func (h *HardwareID) EnsureStored(ctx context.Context) {
	previous := h.read()
	code, err := h.Run(ctx, []string{"bash", h.ScriptPath, "--store", h.StoredPath})
	if err != nil {
		h.Logger.Warn("Hardware ID computation failed", "err", err)
		return
	}
	if code != 0 {
		h.Logger.Info("No hardware ID can be derived on this device", "exit", code)
		return
	}
	record := h.read()
	switch {
	case record == nil:
		h.Logger.Warn("Hardware ID record is unreadable after storing it", "path", h.StoredPath)
	case previous == nil:
		h.Logger.Info("Hardware ID stored: " + record.Value)
	case previous.Value != record.Value:
		h.Logger.Warn("Hardware ID changed from " + previous.Value + " to " + record.Value)
	}
}
