// SPDX-License-Identifier: GPL-3.0-only
// Copyright (c) 2026 Autonomy®

package plc

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

func TestLegacyConfigDetectedOnlyWithMasters(t *testing.T) {
	dir := t.TempDir()
	if LegacyEthercatConfigInUse(dir) {
		t.Fatal("no file")
	}
	legacy := filepath.Join(dir, "ethercat.json")
	for _, text := range []string{"", "[]", `[{"name": "m", "protocol": "modbus"}]`, "{"} {
		if err := os.WriteFile(legacy, []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
		if LegacyEthercatConfigInUse(dir) {
			t.Fatalf("%q must not count", text)
		}
	}
	if err := os.WriteFile(legacy, []byte(`[{"name": "m", "protocol": "ethercat", "config": {}}]`), 0o600); err != nil {
		t.Fatal(err)
	}
	if !LegacyEthercatConfigInUse(dir) {
		t.Fatal("masters must count")
	}
}

// fakeEtherDog records each command and echoes it back.
type fakeEtherDog struct {
	listener net.Listener
	mu       sync.Mutex
	received []string
	hello    map[string]any
}

func newFakeEtherDog(t *testing.T, path string, hello map[string]any) *fakeEtherDog {
	t.Helper()
	listener, err := net.Listen("unix", path)
	if err != nil {
		t.Fatal(err)
	}
	f := &fakeEtherDog{listener: listener, hello: hello}
	t.Cleanup(f.close)
	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			go f.serve(conn)
		}
	}()
	return f
}

func (f *fakeEtherDog) serve(conn net.Conn) {
	defer conn.Close()
	scanner := bufio.NewScanner(conn)
	for scanner.Scan() {
		var request map[string]any
		if err := json.Unmarshal(scanner.Bytes(), &request); err != nil {
			return
		}
		command, _ := request["command"].(string)
		f.mu.Lock()
		f.received = append(f.received, command)
		reply := map[string]any{"status": "success", "echo": command}
		if command == "hello" && f.hello != nil {
			reply = f.hello
		}
		f.mu.Unlock()
		raw, _ := json.Marshal(reply)
		if _, err := conn.Write(append(raw, '\n')); err != nil {
			return
		}
	}
}

func (f *fakeEtherDog) setHello(hello map[string]any) {
	f.mu.Lock()
	f.hello = hello
	f.mu.Unlock()
}

func (f *fakeEtherDog) commands() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.received...)
}

func (f *fakeEtherDog) close() { _ = f.listener.Close() }

