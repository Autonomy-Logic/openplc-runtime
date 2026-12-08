// SPDX-License-Identifier: GPL-3.0-only
// Copyright (c) 2026 Autonomy®

package plc

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
	"unicode"
	"unicode/utf8"
)

// EtherDOG defaults of etherdog_manager.py.
const (
	DefaultEtherDogBinary = "./build/etherdog"
	DefaultRunDir         = "/run/runtime"
	BusconfigName         = "ethercat_busconfig.json"
	MaxRapidExits         = 3
	RapidExitWindow       = 30 * time.Second
	OutputTailLines       = 20
	usageErrorExit        = 2
	maxEtherDogReply      = 16 << 20
)

// DefaultBusconfigPath is ./build/plugins/ethercat_busconfig.json.
var DefaultBusconfigPath = filepath.Join("./build/plugins", BusconfigName)

// Timeouts of the supervisor; variables so tests can shorten them.
var (
	ReadyTimeout        = 10 * time.Second
	LeftoverKillTimeout = 5 * time.Second
	etherDogStopWait    = 10 * time.Second
	etherDogKillWait    = 5 * time.Second
)

// isWindows is IS_WINDOWS: true on every platform but Linux, as in Python.
var isWindows = runtime.GOOS != "linux"

var missingLibraryExits = []int{127, 0xC0000135}

var npcapMarkers = []string{"wpcap", "packet.dll", "npcap"}

// NpcapReason is shown as is when Npcap is missing.
const NpcapReason = "Npcap is not installed; EtherCAT requires Npcap (https://npcap.com) to access the " +
	"network interface. Install it and restart the runtime"

// EtherDogErrorKind says why EtherDOG is unavailable, as told to API clients.
type EtherDogErrorKind string

// Kinds of EtherDogErrorKind; the empty kind is Python's None.
const (
	KindNotInstalled   EtherDogErrorKind = "not_installed"
	KindCannotStart    EtherDogErrorKind = "cannot_start"
	KindNpcapMissing   EtherDogErrorKind = "npcap_missing"
	KindMissingLibrary EtherDogErrorKind = "missing_library"
	KindRepeatedExits  EtherDogErrorKind = "repeated_exits"
	KindUnreachable    EtherDogErrorKind = "unreachable"
)

// PublicMessages is what a client sees for each kind.
var PublicMessages = map[EtherDogErrorKind]string{
	KindNotInstalled:   "EtherDOG is not installed",
	KindCannotStart:    "EtherDOG cannot be started",
	KindNpcapMissing:   NpcapReason,
	KindMissingLibrary: "EtherDOG cannot load a required library",
	KindRepeatedExits:  "EtherDOG stopped after exiting repeatedly",
	KindUnreachable:    "EtherDOG is not reachable",
}

// DefaultPublicMessage covers a failure of no known kind.
const DefaultPublicMessage = "The EtherCAT master is unavailable"

// EtherDogUnavailable is raised when EtherDOG is not installed, not running or refused the request.
type EtherDogUnavailable struct {
	Detail string
	Kind   EtherDogErrorKind
}

func (e *EtherDogUnavailable) Error() string { return e.Detail }

// PublicMessage is the text a client may see; Detail stays in the server log.
func (e *EtherDogUnavailable) PublicMessage() string {
	if message, ok := PublicMessages[e.Kind]; ok {
		return message
	}
	return DefaultPublicMessage
}

// EtherDogConfig holds the paths of EtherDogPaths and the log socket.
type EtherDogConfig struct {
	Binary    string // DefaultEtherDogBinary
	RunDir    string // DefaultRunDir
	Busconfig string // DefaultBusconfigPath
	LogSocket string // unix:<RunDir>/log_runtime.socket
	Logger    *slog.Logger
}

// Hello is what the latest EtherDOG hello told; a field it did not send is not Has*.
type Hello struct {
	Features    []string
	HasFeatures bool
	Version     string
	HasVersion  bool
}

// EtherDog is EtherDogManager: it starts, supervises and commands one EtherDOG process.
type EtherDog struct {
	binary    string
	runDir    string
	busconfig string
	logSocket string
	logger    *slog.Logger

	mu             sync.Mutex
	process        *childProcess
	pumpDone       chan struct{}
	output         []string
	exitTimes      []time.Time
	disabledReason *string
	disabledKind   EtherDogErrorKind
	monitorDone    chan struct{}

	ready     atomic.Bool
	running   atomic.Bool
	stopping  atomic.Bool
	busLock   sync.Mutex
	lifecycle sync.Mutex

	helloMu sync.Mutex
	hello   Hello

	killLeftovers func()
}

