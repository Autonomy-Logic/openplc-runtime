// SPDX-License-Identifier: GPL-3.0-only
// Copyright (c) 2026 Autonomy®

// Package plc starts and supervises plc_main and EtherDOG, talks to plc_main over its command
// socket and collects the log lines both write to the log socket (webserver/runtimemanager.py,
// unixclient.py, unixserver.py, logger/ and etherdog_manager.py).
package plc

import (
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"
)

const (
	// MaxRapidCrashes within RapidCrashWindow restart plc_main in safe mode.
	MaxRapidCrashes  = 3
	RapidCrashWindow = 30 * time.Second
	// RuntimeExitWatchdogFault is PLC_EXIT_WATCHDOG_FAULT of core/src/plc_app/task_policy.h.
	RuntimeExitWatchdogFault = 42
	// RuntimeShutdownTimeout is the SIGTERM grace period before SIGKILL.
	RuntimeShutdownTimeout = 15 * time.Second
	// StartReplyTimeout is how long START waits for a gated start to decide.
	StartReplyTimeout = 15 * time.Second
	// PluginCommandTimeout is the send_plugin_command default.
	PluginCommandTimeout = 10 * time.Second
	monitorInterval      = 2 * time.Second
	monitorJoinTimeout   = 5 * time.Second
)

// RuntimeSocketWait is how long a freshly started plc_main gets to open its command socket.
var RuntimeSocketWait = 10 * time.Second

// Reply is a plc_main answer; Valid is false where Python returns None.
type Reply struct {
	Text  string
	Valid bool
}

func someReply(text string) Reply { return Reply{Text: text, Valid: true} }

// JSON is the value jsonify writes: the text, or null.
func (r Reply) JSON() any {
	if !r.Valid {
		return nil
	}
	return r.Text
}

// Config holds what RuntimeManager is built with.
type Config struct {
	RuntimePath   string // ./build/plc_main
	CommandSocket string // /run/runtime/plc_runtime.socket
	LogSocket     string // /run/runtime/log_runtime.socket
	PrintDebug    bool
	Logs          *LogBuffer
	Logger        *slog.Logger // nil: Logs.Logger()
}

// Manager is RuntimeManager: it starts plc_main, restarts it when it exits and forwards commands.
type Manager struct {
	cfg       Config
	logger    *slog.Logger
	logs      *LogBuffer
	logServer *LogServer
	client    *Client

	mu          sync.Mutex
	process     process
	running     bool
	stopMonitor chan struct{}
	monitorDone chan struct{}

	crashMu    sync.Mutex
	crashTimes []time.Time
	safeMode   bool

	now          func() time.Time
	alive        func() bool
	spawnProcess func(safeMode, afterFault bool)
	stopLogs     func()
	closeSocket  func()
	findRunning  func(string) process
}

// New builds the manager; nothing runs before Start.
func New(cfg Config) *Manager {
	if cfg.Logs == nil {
		cfg.Logs = NewLogBuffer(cfg.PrintDebug, nil)
	}
	logger := cfg.Logger
	if logger == nil {
		logger = cfg.Logs.Logger()
	}
	m := &Manager{
		cfg:       cfg,
		logger:    logger,
		logs:      cfg.Logs,
		logServer: NewLogServer(cfg.LogSocket, cfg.Logs, logger),
		client:    NewClient(cfg.CommandSocket, logger),
		now:       time.Now,
	}
	m.alive = m.isRuntimeAlive
	m.spawnProcess = m.startRuntimeProcess
	m.stopLogs = m.logServer.Stop
	m.closeSocket = m.client.Close
	m.findRunning = findRunningProcess
	return m
}

// RuntimeSocket is the command connection, shared with the debug websocket.
func (m *Manager) RuntimeSocket() *Client { return m.client }

// Logs is the shared log buffer.
func (m *Manager) Logs() *LogBuffer { return m.logs }

// SafeMode tells whether plc_main is kept in safe mode.
func (m *Manager) SafeMode() bool {
	m.crashMu.Lock()
	defer m.crashMu.Unlock()
	return m.safeMode
}

func (m *Manager) connectRuntimeSocket(report bool) bool {
	if err := m.client.Connect(); err != nil {
		if report {
			m.logger.Error(fmt.Sprintf("Failed to connect to runtime socket: %s", err))
		}
		return false
	}
	if !m.client.IsConnected() {
		if report {
			m.logger.Error(fmt.Sprintf("Failed to connect to runtime socket %s", m.cfg.CommandSocket))
		}
		return false
	}
	return true
}