func installedManager(t *testing.T, runDir string) *EtherDog {
	t.Helper()
	binary := filepath.Join(runDir, "etherdog-bin")
	if err := os.WriteFile(binary, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	_, logger := newCapture()
	return NewEtherDog(EtherDogConfig{Binary: binary, RunDir: runDir, Busconfig: filepath.Join(runDir, "bus.json"), Logger: logger})
}

func TestCommandSaysHelloAndReturnsReply(t *testing.T) {
	dir := shortDir(t)
	server := newFakeEtherDog(t, filepath.Join(dir, "etherdog.socket"), nil)
	reply, err := installedManager(t, dir).Command(map[string]any{"command": "status"}, 10*time.Second)
	if err != nil || fmt.Sprint(reply) != "map[echo:status status:success]" {
		t.Fatalf("reply %v %v", reply, err)
	}
	if got := server.commands(); !slices.Equal(got, []string{"hello", "status"}) {
		t.Fatalf("received %v", got)
	}
}

func TestSessionFileNamesEndpointTransportAndBusconfig(t *testing.T) {
	dir := shortDir(t)
	e := installedManager(t, dir)
	if err := e.writeSession(); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(e.SessionFile())
	if err != nil {
		t.Fatal(err)
	}
	want := fmt.Sprintf(`{"control": "unix:%s", "data": "unix", "busconfig": "%s"}`+"\n", filepath.Join(dir, "etherdog.socket"), realPath(filepath.Join(dir, "bus.json")))
	if string(raw) != want {
		t.Fatalf("session %q, want %q", raw, want)
	}
	info, err := os.Stat(e.SessionFile())
	if err != nil || info.Mode().Perm()&0o077 != 0 {
		t.Fatalf("session mode %v %v", info.Mode(), err)
	}
}

func TestSessionFileIsNotWrittenThroughASymlink(t *testing.T) {
	dir := shortDir(t)
	e := installedManager(t, dir)
	target := filepath.Join(dir, "elsewhere")
	if err := os.WriteFile(target, []byte("keep"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, e.SessionFile()); err != nil {
		t.Fatal(err)
	}
	if err := e.writeSession(); err == nil {
		t.Fatal("writing through a symlink must fail")
	}
	if raw, _ := os.ReadFile(target); string(raw) != "keep" {
		t.Fatalf("target changed to %q", raw)
	}
}

func sleeper(t *testing.T) *childProcess {
	t.Helper()
	child, err := startChild(exec.Command("sleep", "30"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = child.Signal(syscall.SIGKILL); child.Wait(-1) })
	return child
}

func TestUploadStopsTheBusAndOnlyStagesTheConfig(t *testing.T) {
	dir := shortDir(t)
	server := newFakeEtherDog(t, filepath.Join(dir, "etherdog.socket"), nil)
	e := installedManager(t, dir)
	e.running.Store(true)
	e.setProcess(sleeper(t), nil)
	source := filepath.Join(dir, "upload.json")
	if err := os.WriteFile(source, []byte("[]"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := e.ApplyBusconfig(source); err != nil {
		t.Fatal(err)
	}
	if raw, _ := os.ReadFile(filepath.Join(dir, "bus.json")); string(raw) != "[]" {
		t.Fatalf("busconfig %q", raw)
	}
	if got := server.commands(); !slices.Equal(got, []string{"hello", "stop"}) {
		t.Fatalf("received %v", got)
	}
	if err := e.ApplyBusconfig(""); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(dir, "bus.json")); !os.IsNotExist(err) {
		t.Fatal("None must remove the staged configuration")
	}
}

func TestLeftoverEtherDogIsKilled(t *testing.T) {
	dir := shortDir(t)
	binary := filepath.Join(dir, "etherdog-bin")
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(self)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(binary, raw, 0o755); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(binary)
	cmd.Env = append(os.Environ(), "PLC_FAKE_SOCKET="+filepath.Join(dir, "x.sock"))
	leftover, err := startChild(cmd)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = leftover.Signal(syscall.SIGKILL) }()
	if !waitFor(t, 5*time.Second, func() bool { return len(processesRunning(binary)) > 0 }) || !leftover.Alive() {
		t.Skipf("the copied sleep does not run under another name (multi-call binary): alive=%v", leftover.Alive())
	}
	if got := processesRunning(binary); !slices.Equal(got, []int{leftover.PID()}) {
		t.Fatalf("found %v, want %d", got, leftover.PID())
	}
	e := NewEtherDog(EtherDogConfig{Binary: binary, RunDir: dir, Logger: slog.New(&captured{})})
	e.stopLeftovers()
	if !leftover.Wait(5*time.Second) || leftover.code == 0 {
		t.Fatalf("leftover still running or exited 0 (%d)", leftover.code)
	}
}

// fakeBinary writes a script that counts its launches in <dir>/launches, then runs body.
func fakeBinary(t *testing.T, dir, body string) (*EtherDog, *captured) {
	t.Helper()
	binary := filepath.Join(dir, "etherdog-bin")
	script := fmt.Sprintf("#!/bin/sh\necho x >> \"%s/launches\"\n%s\n", dir, body)
	if err := os.WriteFile(binary, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	c, logger := newCapture()
	return NewEtherDog(EtherDogConfig{Binary: binary, RunDir: dir, Logger: logger}), c
}

func launches(dir string) int {
	raw, err := os.ReadFile(filepath.Join(dir, "launches"))
	if err != nil {
		return 0
	}
	return len(strings.Split(strings.TrimSpace(string(raw)), "\n"))
}

func shorten(t *testing.T, target *time.Duration, value time.Duration) {
	saved := *target
	*target = value
	t.Cleanup(func() { *target = saved })
}

func setWindows(t *testing.T, value bool) {
	saved := isWindows
	isWindows = value
	t.Cleanup(func() { isWindows = saved })
}

func killProcess(e *EtherDog) {
	e.running.Store(false)
	e.mu.Lock()
	proc := e.process
	e.mu.Unlock()
	if proc != nil {
		_ = proc.Signal(syscall.SIGKILL)
	}
}

func disabled(e *EtherDog) func() bool {
	return func() bool { _, ok := e.DisabledReason(); return ok }
}

func sessionOf(t *testing.T, e *EtherDog) map[string]string {
	t.Helper()
	var session map[string]string
	raw, err := os.ReadFile(e.SessionFile())
	if err == nil {
		err = json.Unmarshal(raw, &session)
	}
	if err != nil {
		t.Fatal(err)
	}
	return session
}

func TestStartupErrorsOnStderrAreLoggedAsErrors(t *testing.T) {
	shorten(t, &ReadyTimeout, 300*time.Millisecond)
	dir := shortDir(t)
	e, c := fakeBinary(t, dir, "echo '[2026-01-01 00:00:00] [ERROR] [BUS] bad config'; sleep 30")
	defer killProcess(e)
	e.spawn()
	if !waitFor(t, 5*time.Second, func() bool { return slices.Contains(c.messages(slog.LevelError), "[BUS] bad config") }) {
		t.Fatalf("errors %v", c.messages(slog.LevelError))
	}
}

func TestStopReapsAProcessItHadToKill(t *testing.T) {
	shorten(t, &etherDogStopWait, 200*time.Millisecond)
	dir := shortDir(t)
	e, _ := fakeBinary(t, dir, "trap '' TERM INT; sleep 30")
	child, err := startChild(exec.Command(e.binary))
	if err != nil {
		t.Fatal(err)
	}
	e.setProcess(child, nil)
	e.running.Store(true)
	e.Stop()
	if _, ok := child.ExitCode(); !ok {
		t.Fatal("stop must reap the killed process")
	}
}

func TestMissingBinaryDisablesWithoutRaising(t *testing.T) {
	dir := shortDir(t)
	_, logger := newCapture()
	e := NewEtherDog(EtherDogConfig{Binary: filepath.Join(dir, "secret", "etherdog"), RunDir: dir, Logger: logger})
	e.Start()
	reason, ok := e.DisabledReason()
	if !ok || !strings.Contains(reason, "not installed") || !strings.Contains(reason, "secret") {
		t.Fatalf("reason %q", reason)
	}
	if !strings.Contains(sessionOf(t, e)["disabled"], "not installed") {
		t.Fatal("the session file must say why")
	}
	if got := e.PluginStyleCommand(context.Background(), map[string]any{"command": "status"}, time.Second)["error"]; got != PublicMessages[KindNotInstalled] {
		t.Fatalf("error %v", got)
	}
}

func TestMissingNpcapDisablesAfterOneExit(t *testing.T) {
	setWindows(t, true)
	dir := shortDir(t)
	e, _ := fakeBinary(t, dir, "echo 'etherdog.exe: error while loading shared libraries: wpcap.dll: cannot open shared object file' >&2; exit 127")
	e.Start()
	if !waitFor(t, 5*time.Second, disabled(e)) {
		t.Fatal("must disable")
	}
	if reason, _ := e.DisabledReason(); reason != NpcapReason || sessionOf(t, e)["disabled"] != NpcapReason {
		t.Fatalf("reason %q", reason)
	}
	time.Sleep(500 * time.Millisecond)
	if n := launches(dir); n != 1 {
		t.Fatalf("launches %d", n)
	}
	if got := e.PluginStyleCommand(context.Background(), map[string]any{"command": "status"}, time.Second)["error"]; got != NpcapReason {
		t.Fatalf("error %v", got)
	}
}

func TestMissingLibraryOnLinuxIsFatal(t *testing.T) {
	setWindows(t, false)
	dir := shortDir(t)
	e, _ := fakeBinary(t, dir, "echo 'libfoo.so: cannot open shared object file' >&2; exit 127")
	e.Start()
	if !waitFor(t, 5*time.Second, disabled(e)) {
		t.Fatal("must disable")
	}
	if reason, _ := e.DisabledReason(); !strings.Contains(reason, "libfoo.so") || launches(dir) != 1 {
		t.Fatalf("reason %q launches %d", reason, launches(dir))
	}
}

func TestRapidExitsDisableAfterLimit(t *testing.T) {
	dir := shortDir(t)
	e, _ := fakeBinary(t, dir, "exit 1")
	e.Start()
	if !waitFor(t, 10*time.Second, disabled(e)) {
		t.Fatal("must disable")
	}
	if reason, _ := e.DisabledReason(); !strings.Contains(reason, fmt.Sprintf("%d times", MaxRapidExits)) || launches(dir) != MaxRapidExits {
		t.Fatalf("reason %q launches %d", reason, launches(dir))
	}
}

func TestRestartIsImmediate(t *testing.T) {
	shorten(t, &ReadyTimeout, 200*time.Millisecond)
	dir := shortDir(t)
	e, _ := fakeBinary(t, dir, fmt.Sprintf("[ \"$(wc -l < \"%s/launches\")\" -gt 1 ] && exec sleep 30\nexit 1", dir))
	started := time.Now()
	e.Start()
	defer killProcess(e)
	if !waitFor(t, 3*time.Second, func() bool { return launches(dir) == 2 }) || time.Since(started) >= 2*time.Second {
		t.Fatalf("launches %d after %v", launches(dir), time.Since(started))
	}
	if _, ok := e.DisabledReason(); ok {
		t.Fatal("one exit must not disable")
	}
}

func TestNewProgramRetriesDisabledEtherDog(t *testing.T) {
	dir := shortDir(t)
	e, _ := fakeBinary(t, dir, "exit 1")
	e.Start()
	if !waitFor(t, 10*time.Second, disabled(e)) {
		t.Fatal("must disable")
	}
	if err := e.ApplyBusconfig(""); err != nil {
		t.Fatal(err)
	}
	if !waitFor(t, 10*time.Second, func() bool { return launches(dir) > MaxRapidExits }) {
		t.Fatal("must retry")
	}
	if !waitFor(t, 10*time.Second, disabled(e)) {
		t.Fatal("must disable again")
	}
}

func TestCleanExitIsNotRestarted(t *testing.T) {
	dir := shortDir(t)
	e, _ := fakeBinary(t, dir, "exit 0")
	e.Start()
	if !waitFor(t, 5*time.Second, func() bool { return !e.Running() }) {
		t.Fatal("must stop supervising")
	}
	time.Sleep(500 * time.Millisecond)
	if _, ok := e.DisabledReason(); ok || launches(dir) != 1 {
		t.Fatalf("launches %d", launches(dir))
	}
}

func TestUnstartableBinaryErrorHidesTheOSError(t *testing.T) {
	dir := shortDir(t)
	binary := filepath.Join(dir, "etherdog-bin")
	if err := os.WriteFile(binary, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	_, logger := newCapture()
	e := NewEtherDog(EtherDogConfig{Binary: binary, RunDir: dir, Logger: logger})
	e.Start()
	if !waitFor(t, 5*time.Second, disabled(e)) {
		t.Fatal("must disable")
	}
	got, _ := e.PluginStyleCommand(context.Background(), map[string]any{"command": "status"}, time.Second)["error"].(string)
	if got != "EtherDOG cannot be started" || strings.Contains(got, dir) {
		t.Fatalf("error %q", got)
	}
}

func TestUnreachableErrorHidesTheSocketError(t *testing.T) {
	e := installedManager(t, shortDir(t))
	if got := e.PluginStyleCommand(context.Background(), map[string]any{"command": "status"}, time.Second)["error"]; got != "EtherDOG is not reachable" {
		t.Fatalf("error %v", got)
	}
}

func TestUnknownFailureGetsTheDefaultMessage(t *testing.T) {
	if got := (&EtherDogUnavailable{Detail: "anything internal"}).PublicMessage(); got != DefaultPublicMessage {
		t.Fatal(got)
	}
}

func TestSecondStartDoesNotStartASecondSupervisor(t *testing.T) {
	shorten(t, &ReadyTimeout, 200*time.Millisecond)
	dir := shortDir(t)
	e, _ := fakeBinary(t, dir, "exec sleep 30")
	e.Start()
	defer killProcess(e)
	if !waitFor(t, 5*time.Second, func() bool { return launches(dir) == 1 }) {
		t.Fatal("must launch")
	}
	e.mu.Lock()
	first := e.monitorDone
	e.mu.Unlock()
	e.Start()
	e.mu.Lock()
	second := e.monitorDone
	e.mu.Unlock()
	time.Sleep(500 * time.Millisecond)
	if first != second || launches(dir) != 1 {
		t.Fatalf("launches %d", launches(dir))
	}
}

func TestCommandCapturesHelloFeaturesAndVersion(t *testing.T) {
	dir := shortDir(t)
	features := []any{"ethercat.dynamic_alloc", "ethercat.sdo_byte_string", "ethercat.sdo_complete_access", "ethercat.scan_modules"}
	newFakeEtherDog(t, filepath.Join(dir, "etherdog.socket"), map[string]any{
		"status": "success", "name": "EtherDOG", "version": "0.5.0", "protocol": 1, "features": features,
	})
	e := installedManager(t, dir)
	if f, v := e.LastHello(); f != nil || v != nil {
		t.Fatal("nothing before the first hello")
	}
	if _, err := e.Command(map[string]any{"command": "status"}, time.Second); err != nil {
		t.Fatal(err)
	}
	f, v := e.LastHello()
	if len(f) != 4 || f[3] != "ethercat.scan_modules" || v == nil || *v != "0.5.0" {
		t.Fatalf("features %v version %v", f, v)
	}
}

func TestEachHelloReplacesTheCachedFeatures(t *testing.T) {
	dir := shortDir(t)
	server := newFakeEtherDog(t, filepath.Join(dir, "etherdog.socket"), map[string]any{
		"status": "success", "version": "1.0.0", "features": []any{"ethercat.dynamic_alloc"},
	})
	e := installedManager(t, dir)
	if _, err := e.Command(map[string]any{"command": "status"}, time.Second); err != nil {
		t.Fatal(err)
	}
	if f, v := e.LastHello(); !slices.Equal(f, []string{"ethercat.dynamic_alloc"}) || *v != "1.0.0" {
		t.Fatalf("features %v", f)
	}
	server.setHello(map[string]any{"status": "success"})
	if _, err := e.Command(map[string]any{"command": "status"}, time.Second); err != nil {
		t.Fatal(err)
	}
	if f, v := e.LastHello(); f != nil || v != nil {
		t.Fatalf("an older hello must clear the cache: %v %v", f, v)
	}
}

func TestStopAndDisableClearTheCachedHello(t *testing.T) {
	dir := shortDir(t)
	newFakeEtherDog(t, filepath.Join(dir, "etherdog.socket"), map[string]any{"status": "success", "version": "1.0.0", "features": []any{"x"}})
	e := installedManager(t, dir)
	if _, err := e.Command(map[string]any{"command": "status"}, time.Second); err != nil {
		t.Fatal(err)
	}
	e.Stop()
	if f, v := e.LastHello(); f != nil || v != nil {
		t.Fatal("stop must clear the hello")
	}
	if _, err := e.Command(map[string]any{"command": "status"}, time.Second); err != nil {
		t.Fatal(err)
	}
	if _, v := e.LastHello(); v == nil || *v != "1.0.0" {
		t.Fatal("hello must be captured again")
	}
	e.disable("test", "")
	if f, v := e.LastHello(); f != nil || v != nil {
		t.Fatal("disable must clear the hello")
	}
}

func TestStopDuringLeftoverCleanupSpawnsNothing(t *testing.T) {
	dir := shortDir(t)
	e, _ := fakeBinary(t, dir, "exec sleep 30")
	started, release := make(chan struct{}), make(chan struct{})
	e.killLeftovers = func() {
		close(started)
		select {
		case <-release:
		case <-time.After(5 * time.Second):
		}
	}
	e.Start()
	<-started
	stopped := make(chan struct{})
	go func() { e.Stop(); close(stopped) }()
	time.Sleep(200 * time.Millisecond)
	close(release)
	select {
	case <-stopped:
	case <-time.After(10 * time.Second):
		t.Fatal("stop must return")
	}
	time.Sleep(500 * time.Millisecond)
	e.mu.Lock()
	proc := e.process
	e.mu.Unlock()
	if launches(dir) != 0 || proc != nil {
		t.Fatalf("launches %d", launches(dir))
	}
}

func TestFatalExitReasons(t *testing.T) {
	setWindows(t, false)
	if reason, ok := fatalExitReason(2, nil); !ok || reason != "EtherDOG rejected its command line (exit code 2)" {
		t.Fatal(reason)
	}
	if reason, ok := fatalExitReason(127, nil); !ok || reason != "EtherDOG cannot load a required library (exit code 127)" || fatalExitKind(reason) != KindMissingLibrary {
		t.Fatal(reason)
	}
	if _, ok := fatalExitReason(1, []string{"boom"}); ok {
		t.Fatal("a plain failure may be retried")
	}
}