// NewEtherDog fills the defaults of EtherDogManager.__init__.
func NewEtherDog(cfg EtherDogConfig) *EtherDog {
	if cfg.Binary == "" {
		cfg.Binary = DefaultEtherDogBinary
	}
	if cfg.RunDir == "" {
		cfg.RunDir = DefaultRunDir
	}
	if cfg.Busconfig == "" {
		cfg.Busconfig = DefaultBusconfigPath
	}
	if cfg.LogSocket == "" {
		cfg.LogSocket = "unix:" + filepath.Join(cfg.RunDir, "log_runtime.socket")
	}
	if cfg.Logger == nil {
		cfg.Logger = slog.Default()
	}
	e := &EtherDog{binary: cfg.Binary, runDir: cfg.RunDir, busconfig: cfg.Busconfig, logSocket: cfg.LogSocket, logger: cfg.Logger}
	e.killLeftovers = e.stopLeftovers
	return e
}

// Control is the control endpoint, unix:<run dir>/etherdog.socket.
func (e *EtherDog) Control() string { return "unix:" + filepath.Join(e.runDir, "etherdog.socket") }

// StateDir is <run dir>/etherdog.
func (e *EtherDog) StateDir() string { return filepath.Join(e.runDir, "etherdog") }

// SessionFile is <run dir>/etherdog.json, read by plc_main's EtherCAT plugin.
func (e *EtherDog) SessionFile() string { return filepath.Join(e.runDir, "etherdog.json") }

// BusconfigPath is where the bus configuration is staged.
func (e *EtherDog) BusconfigPath() string { return e.busconfig }

func isFile(path string) bool {
	info, err := os.Stat(path)
	return err == nil && info.Mode().IsRegular()
}

// Installed tells whether the binary (or binary.exe) exists.
func (e *EtherDog) Installed() bool { return isFile(e.binary) || isFile(e.binary+".exe") }

// DisabledReason is why EtherDOG is not running; false while it is supervised.
func (e *EtherDog) DisabledReason() (string, bool) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.disabledReason == nil {
		return "", false
	}
	return *e.disabledReason, true
}

// Running tells whether the supervisor keeps EtherDOG up.
func (e *EtherDog) Running() bool { return e.running.Load() }

// Start starts EtherDOG when installed and keeps it running; a no-op while supervised. Never fails.
func (e *EtherDog) Start() {
	e.lifecycle.Lock()
	defer e.lifecycle.Unlock()
	e.mu.Lock()
	monitor := e.monitorDone
	e.mu.Unlock()
	if monitor != nil && !closed(monitor) {
		if e.running.Load() {
			return
		}
		select {
		case <-monitor:
		case <-time.After(LeftoverKillTimeout):
			return
		}
	}
	if !e.Installed() {
		e.disable(fmt.Sprintf("EtherDOG is not installed at %s", e.binary), KindNotInstalled)
		return
	}
	done := make(chan struct{})
	e.mu.Lock()
	e.disabledReason, e.disabledKind = nil, ""
	e.exitTimes = nil
	e.monitorDone = done
	e.mu.Unlock()
	e.stopping.Store(false)
	e.running.Store(true)
	go e.supervise(done)
}

// Stop asks EtherDOG to shut down (it zeroes the outputs), kills it if it does not, and ends supervision.
func (e *EtherDog) Stop() {
	e.stopping.Store(true)
	e.running.Store(false)
	e.clearHello()
	e.lifecycle.Lock()
	e.mu.Lock()
	proc := e.process
	e.mu.Unlock()
	e.lifecycle.Unlock()
	if proc != nil && proc.Alive() {
		if _, err := e.Command(map[string]any{"command": "shutdown"}, 5*time.Second); err != nil {
			e.logger.Debug(fmt.Sprintf("EtherDOG shutdown command failed: %s", err))
		}
		if !proc.Wait(etherDogStopWait) {
			_ = proc.Signal(syscall.SIGKILL)
			if !proc.Wait(etherDogKillWait) {
				e.logger.Error(fmt.Sprintf("EtherDOG (pid %d) did not exit after SIGKILL", proc.PID()))
			}
		}
	}
	e.mu.Lock()
	monitor := e.monitorDone
	e.mu.Unlock()
	if monitor != nil {
		select {
		case <-monitor:
		case <-time.After(LeftoverKillTimeout + ReadyTimeout):
		}
	}
}

