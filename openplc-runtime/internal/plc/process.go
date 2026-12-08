// SPDX-License-Identifier: GPL-3.0-only
// Copyright (c) 2026 Autonomy®

package plc

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"time"
)

// process is a supervised plc_main or EtherDOG: one this server started, or one it found running.
type process interface {
	PID() int
	Alive() bool
	// ExitCode is Popen.poll(): the code once a child exited, negative for a signal; false otherwise.
	ExitCode() (int, bool)
	Signal(sig syscall.Signal) error
	// Wait waits up to timeout (forever when negative) and tells whether the process exited.
	Wait(timeout time.Duration) bool
}

// childProcess is a process started here and reaped by its own goroutine.
type childProcess struct {
	cmd  *exec.Cmd
	done chan struct{}
	code int
}

func startChild(cmd *exec.Cmd) (*childProcess, error) {
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	child := &childProcess{cmd: cmd, done: make(chan struct{})}
	go func() {
		_ = cmd.Wait()
		child.code = exitCodeOf(cmd.ProcessState)
		close(child.done)
	}()
	return child, nil
}

func exitCodeOf(state *os.ProcessState) int {
	if state == nil {
		return -1
	}
	if status, ok := state.Sys().(syscall.WaitStatus); ok && status.Signaled() {
		return -int(status.Signal())
	}
	return state.ExitCode()
}

func (c *childProcess) PID() int { return c.cmd.Process.Pid }

func (c *childProcess) Alive() bool {
	select {
	case <-c.done:
		return false
	default:
		return true
	}
}

func (c *childProcess) ExitCode() (int, bool) {
	select {
	case <-c.done:
		return c.code, true
	default:
		return 0, false
	}
}

func (c *childProcess) Signal(sig syscall.Signal) error {
	if !c.Alive() {
		return nil
	}
	return c.cmd.Process.Signal(sig)
}

func (c *childProcess) Wait(timeout time.Duration) bool {
	if timeout < 0 {
		<-c.done
		return true
	}
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case <-c.done:
		return true
	case <-timer.C:
		return false
	}
}

// foundProcess is a plc_main an earlier server started, watched through /proc.
type foundProcess struct {
	pid   int
	start string
}

func procStat(pid int) (state, start string, ok bool) {
	raw, err := os.ReadFile(filepath.Join("/proc", strconv.Itoa(pid), "stat"))
	if err != nil {
		return "", "", false
	}
	text := string(raw)
	end := strings.LastIndexByte(text, ')')
	if end < 0 {
		return "", "", false
	}
	fields := strings.Fields(text[end+1:])
	if len(fields) < 20 {
		return "", "", false
	}
	return fields[0], fields[19], true
}

func (f *foundProcess) PID() int { return f.pid }

func (f *foundProcess) Alive() bool {
	state, start, ok := procStat(f.pid)
	return ok && start == f.start && state != "Z"
}

func (f *foundProcess) ExitCode() (int, bool) { return 0, false }

func (f *foundProcess) Signal(sig syscall.Signal) error {
	if !f.Alive() {
		return nil
	}
	return syscall.Kill(f.pid, sig)
}

func (f *foundProcess) Wait(timeout time.Duration) bool {
	deadline := time.Now().Add(timeout)
	for f.Alive() {
		if timeout >= 0 && time.Now().After(deadline) {
			return false
		}
		time.Sleep(50 * time.Millisecond)
	}
	return true
}

func procPIDs() []int {
	entries, err := os.ReadDir("/proc")
	if err != nil {
		return nil
	}
	var pids []int
	for _, entry := range entries {
		if pid, err := strconv.Atoi(entry.Name()); err == nil {
			pids = append(pids, pid)
		}
	}
	sort.Ints(pids)
	return pids
}

// findRunningProcess is RuntimeManager.find_running_process: a process whose executable is
// runtimePath, or whose command line contains it. Nil without /proc.
func findRunningProcess(runtimePath string) process {
	for _, pid := range procPIDs() {
		dir := filepath.Join("/proc", strconv.Itoa(pid))
		if exe, err := os.Readlink(filepath.Join(dir, "exe")); err == nil && exe != "" {
			exe = strings.TrimSuffix(exe, " (deleted)")
			exeInfo, err1 := os.Stat(exe)
			pathInfo, err2 := os.Stat(runtimePath)
			if err1 != nil || err2 != nil {
				continue
			}
			if os.SameFile(exeInfo, pathInfo) {
				if found := newFoundProcess(pid); found != nil {
					return found
				}
				continue
			}
		}
		raw, err := os.ReadFile(filepath.Join(dir, "cmdline"))
		if err != nil || len(raw) == 0 {
			continue
		}
		args := strings.Split(strings.TrimRight(string(raw), "\x00"), "\x00")
		if strings.Contains(strings.Join(args, " "), runtimePath) {
			if found := newFoundProcess(pid); found != nil {
				return found
			}
		}
	}
	return nil
}

func newFoundProcess(pid int) *foundProcess {
	_, start, ok := procStat(pid)
	if !ok {
		return nil
	}
	return &foundProcess{pid: pid, start: start}
}

// processesRunning is etherdog_manager._processes_running: PIDs whose executable is binary.
func processesRunning(binary string) []int {
	targets := map[string]bool{}
	for _, candidate := range []string{binary, binary + ".exe"} {
		if info, err := os.Stat(candidate); err == nil && info.Mode().IsRegular() {
			if real, err := filepath.EvalSymlinks(candidate); err == nil {
				if abs, err := filepath.Abs(real); err == nil {
					targets[abs] = true
				}
			}
		}
	}
	if len(targets) == 0 {
		return nil
	}
	if info, err := os.Stat("/proc"); err != nil || !info.IsDir() {
		return nil
	}
	self := os.Getpid()
	var pids []int
	for _, pid := range procPIDs() {
		if pid == self {
			continue
		}
		exe, err := os.Readlink(filepath.Join("/proc", strconv.Itoa(pid), "exe"))
		if err != nil {
			continue
		}
		exe = strings.TrimSuffix(exe, " (deleted)")
		if targets[realPath(exe)] {
			pids = append(pids, pid)
		}
	}
	return pids
}

// realPath is os.path.realpath: symlinks resolved as far as the path exists.
func realPath(path string) string {
	abs, err := filepath.Abs(path)
	if err != nil {
		return path
	}
	if resolved, err := filepath.EvalSymlinks(abs); err == nil {
		return resolved
	}
	parent, base := filepath.Dir(abs), filepath.Base(abs)
	if parent == abs {
		return abs
	}
	return filepath.Join(realPath(parent), base)
}

// terminateResult reports why terminate gave up, for the caller's log.
type terminateResult int

const (
	terminated terminateResult = iota
	terminateDenied
	terminateStuck
)

// terminate is etherdog_manager._terminate: SIGTERM, then SIGKILL once timeout passes.
func terminate(pid int, timeout time.Duration) (terminateResult, error) {
	for _, sig := range []syscall.Signal{syscall.SIGTERM, syscall.SIGKILL} {
		if err := syscall.Kill(pid, sig); err != nil {
			if errors.Is(err, syscall.ESRCH) {
				return terminated, nil
			}
			return terminateDenied, err
		}
		deadline := time.Now().Add(timeout)
		for time.Now().Before(deadline) {
			if err := syscall.Kill(pid, 0); errors.Is(err, syscall.ESRCH) {
				return terminated, nil
			}
			time.Sleep(100 * time.Millisecond)
		}
	}
	return terminateStuck, nil
}