// connectWhenReady waits while a freshly started plc_main opens its socket.
func (m *Manager) connectWhenReady() {
	deadline := time.Now().Add(RuntimeSocketWait)
	for time.Now().Before(deadline) {
		if m.connectRuntimeSocket(false) {
			return
		}
		if !m.alive() {
			break
		}
		time.Sleep(200 * time.Millisecond)
	}
	m.connectRuntimeSocket(true)
}

func (m *Manager) command(safeMode, afterFault bool) *exec.Cmd {
	args := []string{}
	if m.cfg.PrintDebug {
		args = append(args, "--print-debug")
	}
	if safeMode {
		args = append(args, "--safe-mode")
		if afterFault {
			args = append(args, "--fault")
		}
	}
	cmd := exec.Command(m.cfg.RuntimePath, args...)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr
	return cmd
}

func (m *Manager) spawn(safeMode, afterFault bool) {
	child, err := startChild(m.command(safeMode, afterFault))
	m.mu.Lock()
	if err != nil {
		m.process = nil
	} else {
		m.process = child
	}
	m.mu.Unlock()
	if err != nil {
		m.logger.Error(fmt.Sprintf("Failed to start PLC runtime process: %s", err))
	}
}

// Start creates the socket folders, adopts a running plc_main or starts one, and starts the monitor.
func (m *Manager) Start() {
	m.mu.Lock()
	if m.running {
		m.mu.Unlock()
		m.logger.Warn("Runtime manager already running")
		return
	}
	m.running = true
	m.mu.Unlock()

	for _, socket := range []struct{ path, what string }{
		{m.cfg.CommandSocket, "PLC socket"}, {m.cfg.LogSocket, "log socket"},
	} {
		dir := filepath.Dir(socket.path)
		if _, err := os.Stat(dir); err == nil {
			continue
		}
		if err := os.MkdirAll(dir, 0o777); err != nil {
			m.logger.Error(fmt.Sprintf("Failed to create directory for %s: %s", socket.what, err))
		} else {
			m.logger.Info(fmt.Sprintf("Created directory for %s: %s", socket.what, dir))
		}
	}

	if found := m.findRunning(m.cfg.RuntimePath); found != nil {
		m.logger.Info(fmt.Sprintf("Found existing PLC runtime process with PID %d", found.PID()))
		m.mu.Lock()
		m.process = found
		m.mu.Unlock()
		m.logServer.Start()
		m.connectRuntimeSocket(true)
	} else {
		m.logger.Info("Starting PLC runtime core...")
		m.logServer.Start()
		m.spawn(false, false)
		m.connectWhenReady()
	}

	m.mu.Lock()
	if m.monitorDone == nil || closed(m.monitorDone) {
		m.stopMonitor, m.monitorDone = make(chan struct{}), make(chan struct{})
		go m.monitor(m.stopMonitor, m.monitorDone)
	}
	m.mu.Unlock()
}

func closed(ch chan struct{}) bool {
	select {
	case <-ch:
		return true
	default:
		return false
	}
}

func (m *Manager) isRuntimeAlive() bool {
	m.mu.Lock()
	proc := m.process
	m.mu.Unlock()
	return proc != nil && proc.Alive()
}

// startRuntimeProcess starts plc_main, in safe mode after a watchdog fault or repeated crashes.
func (m *Manager) startRuntimeProcess(safeMode, afterFault bool) {
	m.logServer.Start()
	m.spawn(safeMode, afterFault)
	m.connectWhenReady()
}

func (m *Manager) recordCrash() bool {
	m.crashMu.Lock()
	defer m.crashMu.Unlock()
	now := m.now()
	kept := m.crashTimes[:0]
	for _, t := range m.crashTimes {
		if now.Sub(t) < RapidCrashWindow {
			kept = append(kept, t)
		}
	}
	m.crashTimes = append(kept, now)
	return len(m.crashTimes) >= MaxRapidCrashes
}