func (e *EtherDog) disable(reason string, kind EtherDogErrorKind) {
	e.running.Store(false)
	e.clearHello()
	e.mu.Lock()
	e.disabledReason, e.disabledKind = &reason, kind
	e.mu.Unlock()
	e.logger.Warn(fmt.Sprintf("%s. EtherCAT is disabled; the runtime continues without it.", reason))
	session := NewRecord()
	session.Set("disabled", reason)
	text, err := pyDumps(session)
	if err == nil {
		err = writePrivate(e.SessionFile(), text+"\n")
	}
	if err != nil {
		e.logger.Error(fmt.Sprintf("Could not write the EtherDOG session file: %s", err))
	}
}

// writeSession names the control endpoint, the data transport and the bus configuration for plc_main.
func (e *EtherDog) writeSession() error {
	if err := os.MkdirAll(e.StateDir(), 0o777); err != nil {
		return err
	}
	if err := os.Chmod(e.StateDir(), 0o700); err != nil {
		return err
	}
	data := "unix"
	if isWindows {
		data = "udp"
	}
	session := NewRecord()
	session.Set("control", e.Control())
	session.Set("data", data)
	session.Set("busconfig", realPath(e.busconfig))
	text, err := pyDumps(session)
	if err != nil {
		return err
	}
	return writePrivate(e.SessionFile(), text+"\n")
}

// stopLeftovers kills EtherDOG processes an earlier server started from this binary.
func (e *EtherDog) stopLeftovers() {
	for _, pid := range processesRunning(e.binary) {
		e.logger.Warn(fmt.Sprintf("Stopping a leftover EtherDOG (pid %d)", pid))
		switch result, err := terminate(pid, LeftoverKillTimeout); result {
		case terminateDenied:
			e.logger.Error(fmt.Sprintf("Cannot stop process %d: %s", pid, err))
		case terminateStuck:
			e.logger.Error(fmt.Sprintf("Process %d did not exit", pid))
		}
	}
}

// spawn starts the process and waits for its control socket; false when it cannot be executed.
func (e *EtherDog) spawn() bool {
	e.mu.Lock()
	e.output = nil
	e.mu.Unlock()
	e.ready.Store(false)
	e.clearHello()

	e.lifecycle.Lock()
	if e.stopping.Load() {
		e.lifecycle.Unlock()
		return false
	}
	if err := e.writeSession(); err != nil {
		e.setProcess(nil, nil)
		e.disable(fmt.Sprintf("EtherDOG cannot be started: %s", err), KindCannotStart)
		e.lifecycle.Unlock()
		return false
	}
	reader, writer, err := os.Pipe()
	if err != nil {
		e.setProcess(nil, nil)
		e.disable(fmt.Sprintf("EtherDOG cannot be started: %s", err), KindCannotStart)
		e.lifecycle.Unlock()
		return false
	}
	cmd := exec.Command(e.binary, "--control", e.Control(), "--state-dir", e.StateDir(), "--log-socket", e.logSocket)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, writer, writer
	child, err := startChild(cmd)
	_ = writer.Close()
	if err != nil {
		_ = reader.Close()
		e.setProcess(nil, nil)
		e.disable(fmt.Sprintf("EtherDOG cannot be started: %s", err), KindCannotStart)
		e.lifecycle.Unlock()
		return false
	}
	pumpDone := make(chan struct{})
	e.setProcess(child, pumpDone)
	e.lifecycle.Unlock()

	go e.pumpLogs(reader, pumpDone)
	if e.waitReady(child, ReadyTimeout) {
		e.ready.Store(true)
		e.logger.Info(fmt.Sprintf("EtherDOG started (pid %d)", child.PID()))
	} else if child.Alive() {
		e.logger.Error("EtherDOG did not open its control socket in time")
	}
	return true
}

func (e *EtherDog) setProcess(proc *childProcess, pumpDone chan struct{}) {
	e.mu.Lock()
	e.process, e.pumpDone = proc, pumpDone
	e.mu.Unlock()
}

