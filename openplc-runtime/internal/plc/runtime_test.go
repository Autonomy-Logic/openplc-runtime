// SPDX-License-Identifier: GPL-3.0-only
// Copyright (c) 2026 Autonomy®

package plc

import (
	"bufio"
	"fmt"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"
)

// exitedProcess is a process that already exited with a code.
type exitedProcess struct {
	code    int
	hasCode bool
}

func (p exitedProcess) PID() int                    { return 1 }
func (p exitedProcess) Alive() bool                 { return false }
func (p exitedProcess) ExitCode() (int, bool)       { return p.code, p.hasCode }
func (p exitedProcess) Signal(syscall.Signal) error { return nil }
func (p exitedProcess) Wait(time.Duration) bool     { return true }
func exited(code int) process                       { return exitedProcess{code: code, hasCode: true} }
func (m *Manager) setProcessForTest(proc process)   { m.mu.Lock(); m.process = proc; m.mu.Unlock() }
func (m *Manager) crashCountForTest() int {
	m.crashMu.Lock()
	defer m.crashMu.Unlock()
	return len(m.crashTimes)
}
func newTestManager(logger *slog.Logger) *Manager {
	return New(Config{RuntimePath: "/bin/false", CommandSocket: "/tmp/x.sock", LogSocket: "/tmp/y.sock", Logger: logger})
}

type spawnCall struct{ safeMode, afterFault bool }

func recordingManager(t *testing.T) (*Manager, *[]spawnCall) {
	t.Helper()
	_, logger := newCapture()
	m := newTestManager(logger)
	calls := &[]spawnCall{}
	m.stopLogs = func() {}
	m.closeSocket = func() {}
	m.spawnProcess = func(safeMode, afterFault bool) { *calls = append(*calls, spawnCall{safeMode, afterFault}) }
	return m, calls
}

func TestExitCodeConstantMatchesRuntime(t *testing.T) {
	header, err := os.ReadFile(repoFile("core", "src", "plc_app", "task_policy.h"))
	if err != nil {
		t.Skipf("runtime sources not available: %v", err)
	}
	if !strings.Contains(string(header), fmt.Sprintf("#define PLC_EXIT_WATCHDOG_FAULT %d", RuntimeExitWatchdogFault)) {
		t.Fatal("RuntimeExitWatchdogFault differs from PLC_EXIT_WATCHDOG_FAULT")
	}
}

func TestWatchdogFaultRestartsInSafeModeOnFirstExit(t *testing.T) {
	m, calls := recordingManager(t)
	m.setProcessForTest(exited(RuntimeExitWatchdogFault))
	m.handleRuntimeExit()
	if !slices.Equal(*calls, []spawnCall{{true, true}}) || !m.SafeMode() || m.crashCountForTest() != 0 {
		t.Fatalf("calls %v safe %v crashes %d", *calls, m.SafeMode(), m.crashCountForTest())
	}
}

func TestOtherExitRestartsNormally(t *testing.T) {
	m, calls := recordingManager(t)
	m.setProcessForTest(exited(1))
	m.handleRuntimeExit()
	if !slices.Equal(*calls, []spawnCall{{false, false}}) || m.SafeMode() {
		t.Fatalf("calls %v safe %v", *calls, m.SafeMode())
	}
}

func TestSafeModeSticksAfterALaterCrash(t *testing.T) {
	m, calls := recordingManager(t)
	m.setProcessForTest(exited(RuntimeExitWatchdogFault))
	m.handleRuntimeExit()
	m.setProcessForTest(exited(-9))
	m.handleRuntimeExit()
	if last := (*calls)[len(*calls)-1]; last != (spawnCall{true, false}) {
		t.Fatalf("last call %v", last)
	}
}

func TestUploadClearsSafeMode(t *testing.T) {
	m, calls := recordingManager(t)
	m.setProcessForTest(exited(RuntimeExitWatchdogFault))
	m.handleRuntimeExit()
	m.ResetCrashTracking()
	m.setProcessForTest(exited(1))
	m.handleRuntimeExit()
	if last := (*calls)[len(*calls)-1]; last != (spawnCall{false, false}) {
		t.Fatalf("last call %v", last)
	}
}

func TestRapidCrashesStillEnterSafeModeWithoutFaultFlag(t *testing.T) {
	m, calls := recordingManager(t)
	for range MaxRapidCrashes {
		m.setProcessForTest(exited(-11))
		m.handleRuntimeExit()
	}
	if last := (*calls)[len(*calls)-1]; last != (spawnCall{true, false}) || !m.SafeMode() {
		t.Fatalf("last call %v safe %v", last, m.SafeMode())
	}
}

func TestCrashesOutsideTheWindowAreForgotten(t *testing.T) {
	m, calls := recordingManager(t)
	clock := time.Unix(1000, 0)
	m.now = func() time.Time { return clock }
	for range MaxRapidCrashes {
		m.setProcessForTest(exited(1))
		m.handleRuntimeExit()
		clock = clock.Add(RapidCrashWindow)
	}
	if m.SafeMode() || (*calls)[len(*calls)-1] != (spawnCall{false, false}) {
		t.Fatalf("crashes %v apart must not enter safe mode", RapidCrashWindow)
	}
}