// handleRuntimeExit restarts plc_main that exited: safe mode on a watchdog fault or repeated crashes.
func (m *Manager) handleRuntimeExit() {
	m.mu.Lock()
	proc := m.process
	m.mu.Unlock()
	code, hasCode := 0, false
	if proc != nil {
		code, hasCode = proc.ExitCode()
	}
	m.stopLogs()
	m.closeSocket()

	if hasCode && code == RuntimeExitWatchdogFault {
		m.logger.Error(fmt.Sprintf("PLC runtime exited after an unrecoverable watchdog fault (code %d). "+
			"Restarting in SAFE MODE - PLC program will NOT be loaded. "+
			"Upload a corrected program to recover.", code))
		m.crashMu.Lock()
		m.safeMode = true
		m.crashMu.Unlock()
		m.spawnProcess(true, true)
		return
	}

	codeText := "None"
	if hasCode {
		codeText = fmt.Sprint(code)
	}
	m.logger.Warn(fmt.Sprintf("PLC runtime process died unexpectedly (exit code %s)", codeText))
	if m.recordCrash() {
		m.crashMu.Lock()
		if !m.safeMode {
			m.logger.Error(fmt.Sprintf("PLC program caused %d crashes within %d seconds. "+
				"Restarting runtime in SAFE MODE - PLC program will NOT be loaded. "+
				"Upload a corrected program to recover.", MaxRapidCrashes, int(RapidCrashWindow.Seconds())))
			m.safeMode = true
		}
		m.crashMu.Unlock()
		m.spawnProcess(true, false)
		return
	}
	m.crashMu.Lock()
	staySafe := m.safeMode
	m.crashMu.Unlock()
	suffix := ""
	if staySafe {
		suffix = " in SAFE MODE"
	}
	m.logger.Warn(fmt.Sprintf("Restarting PLC runtime%s...", suffix))
	m.spawnProcess(staySafe, false)
}

func (m *Manager) monitor(stop, done chan struct{}) {
	defer close(done)
	for {
		select {
		case <-stop:
			return
		default:
		}
		if !m.alive() {
			m.handleRuntimeExit()
		} else {
			if !m.logServer.Running() {
				m.logServer.Start()
			}
			if !m.client.IsConnected() {
				m.connectRuntimeSocket(true)
			}
		}
		select {
		case <-stop:
			return
		case <-time.After(monitorInterval):
		}
	}
}

// Stop asks plc_main to stop the program, then terminates it (SIGKILL after RuntimeShutdownTimeout).
func (m *Manager) Stop() {
	if err := m.client.SendMessage("STOP\n"); err != nil {
		m.logger.Error(fmt.Sprintf("Failed to send STOP to PLC runtime (unexpected): %s", err))
	}
	m.mu.Lock()
	m.running = false
	stop, done := m.stopMonitor, m.monitorDone
	m.mu.Unlock()
	if stop != nil && !closed(stop) {
		close(stop)
	}
	if done != nil {
		select {
		case <-done:
		case <-time.After(monitorJoinTimeout):
		}
	}
	time.Sleep(time.Second)
	m.mu.Lock()
	proc := m.process
	m.mu.Unlock()
	if proc != nil {
		if err := proc.Signal(syscall.SIGTERM); err != nil {
			m.logger.Debug(fmt.Sprintf("SIGTERM to PLC runtime failed: %s", err))
		}
		if !proc.Wait(RuntimeShutdownTimeout) {
			m.logger.Warn(fmt.Sprintf("PLC runtime did not exit within %d s of SIGTERM; killing it", int(RuntimeShutdownTimeout.Seconds())))
			if err := proc.Signal(syscall.SIGKILL); err != nil {
				m.logger.Debug(fmt.Sprintf("SIGKILL to PLC runtime failed: %s", err))
			}
		}
		m.mu.Lock()
		m.process = nil
		m.mu.Unlock()
	}
	m.logServer.Stop()
	m.client.Close()
}

// ResetCrashTracking forgets earlier crashes and leaves safe mode, after a program upload.
func (m *Manager) ResetCrashTracking() {
	m.crashMu.Lock()
	defer m.crashMu.Unlock()
	m.crashTimes = nil
	m.safeMode = false
}

// GetLogs is get_logs: the buffered entries from minID on, of level, in the normalize_logs format.
func (m *Manager) GetLogs(minID *int64, level *string) []*Record {
	return m.logs.Logs(minID, level)
}