// pumpLogs drains stdout and stderr, keeps the tail for exit diagnosis and logs startup errors.
func (e *EtherDog) pumpLogs(reader *os.File, done chan struct{}) {
	defer close(done)
	defer func() { _ = reader.Close() }()
	lines := newLineReader(reader)
	for {
		line, err := lines.next()
		if err != nil {
			return
		}
		line = strings.TrimRightFunc(line, unicode.IsSpace)
		if line == "" {
			continue
		}
		e.mu.Lock()
		e.output = append(e.output, line)
		if len(e.output) > OutputTailLines {
			e.output = append([]string(nil), e.output[len(e.output)-OutputTailLines:]...)
		}
		e.mu.Unlock()
		if !e.ready.Load() && strings.Contains(line, "[ERROR]") {
			parts := strings.SplitN(line, "[ERROR] ", 2)
			e.logger.Error(parts[len(parts)-1])
		}
	}
}

func (e *EtherDog) waitReady(proc *childProcess, timeout time.Duration) bool {
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if !proc.Alive() {
			return false
		}
		if _, err := e.Command(map[string]any{"command": "status"}, 2*time.Second); err == nil {
			return true
		}
		time.Sleep(200 * time.Millisecond)
	}
	return false
}

func (e *EtherDog) recordExit() bool {
	now := time.Now()
	e.mu.Lock()
	defer e.mu.Unlock()
	kept := e.exitTimes[:0]
	for _, t := range e.exitTimes {
		if now.Sub(t) < RapidExitWindow {
			kept = append(kept, t)
		}
	}
	e.exitTimes = append(kept, now)
	return len(e.exitTimes) >= MaxRapidExits
}

func (e *EtherDog) supervise(done chan struct{}) {
	defer close(done)
	e.killLeftovers()
	if e.stopping.Load() || !e.spawn() {
		return
	}
	for e.running.Load() {
		e.mu.Lock()
		proc, pumpDone := e.process, e.pumpDone
		e.mu.Unlock()
		if proc == nil {
			return
		}
		proc.Wait(-1)
		code, _ := proc.ExitCode()
		if pumpDone != nil {
			select {
			case <-pumpDone:
			case <-time.After(2 * time.Second):
			}
		}
		if !e.running.Load() {
			return
		}
		if code == 0 {
			e.running.Store(false)
			e.logger.Info("EtherDOG stopped; not restarting it")
			return
		}
		e.mu.Lock()
		output := append([]string(nil), e.output...)
		e.mu.Unlock()
		if reason, fatal := fatalExitReason(code, output); fatal {
			start := len(output) - 5
			if start < 0 {
				start = 0
			}
			for _, line := range output[start:] {
				e.logger.Error("[ETHERDOG] " + line)
			}
			e.disable(reason, fatalExitKind(reason))
			return
		}
		if e.recordExit() {
			e.disable(fmt.Sprintf("EtherDOG exited %d times within %.0f s (last exit code %d)",
				MaxRapidExits, RapidExitWindow.Seconds(), code), KindRepeatedExits)
			return
		}
		e.logger.Warn(fmt.Sprintf("EtherDOG exited (code %d); restarting", code))
		if !e.spawn() {
			return
		}
	}
}

func fatalExitKind(reason string) EtherDogErrorKind {
	if reason == NpcapReason {
		return KindNpcapMissing
	}
	if strings.Contains(reason, "required library") {
		return KindMissingLibrary
	}
	return ""
}

// fatalExitReason says why EtherDOG can never start as installed; false when a restart may help.
func fatalExitReason(code int, output []string) (string, bool) {
	text := strings.ToLower(strings.Join(output, "\n"))
	missingLibrary := strings.Contains(text, "error while loading shared libraries")
	for _, c := range missingLibraryExits {
		missingLibrary = missingLibrary || code == c
	}
	if missingLibrary {
		if isWindows {
			hasMarker := len(output) == 0
			for _, marker := range npcapMarkers {
				hasMarker = hasMarker || strings.Contains(text, marker)
			}
			if hasMarker {
				return NpcapReason, true
			}
		}
		detail := fmt.Sprintf("exit code %d", code)
		if len(output) > 0 {
			detail = output[len(output)-1]
		}
		return fmt.Sprintf("EtherDOG cannot load a required library (%s)", detail), true
	}
	if code == usageErrorExit {
		return "EtherDOG rejected its command line (exit code 2)", true
	}
	return "", false
}

func dialControl(control string, timeout time.Duration) (net.Conn, error) {
	if path, ok := strings.CutPrefix(control, "unix:"); ok {
		return net.DialTimeout("unix", path, timeout)
	}
	address := strings.TrimPrefix(control, "tcp:")
	i := strings.LastIndex(address, ":")
	if i < 0 {
		return nil, fmt.Errorf("invalid control endpoint %s", control)
	}
	return net.DialTimeout("tcp", net.JoinHostPort(address[:i], address[i+1:]), timeout)
}

