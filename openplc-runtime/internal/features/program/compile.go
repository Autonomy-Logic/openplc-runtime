// SPDX-License-Identifier: GPL-3.0-only
// Copyright (c) 2026 Autonomy®

package program

import (
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"strings"
	"sync"
	"syscall"
	"time"
)

// maxBuildLogLine bounds one line of compiler output; the rest of a longer line is dropped.
const maxBuildLogLine = 64 << 10

// UpdatePluginConfigurations is update_plugin_configurations(generated_dir).
func (p *Program) UpdatePluginConfigurations(generatedDir string) error {
	const confFile = "plugins.conf"
	confDir := pyJoin(generatedDir, "conf")
	log := p.State.Log
	log(fmt.Sprintf("[DEBUG] update_plugin_configurations called with generated_dir='%s'\n", generatedDir))
	log(fmt.Sprintf("[DEBUG] Looking for config files in: %s\n", confDir))

	config := LoadPluginsConfiguration(p.cfg.Root, confFile, p.logger)
	log(fmt.Sprintf("[DEBUG] Loaded %d plugins from %s\n", len(config.Plugins), confFile))
	for _, plugin := range config.Plugins {
		log(fmt.Sprintf("[DEBUG] Initial state - %s: enabled=%s, config_path='%s'\n", plugin.Name, pyBool(plugin.Enabled), plugin.ConfigPath))
	}

	updated := 0
	if !exists(p.at(confDir)) {
		log(fmt.Sprintf("[INFO] No conf directory found in %s, disabling all plugins\n", generatedDir))
		var messages []string
		for _, plugin := range config.Plugins {
			if plugin.Enabled {
				plugin.Enabled = false
				updated++
				messages = append(messages, fmt.Sprintf("Disabled plugin '%s' (no conf directory found)", plugin.Name))
			}
		}
		log("[INFO] Found 0 config files (no conf directory): []\n")
		for _, message := range messages {
			log("[INFO] " + message + "\n")
		}
	} else {
		n, messages, err := config.UpdateFromConfigDir(confDir)
		if err != nil {
			return err
		}
		updated = n
		order, _ := config.jsonConfigs(confDir)
		log(fmt.Sprintf("[INFO] Found %d config files in %s: %s\n", len(order), confDir, pyStrList(order)))
		for _, message := range messages {
			if strings.Contains(message, "Copied config file") || strings.Contains(message, "Enabled plugin") ||
				strings.Contains(message, "Disabled plugin") {
				log("[INFO] " + message + "\n")
			} else {
				log("[WARNING] " + message + "\n")
			}
		}
	}

	if !config.Save(confFile, p.logger) {
		log("[ERROR] Failed to save updated plugin configuration\n")
		return nil
	}
	log(fmt.Sprintf("[INFO] Plugin configuration update complete. %d plugins updated.\n", updated))
	for _, plugin := range config.Plugins {
		log(fmt.Sprintf("[DEBUG] Final state - %s: enabled=%s, config_path='%s'\n", plugin.Name, pyBool(plugin.Enabled), plugin.ConfigPath))
	}
	total, enabled, python, native := config.Summary()
	log(fmt.Sprintf("[INFO] Plugin summary: %d/%d enabled (%d Python, %d Native)\n", enabled, total, python, native))
	if issues := config.Validate(); len(issues) > 0 {
		log("[WARNING] Plugin validation issues found:\n")
		for _, issue := range issues {
			log("[WARNING] " + issue + "\n")
		}
	}
	return nil
}

// waitForIdle is _wait_for_plc_idle: true once STATUS answers without TRANSITIONING.
func (p *Program) waitForIdle(timeout time.Duration) bool {
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		resp := p.cfg.Runtime.StatusPLC()
		if resp != "" && !strings.Contains(strings.ToUpper(resp), "TRANSITIONING") {
			return true
		}
		time.Sleep(p.poll)
	}
	return false
}