func TestExitOfAnAdoptedProcessIsReportedWithoutCode(t *testing.T) {
	c, logger := newCapture()
	m := newTestManager(logger)
	m.stopLogs, m.closeSocket = func() {}, func() {}
	m.spawnProcess = func(bool, bool) {}
	m.setProcessForTest(exitedProcess{})
	m.handleRuntimeExit()
	if !c.contains(slog.LevelWarn, "PLC runtime process died unexpectedly (exit code None)") {
		t.Fatalf("warnings: %v", c.messages(slog.LevelWarn))
	}
}

func TestStartRuntimeProcessPassesFaultFlag(t *testing.T) {
	m := New(Config{RuntimePath: "/opt/plc_main", CommandSocket: "/tmp/x.sock", LogSocket: "/tmp/y.sock"})
	if got := m.command(true, true).Args; !slices.Equal(got, []string{"/opt/plc_main", "--safe-mode", "--fault"}) {
		t.Fatalf("args %v", got)
	}
	if got := m.command(true, false).Args; !slices.Equal(got, []string{"/opt/plc_main", "--safe-mode"}) {
		t.Fatalf("args %v", got)
	}
	m.cfg.PrintDebug = true
	if got := m.command(false, false).Args; !slices.Equal(got, []string{"/opt/plc_main", "--print-debug"}) {
		t.Fatalf("args %v", got)
	}
}

// listenLater opens a one-shot unix server at path after delay.
func listenLater(t *testing.T, path string, delay time.Duration) {
	t.Helper()
	go func() {
		time.Sleep(delay)
		listener, err := net.Listen("unix", path)
		if err != nil {
			return
		}
		conn, err := listener.Accept()
		if err == nil {
			time.Sleep(500 * time.Millisecond)
			_ = conn.Close()
		}
		_ = listener.Close()
	}()
}

func socketManager(t *testing.T, dir string) (*Manager, *captured) {
	c, logger := newCapture()
	m := New(Config{RuntimePath: "/bin/true", CommandSocket: filepath.Join(dir, "plc.sock"), LogSocket: filepath.Join(dir, "log.sock"), Logger: logger})
	return m, c
}

func errorsAbout(c *captured, dir string) []string {
	var out []string
	for _, message := range c.messages(slog.LevelError) {
		if strings.Contains(message, dir) {
			out = append(out, message)
		}
	}
	return out
}

func TestConnectsOnceTheSocketAppearsWithoutErrors(t *testing.T) {
	dir := shortDir(t)
	m, c := socketManager(t, dir)
	m.alive = func() bool { return true }
	listenLater(t, m.cfg.CommandSocket, 600*time.Millisecond)
	m.connectWhenReady()
	defer m.client.Close()
	if !m.client.IsConnected() || len(errorsAbout(c, dir)) != 0 {
		t.Fatalf("connected %v errors %v", m.client.IsConnected(), errorsAbout(c, dir))
	}
}

func TestReportsOnceWhenTheRuntimeNeverListens(t *testing.T) {
	dir := shortDir(t)
	m, c := socketManager(t, dir)
	m.alive = func() bool { return true }
	saved := RuntimeSocketWait
	RuntimeSocketWait = 500 * time.Millisecond
	defer func() { RuntimeSocketWait = saved }()
	m.connectWhenReady()
	failures := errorsAbout(c, dir)
	if m.client.IsConnected() || len(failures) != 1 || !strings.Contains(failures[0], "Failed to connect to runtime socket") {
		t.Fatalf("connected %v failures %v", m.client.IsConnected(), failures)
	}
}

func TestStopsWaitingWhenTheRuntimeExits(t *testing.T) {
	dir := shortDir(t)
	m, _ := socketManager(t, dir)
	m.alive = func() bool { return false }
	started := time.Now()
	m.connectWhenReady()
	if time.Since(started) >= time.Second {
		t.Fatal("must stop waiting once the runtime exited")
	}
}

// answeringServer replies to each line after delay and records the lines.
func answeringServer(t *testing.T, path string, delay time.Duration, reply func(string) string) *[]string {
	t.Helper()
	listener, err := net.Listen("unix", path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = listener.Close() })
	received := &[]string{}
	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			go func() {
				defer conn.Close()
				scanner := bufio.NewScanner(conn)
				for scanner.Scan() {
					*received = append(*received, scanner.Text())
					time.Sleep(delay)
					_, _ = fmt.Fprint(conn, reply(scanner.Text()))
				}
			}()
		}
	}()
	return received
}

func TestStartWaitsLongerThanTheDefaultForTheReply(t *testing.T) {
	dir := shortDir(t)
	m, _ := socketManager(t, dir)
	received := answeringServer(t, m.cfg.CommandSocket, time.Second, func(string) string { return "START:ERROR_SWITCH_UNKNOWN\n" })
	if err := m.client.Connect(); err != nil {
		t.Fatal(err)
	}
	defer m.client.Close()
	if reply := m.StartPLC(); reply != someReply("START:ERROR_SWITCH_UNKNOWN") {
		t.Fatalf("reply %+v", reply)
	}
	if !slices.Equal(*received, []string{"START"}) {
		t.Fatalf("received %v", *received)
	}
}