// readJSONLine reads one reply line, bounded.
func readJSONLine(reader *bufio.Reader) (string, error) {
	var line []byte
	for {
		chunk, err := reader.ReadSlice('\n')
		line = append(line, chunk...)
		if len(line) > maxEtherDogReply {
			return "", errors.New("reply too long")
		}
		if err == nil {
			return string(line), nil
		}
		if errors.Is(err, bufio.ErrBufferFull) {
			continue
		}
		if errors.Is(err, io.EOF) {
			return string(line), nil
		}
		return "", err
	}
}

// Command sends one request after the hello and returns EtherDOG's JSON reply.
func (e *EtherDog) Command(request any, timeout time.Duration) (map[string]any, error) {
	e.mu.Lock()
	disabled, kind := e.disabledReason, e.disabledKind
	e.mu.Unlock()
	if disabled != nil {
		return nil, &EtherDogUnavailable{Detail: *disabled, Kind: kind}
	}
	if !e.Installed() {
		return nil, &EtherDogUnavailable{Detail: "EtherDOG is not installed", Kind: KindNotInstalled}
	}
	unreachable := func(err error) error {
		return &EtherDogUnavailable{Detail: fmt.Sprintf("EtherDOG unreachable: %s", err), Kind: KindUnreachable}
	}
	payload, err := pyDumps(request)
	if err != nil {
		return nil, unreachable(err)
	}
	conn, err := dialControl(e.Control(), timeout)
	if err != nil {
		return nil, unreachable(err)
	}
	defer func() { _ = conn.Close() }()
	reader := bufio.NewReaderSize(conn, 4096)
	exchange := func(text string) (string, error) {
		_ = conn.SetDeadline(time.Now().Add(timeout))
		if _, err := conn.Write([]byte(text + "\n")); err != nil {
			return "", err
		}
		_ = conn.SetDeadline(time.Now().Add(timeout))
		return readJSONLine(reader)
	}
	helloLine, err := exchange(`{"command": "hello"}`)
	if err != nil {
		return nil, unreachable(err)
	}
	if helloLine == "" {
		helloLine = "{}"
	}
	decoded, err := decodeJSON([]byte(helloLine))
	if err != nil {
		return nil, unreachable(err)
	}
	hello, _ := decoded.(*Record)
	if hello == nil {
		hello = NewRecord()
	}
	if value, ok := hello.Get("error"); ok {
		return nil, &EtherDogUnavailable{Detail: pyStr(value)}
	}
	e.captureHello(hello)
	line, err := exchange(payload)
	if err != nil {
		return nil, unreachable(err)
	}
	if line == "" {
		return nil, &EtherDogUnavailable{Detail: "EtherDOG closed the connection"}
	}
	result, err := decodeJSON([]byte(line))
	if err != nil {
		return nil, &EtherDogUnavailable{Detail: fmt.Sprintf("invalid reply from EtherDOG: %s", err)}
	}
	record, ok := result.(*Record)
	if !ok {
		return map[string]any{"error": "invalid reply from EtherDOG"}, nil
	}
	out := make(map[string]any, record.Len())
	for _, key := range record.Keys() {
		value, _ := record.Get(key)
		out[key] = value
	}
	return out, nil
}

// PluginStyleCommand is plugin_style_command: errors come back as {"error": public message}.
// Numbers in the reply are json.Number.
func (e *EtherDog) PluginStyleCommand(_ context.Context, request map[string]any, timeout time.Duration) map[string]any {
	result, err := e.Command(request, timeout)
	if err != nil {
		e.logger.Warn(fmt.Sprintf("EtherDOG command %s failed: %s", pyStr(request["command"]), err))
		var unavailable *EtherDogUnavailable
		if errors.As(err, &unavailable) {
			return map[string]any{"error": unavailable.PublicMessage()}
		}
		return map[string]any{"error": DefaultPublicMessage}
	}
	return result
}

func (e *EtherDog) captureHello(reply *Record) {
	var hello Hello
	if raw, ok := reply.Get("features"); ok {
		if list, isList := raw.([]any); isList {
			hello.HasFeatures = true
			hello.Features = []string{}
			for _, item := range list {
				if s, isString := item.(string); isString {
					hello.Features = append(hello.Features, s)
				}
			}
		}
	}
	if raw, ok := reply.Get("version"); ok {
		if s, isString := raw.(string); isString {
			hello.Version, hello.HasVersion = s, true
		}
	}
	e.helloMu.Lock()
	e.hello = hello
	e.helloMu.Unlock()
}