// EnsurePLCStopped is ensure_plc_stopped: (stopped, wasRunning).
func (p *Program) EnsurePLCStopped(timeout time.Duration) (bool, bool) {
	if !p.waitForIdle(timeout) {
		return false, false
	}
	if !strings.Contains(strings.ToUpper(p.cfg.Runtime.StatusPLC()), "RUNNING") {
		return true, false
	}
	p.cfg.Runtime.StopPLC()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		resp := strings.ToUpper(p.cfg.Runtime.StatusPLC())
		if !strings.Contains(resp, "RUNNING") && !strings.Contains(resp, "TRANSITIONING") {
			return true, true
		}
		time.Sleep(p.poll)
	}
	return false, true
}

// discardNewProgram is _discard_new_program.
func (p *Program) discardNewProgram() {
	if err := os.Remove(p.at("build/new_libplc.so")); err != nil && !errors.Is(err, fs.ErrNotExist) {
		p.State.Log("[WARNING] Could not remove build/new_libplc.so: " + pyOSError(err) + "\n")
	}
}

// RunCompile is run_compile: an optional clean, compile.sh, STOP, compile-clean.sh, then the plugin
// configuration. A failed build keeps the running program; the staged snapshot is promoted or discarded.
func (p *Program) RunCompile(generatedDir string, clean bool) {
	defer func() {
		if p.State.Status() == StatusSuccess {
			p.Snapshots.Promote()
		} else {
			p.Snapshots.DiscardStaged()
		}
		if p.compileDone != nil {
			p.compileDone()
		}
	}()
	if err := p.runCompile(generatedDir, clean); err != nil {
		p.State.Log("[ERROR] Compile orchestrator crashed: " + pyErrorText(err) + "\n")
		p.State.finish(StatusFailed, -1)
	}
}

func (p *Program) runCompile(generatedDir string, clean bool) error {
	p.State.SetStatus(StatusCompiling)
	p.State.Log("[INFO] Starting compilation\n")
	if clean {
		p.cleanBuild()
	}
	compileOK, err := p.runStep("Build", "./scripts/compile.sh")
	if err != nil {
		return err
	}
	if !compileOK {
		p.discardNewProgram()
		p.State.finish(StatusFailed, 1)
		p.State.Log("[WARNING] PLC program has not been updated because the build failed\n")
		return nil
	}
	p.cfg.Runtime.StopPLC()
	if !p.waitForIdle(p.idleTimeout) {
		p.State.Log("[WARNING] Runtime stayed in TRANSITIONING for 30s; proceeding with cleanup anyway\n")
	}
	cleanupOK, err := p.runStep("Cleanup", "./scripts/compile-clean.sh")
	if err != nil {
		return err
	}
	if !cleanupOK {
		p.State.finish(StatusFailed, 1)
		p.State.Log("[WARNING] PLC program has not been updated because the build failed\n")
		return nil
	}
	p.State.finish(StatusCompiling, 0)
	if err := p.UpdatePluginConfigurations(generatedDir); err != nil {
		p.State.Log("[ERROR] Failed to update plugin configurations: " + pyErrorText(err) + "\n")
		p.State.finish(StatusFailed, 1)
		return nil
	}
	p.State.SetStatus(StatusSuccess)
	p.cfg.Runtime.ResetCrashTracking()
	return nil
}