func TestStatusKeepsTheDefaultReplyTimeout(t *testing.T) {
	dir := shortDir(t)
	m, _ := socketManager(t, dir)
	answeringServer(t, m.cfg.CommandSocket, 800*time.Millisecond, func(string) string { return "STATUS:STOPPED\n" })
	if err := m.client.Connect(); err != nil {
		t.Fatal(err)
	}
	defer m.client.Close()
	if reply := m.StatusPLC(); reply.Valid {
		t.Fatalf("a reply after %v must time out, got %+v", DefaultReplyTimeout, reply)
	}
}

func TestCommandsWithoutConnectionReturnTheErrorReplies(t *testing.T) {
	c, logger := newCapture()
	m := newTestManager(logger)
	cases := map[string]Reply{
		"ping": m.Ping(), "start": m.StartPLC(), "stop": m.StopPLC(), "status": m.StatusPLC(), "switch": m.SwitchPLC(), "stats": m.StatsPLC(),
	}
	want := map[string]Reply{
		"ping": someReply("PING:ERROR\n"), "start": someReply("START:ERROR\n"), "stop": someReply("STOP:ERROR\n"),
		"status": someReply("STATUS:ERROR\n"), "switch": someReply("SWITCH:ERROR\n"), "stats": {},
	}
	for name, got := range cases {
		if got != want[name] {
			t.Errorf("%s: %+v, want %+v", name, got, want[name])
		}
	}
	if !c.contains(slog.LevelError, "Failed to get PLC status (unexpected): Socket not connected") {
		t.Fatalf("errors %v", c.messages(slog.LevelError))
	}
	if got := m.SendPluginCommand("p", "{}", time.Second); fmt.Sprint(got) != "map[error:Socket not connected]" {
		t.Fatalf("plugin command %v", got)
	}
}

func TestPluginRepliesAreParsed(t *testing.T) {
	cases := map[string]string{
		"":                               "map[error:No response from runtime (timeout)]",
		`PLUGIN_CMD:OK:{"a": 1}`:         `{'a': 1}`,
		`PLUGIN_CMD:ERROR:{"error":"x"}`: `{'error': 'x'}`,
		"PLUGIN_CMD:OK:nope":             "map[error:Invalid JSON in response: PLUGIN_CMD:OK:nope]",
		TooLongReply:                     "map[error:Unexpected response: COMMAND:ERROR_TOO_LONG]",
	}
	for reply, want := range cases {
		got := parsePluginReply(reply)
		text := fmt.Sprint(got)
		if record, ok := got.(*Record); ok {
			text = pyRepr(record)
		}
		if text != want {
			t.Errorf("%q: %s, want %s", reply, text, want)
		}
	}
}

func TestSupervisesARealProcessAndRestartsInSafeModeAfterAWatchdogFault(t *testing.T) {
	dir := shortDir(t)
	argsFile := filepath.Join(dir, "args")
	command, logSocket := filepath.Join(dir, "plc.sock"), filepath.Join(dir, "log.sock")
	t.Setenv("PLC_FAKE_SOCKET", command)
	t.Setenv("PLC_FAKE_ARGS", argsFile)
	t.Setenv("PLC_FAKE_LOG", logSocket)
	t.Setenv("PLC_FAKE_EXIT", fmt.Sprint(RuntimeExitWatchdogFault))
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	logs := NewLogBuffer(false, nil)
	m := New(Config{RuntimePath: executable, CommandSocket: command, LogSocket: logSocket, Logs: logs})
	m.findRunning = func(string) process { return nil }
	m.Start()
	defer m.Stop()
	if !waitFor(t, 10*time.Second, func() bool { return len(readLines(t, argsFile)) >= 2 && m.client.IsConnected() }) {
		t.Fatalf("args %v connected %v", readLines(t, argsFile), m.client.IsConnected())
	}
	if lines := readLines(t, argsFile); lines[0] != "" || lines[1] != "--safe-mode --fault" {
		t.Fatalf("launches %q", lines)
	}
	if !m.SafeMode() {
		t.Fatal("a watchdog fault must enter safe mode")
	}
	if reply := m.Ping(); reply != someReply("PING:OK") {
		t.Fatalf("ping %+v", reply)
	}
	if !waitFor(t, 5*time.Second, func() bool { return len(m.GetLogs(nil, ptr("WARNING"))) >= 2 }) {
		t.Fatalf("logs %v", m.GetLogs(nil, nil))
	}
	found := false
	for _, entry := range m.GetLogs(nil, nil) {
		message, _ := entry.Get("message")
		found = found || strings.Contains(pyStr(message), "unrecoverable watchdog fault (code 42)")
	}
	if !found {
		t.Fatal("the watchdog fault must be logged into the runtime logs")
	}
}

func ptr[T any](v T) *T { return &v }