func (e *EtherDog) clearHello() {
	e.helloMu.Lock()
	e.hello = Hello{}
	e.helloMu.Unlock()
}

// LastHello is get_last_hello: the features and version of the current EtherDOG's latest hello,
// nil for a field it did not send or when none came since it started.
func (e *EtherDog) LastHello() (features []string, version *string) {
	e.helloMu.Lock()
	defer e.helloMu.Unlock()
	if e.hello.HasFeatures {
		features = append([]string{}, e.hello.Features...)
	}
	if e.hello.HasVersion {
		v := e.hello.Version
		version = &v
	}
	return features, version
}

// ApplyBusconfig stages the bus configuration of an upload ("" removes it) and stops the bus;
// a disabled EtherDOG is retried for the new program.
func (e *EtherDog) ApplyBusconfig(source string) error {
	e.busLock.Lock()
	if source != "" {
		if err := os.MkdirAll(filepath.Dir(e.busconfig), 0o777); err != nil {
			e.busLock.Unlock()
			return err
		}
		if err := copyFileWithStat(source, e.busconfig); err != nil {
			e.busLock.Unlock()
			return err
		}
	} else if _, err := os.Stat(e.busconfig); err == nil {
		if err := os.Remove(e.busconfig); err != nil {
			e.busLock.Unlock()
			return err
		}
	}
	e.mu.Lock()
	proc := e.process
	e.mu.Unlock()
	if e.running.Load() && proc != nil && proc.Alive() {
		defer e.busLock.Unlock()
		result, err := e.Command(map[string]any{"command": "stop"}, 15*time.Second)
		if err != nil {
			e.logger.Error(fmt.Sprintf("Could not stop the EtherCAT bus for the upload: %s", err))
			return nil
		}
		if message, ok := result["error"]; ok {
			e.logger.Error(fmt.Sprintf("EtherDOG could not stop the bus: %s", pyStr(message)))
		}
		return nil
	}
	e.busLock.Unlock()
	if !e.running.Load() && e.Installed() {
		e.logger.Info("Retrying EtherDOG for the new program")
		e.Start()
	}
	return nil
}

// copyFileWithStat is shutil.copy2: contents, permission bits and times.
func copyFileWithStat(source, target string) error {
	in, err := os.Open(source)
	if err != nil {
		return err
	}
	defer func() { _ = in.Close() }()
	info, err := in.Stat()
	if err != nil {
		return err
	}
	out, err := os.OpenFile(target, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o666)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		_ = out.Close()
		return err
	}
	if err := out.Close(); err != nil {
		return err
	}
	if err := os.Chmod(target, info.Mode().Perm()); err != nil {
		return err
	}
	return os.Chtimes(target, info.ModTime(), info.ModTime())
}

// writePrivate writes a 0600 file and refuses to follow a symlink.
func writePrivate(path, text string) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o777); err != nil {
		return err
	}
	file, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_TRUNC|syscall.O_NOFOLLOW, 0o600)
	if err != nil {
		return err
	}
	if err := file.Chmod(0o600); err != nil {
		_ = file.Close()
		return err
	}
	if _, err := file.WriteString(text); err != nil {
		_ = file.Close()
		return err
	}
	return file.Close()
}

// LegacyEthercatConfigInUse is legacy_ethercat_config_in_use: confDir/ethercat.json lists EtherCAT masters.
func LegacyEthercatConfigInUse(confDir string) bool {
	raw, err := os.ReadFile(filepath.Join(confDir, "ethercat.json"))
	if err != nil {
		return false
	}
	text := string(raw)
	if !utf8.Valid(raw) {
		return false
	}
	if text == "" {
		text = "null"
	}
	decoded, err := decodeJSON([]byte(text))
	if err != nil {
		return false
	}
	masters, ok := decoded.([]any)
	if !ok {
		return false
	}
	for _, item := range masters {
		var protocol any = ""
		switch m := item.(type) {
		case map[string]any:
			if value, has := m["protocol"]; has {
				protocol = value
			}
		default:
			continue
		}
		if strings.ToUpper(pyStr(protocol)) == "ETHERCAT" {
			return true
		}
	}
	return false
}