// cleanBuild wipes core/build and the ccache contents for "Clean build and upload".
func (p *Program) cleanBuild() {
	p.State.Log("[INFO] Clean build requested — wiping core/build/ and ccache\n")
	if buildDir := "core/build"; exists(p.at(buildDir)) {
		if err := os.RemoveAll(p.at(buildDir)); err != nil {
			p.State.Log(fmt.Sprintf("[WARNING] Failed to remove %s: %s\n", buildDir, pyOSError(err)))
		}
	}
	cmd := exec.Command("ccache", "-C")
	cmd.Dir = p.cfg.Root
	var stderr bytes.Buffer
	cmd.Stdout = io.Discard
	cmd.Stderr = &limitedBuffer{buf: &stderr, max: maxBuildLogLine}
	err := cmd.Run()
	var exitErr *exec.ExitError
	switch {
	case err == nil:
		p.State.Log("[INFO] ccache cleared\n")
	case errors.As(err, &exitErr):
		detail := strings.TrimSpace(replaceInvalidUTF8(stderr.Bytes()))
		if detail == "" {
			detail = "no error output"
		}
		p.State.Log(fmt.Sprintf("[WARNING] ccache -C exited %d: %s\n", exitCode(exitErr), detail))
	default:
		p.State.Log("[INFO] ccache not installed — skipping cache wipe\n")
	}
}

// runStep runs bash script, streaming stdout and "[ERROR] "-prefixed stderr into the build log.
// ok is the zero exit; err is a failure to start the process.
func (p *Program) runStep(step, script string) (bool, error) {
	cmd := exec.Command(p.shell, script)
	cmd.Dir = p.cfg.Root
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return false, err
	}
	stderr, err := cmd.StderrPipe()
	if err != nil {
		return false, err
	}
	if err := cmd.Start(); err != nil {
		var execErr *exec.Error
		if errors.As(err, &execErr) {
			return false, &fs.PathError{Op: "exec", Path: p.shell, Err: syscall.ENOENT}
		}
		return false, err
	}
	var wg sync.WaitGroup
	for _, stream := range []struct {
		r      io.Reader
		prefix string
	}{{stdout, ""}, {stderr, "[ERROR] "}} {
		wg.Add(1)
		go func() {
			defer wg.Done()
			p.drain(stream.r, stream.prefix)
		}()
	}
	wg.Wait()
	err = cmd.Wait()
	var exitErr *exec.ExitError
	if err != nil && !errors.As(err, &exitErr) {
		return false, err
	}
	if err == nil {
		p.State.Log(fmt.Sprintf("[INFO] %s finished successfully\n", step))
		return true, nil
	}
	p.State.Log(fmt.Sprintf("[ERROR] %s failed (exit=%d)\n", step, exitCode(exitErr)))
	return false, nil
}

// exitCode is Popen.returncode: the exit status, or minus the signal that ended the process.
func exitCode(err *exec.ExitError) int {
	if status, ok := err.Sys().(syscall.WaitStatus); ok && status.Signaled() {
		return -int(status.Signal())
	}
	return err.ExitCode()
}

// drain logs each line of r with prefix, text-mode style: universal newlines, invalid UTF-8 replaced.
func (p *Program) drain(r io.Reader, prefix string) {
	reader := bufio.NewReaderSize(r, 32<<10)
	var line []byte
	afterCR := false
	emit := func(end string) {
		p.State.Log(prefix + replaceInvalidUTF8(line) + end)
		line = line[:0]
	}
	for {
		c, err := reader.ReadByte()
		if err != nil {
			if len(line) > 0 {
				emit("")
			}
			if !errors.Is(err, io.EOF) {
				p.State.Log("[WARNING] Log drainer crashed: " + err.Error() + "\n")
			}
			return
		}
		switch {
		case c == '\n' && afterCR:
			afterCR = false
		case c == '\n' || c == '\r':
			emit("\n")
			afterCR = c == '\r'
		default:
			afterCR = false
			if len(line) < maxBuildLogLine {
				line = append(line, c)
			}
		}
	}
}

// limitedBuffer keeps the first max bytes written to it.
type limitedBuffer struct {
	buf *bytes.Buffer
	max int
}

func (l *limitedBuffer) Write(data []byte) (int, error) {
	if room := l.max - l.buf.Len(); room > 0 {
		if len(data) > room {
			l.buf.Write(data[:room])
		} else {
			l.buf.Write(data)
		}
	}
	return len(data), nil
}