// request sends a command; a missing connection gives the fallback Python returns on an exception.
func (m *Manager) request(message string, timeout time.Duration, what string, fallback Reply) Reply {
	reply, err := m.client.SendAndReceive(message, timeout)
	if err != nil {
		m.logger.Error(fmt.Sprintf("Failed to %s (unexpected): %s", what, err))
		return fallback
	}
	if reply == "" {
		return Reply{}
	}
	return someReply(reply)
}

// Ping sends PING.
func (m *Manager) Ping() Reply {
	return m.request("PING\n", DefaultReplyTimeout, "ping PLC runtime", someReply("PING:ERROR\n"))
}

// StartPLC sends START, waiting up to StartReplyTimeout.
func (m *Manager) StartPLC() Reply {
	return m.request("START\n", StartReplyTimeout, "start PLC runtime", someReply("START:ERROR\n"))
}

// StopPLC sends STOP.
func (m *Manager) StopPLC() Reply {
	return m.request("STOP\n", DefaultReplyTimeout, "stop PLC runtime", someReply("STOP:ERROR\n"))
}

// StatusPLC sends STATUS.
func (m *Manager) StatusPLC() Reply {
	return m.request("STATUS\n", DefaultReplyTimeout, "get PLC status", someReply("STATUS:ERROR\n"))
}

// SwitchPLC reads the run/stop mode-switch position (SWITCH:RUN, SWITCH:STOP or SWITCH:UNKNOWN).
func (m *Manager) SwitchPLC() Reply {
	return m.request("SWITCH\n", DefaultReplyTimeout, "get mode switch position", someReply("SWITCH:ERROR\n"))
}

// StatsPLC sends STATS; not valid on any failure.
func (m *Manager) StatsPLC() Reply {
	return m.request("STATS\n", DefaultReplyTimeout, "get PLC stats", Reply{})
}

// Send writes command and returns the reply line, "" when there was none.
func (m *Manager) Send(command string, timeout time.Duration) string {
	reply, err := m.client.SendAndReceive(strings.TrimRight(command, "\n")+"\n", timeout)
	if err != nil {
		return ""
	}
	return reply
}

// SendPluginCommand is send_plugin_command: the plugin's JSON reply, or {"error": ...}.
func (m *Manager) SendPluginCommand(plugin, commandJSON string, timeout time.Duration) any {
	reply, err := m.client.SendAndReceive(fmt.Sprintf("PLUGIN_CMD:%s:%s\n", plugin, commandJSON), timeout)
	if err != nil {
		m.logger.Error(fmt.Sprintf("Failed to send plugin command (unexpected): %s", err))
		return map[string]any{"error": err.Error()}
	}
	return parsePluginReply(reply)
}

func parsePluginReply(reply string) any {
	if reply == "" {
		return map[string]any{"error": "No response from runtime (timeout)"}
	}
	var payload string
	switch {
	case strings.HasPrefix(reply, "PLUGIN_CMD:OK:"):
		payload = reply[len("PLUGIN_CMD:OK:"):]
	case strings.HasPrefix(reply, "PLUGIN_CMD:ERROR:"):
		payload = reply[len("PLUGIN_CMD:ERROR:"):]
	default:
		return map[string]any{"error": "Unexpected response: " + firstRunes(reply, 200)}
	}
	value, err := decodeJSON([]byte(payload))
	if err != nil {
		return map[string]any{"error": "Invalid JSON in response: " + firstRunes(reply, 200)}
	}
	return value
}

// ParseJSON is json.loads: objects become *Record (key order kept), numbers json.Number.
func ParseJSON(text string) (any, error) { return decodeJSON([]byte(text)) }

// ProgramView adapts the manager to callers that read a missing reply as "" (plcapp_management).
type ProgramView struct{ M *Manager }

// StopPLC is stop_plc with None as "".
func (v ProgramView) StopPLC() string { return v.M.StopPLC().Text }

// StatusPLC is status_plc with None as "".
func (v ProgramView) StatusPLC() string { return v.M.StatusPLC().Text }

// ResetCrashTracking is reset_crash_tracking.
func (v ProgramView) ResetCrashTracking() { v.M.ResetCrashTracking() }

// SendPluginCommand is send_plugin_command with its default timeout.
func (v ProgramView) SendPluginCommand(plugin, commandJSON string) any {
	return v.M.SendPluginCommand(plugin, commandJSON, PluginCommandTimeout)
}
