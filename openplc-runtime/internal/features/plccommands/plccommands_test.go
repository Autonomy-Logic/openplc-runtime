// SPDX-License-Identifier: GPL-3.0-only
// Copyright (c) 2026 Autonomy®

package plccommands

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	_ "modernc.org/sqlite"

	"github.com/Autonomy-Logic/openplc-runtime/openplc-runtime/internal/auth"
	"github.com/Autonomy-Logic/openplc-runtime/openplc-runtime/internal/httpx"
	"github.com/Autonomy-Logic/openplc-runtime/openplc-runtime/internal/plc"
)

type fakeRuntime struct {
	status, switchPos, stats, start, stop, ping plc.Reply
	logsMinID                                   *int64
	logsLevel                                   *string
	statsCalls                                  int
}

func valid(text string) plc.Reply { return plc.Reply{Text: text, Valid: true} }

func (f *fakeRuntime) StartPLC() plc.Reply  { return f.start }
func (f *fakeRuntime) StopPLC() plc.Reply   { return f.stop }
func (f *fakeRuntime) StatusPLC() plc.Reply { return f.status }
func (f *fakeRuntime) SwitchPLC() plc.Reply { return f.switchPos }
func (f *fakeRuntime) StatsPLC() plc.Reply  { f.statsCalls++; return f.stats }
func (f *fakeRuntime) Ping() plc.Reply      { return f.ping }
func (f *fakeRuntime) GetLogs(minID *int64, level *string) []*plc.Record {
	f.logsMinID, f.logsLevel = minID, level
	logs := plc.NewLogBuffer(false, nil)
	logs.Log(plc.LevelInfo, "hello")
	return logs.Logs(minID, level)
}

type logSink struct{ lines []string }

func (s *logSink) Enabled(context.Context, slog.Level) bool { return true }
func (s *logSink) Handle(_ context.Context, r slog.Record) error {
	s.lines = append(s.lines, r.Message)
	return nil
}
func (s *logSink) WithAttrs([]slog.Attr) slog.Handler { return s }
func (s *logSink) WithGroup(string) slog.Handler      { return s }

func call(t *testing.T, deps Deps, role, target string) (int, map[string]any) {
	t.Helper()
	mux := http.NewServeMux()
	dispatch := Dispatcher(deps)
	mux.HandleFunc("GET /api/{command}", func(w http.ResponseWriter, r *http.Request) {
		account := &httpx.Account{User: &auth.User{Role: role}}
		dispatch(w, httpx.WithAccount(r, account))
	})
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, target, nil))
	var body map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("%s: %q is not JSON: %v", target, rec.Body.String(), err)
	}
	return rec.Code, body
}

func depsWith(rt *fakeRuntime) (Deps, *logSink) {
	sink := &logSink{}
	return Deps{Logger: slog.New(sink), Runtime: rt, SerialPorts: func() map[string]any { return map[string]any{"ports": []Port{}} }}, sink
}

func TestStatusReportsSwitchPositionUnknown(t *testing.T) {
	deps, _ := depsWith(&fakeRuntime{status: valid("STATUS:STOPPED"), switchPos: valid("SWITCH:UNKNOWN"), stats: valid("STATS:{}")})
	code, body := call(t, deps, "viewer", "/api/status")
	if code != 200 || body["status"] != "STATUS:STOPPED" || body["switchPosition"] != "unknown" {
		t.Fatalf("%d %v", code, body)
	}
	if _, ok := body["timing_stats"]; ok {
		t.Fatal("stats only on request")
	}
}

func TestParseSwitchPositionMapsEachReply(t *testing.T) {
	for reply, want := range map[string]string{"SWITCH:UNKNOWN\n": "unknown", "SWITCH:RUN\n": "run", "SWITCH:STOP\n": "stop"} {
		if got, ok := ParseSwitchPosition(valid(reply)); !ok || got != want {
			t.Errorf("%q: %q", reply, got)
		}
	}
	if _, ok := ParseSwitchPosition(valid("SWITCH:ERROR\n")); ok {
		t.Error("an error is no position")
	}
}

func TestStatusWithoutReplyAndWithStats(t *testing.T) {
	rt := &fakeRuntime{}
	deps, _ := depsWith(rt)
	if _, body := call(t, deps, "admin", "/api/status"); len(body) != 1 || body["status"] != "No response from runtime" {
		t.Fatalf("%v", body)
	}
	rt.status, rt.switchPos, rt.stats = valid("STATUS:RUNNING"), plc.Reply{}, valid(`STATS:{"scan_count": 3}`)
	_, body := call(t, deps, "admin", "/api/status?include_stats=TRUE")
	stats, _ := body["timing_stats"].(map[string]any)
	if stats["scan_count"] != float64(3) || body["switchPosition"] != nil {
		t.Fatalf("%v", body)
	}
	rt.stats = valid("STATS:null")
	if _, body := call(t, deps, "admin", "/api/status?include_stats=true"); body["timing_stats"] != nil {
		t.Fatalf("null stats must be omitted: %v", body)
	}
}

func TestStartStopPingAnswerTheReplyOrNull(t *testing.T) {
	deps, _ := depsWith(&fakeRuntime{start: valid("START:OK"), stop: plc.Reply{}, ping: valid("PING:ERROR\n")})
	cases := map[string]any{"/api/start-plc": "START:OK", "/api/stop-plc": nil, "/api/ping": "PING:ERROR\n"}
	for target, want := range cases {
		code, body := call(t, deps, "engineer", target)
		if code != 200 || body["status"] != want {
			t.Errorf("%s: %d %v", target, code, body)
		}
		if _, ok := body["status"]; !ok {
			t.Errorf("%s: status missing", target)
		}
	}
}

func TestSwitchDefaultsToUnknown(t *testing.T) {
	deps, _ := depsWith(&fakeRuntime{switchPos: valid("SWITCH:ERROR\n")})
	if _, body := call(t, deps, "admin", "/api/switch"); body["switchPosition"] != "unknown" {
		t.Fatalf("%v", body)
	}
}

func TestRuntimeLogsPassIdAndLevel(t *testing.T) {
	rt := &fakeRuntime{}
	deps, _ := depsWith(rt)
	_, body := call(t, deps, "admin", "/api/runtime-logs?id=%201%20&level=INFO")
	logs, _ := body["runtime-logs"].([]any)
	if len(logs) != 1 || rt.logsMinID == nil || *rt.logsMinID != 1 || rt.logsLevel == nil || *rt.logsLevel != "INFO" {
		t.Fatalf("%v", body)
	}
	entry, _ := logs[0].(map[string]any)
	if entry["message"] != "hello" || entry["level"] != "INFO" || entry["id"] != float64(1) {
		t.Fatalf("entry %v", entry)
	}
	if _, body := call(t, deps, "admin", "/api/runtime-logs"); body["runtime-logs"] == nil || rt.logsMinID != nil || rt.logsLevel != nil {
		t.Fatalf("%v", body)
	}
}

func TestRuntimeLogsWithABadIdIsA500(t *testing.T) {
	deps, _ := depsWith(&fakeRuntime{})
	code, body := call(t, deps, "admin", "/api/runtime-logs?id=abc")
	if code != 500 || body["error"] != "invalid literal for int() with base 10: 'abc'" {
		t.Fatalf("%d %v", code, body)
	}
}

func TestUnknownCommandAndExtraHandlers(t *testing.T) {
	deps, _ := depsWith(&fakeRuntime{})
	if code, body := call(t, deps, "admin", "/api/compilation-status"); code != 200 || body["error"] != "Unknown argument" {
		t.Fatalf("%d %v", code, body)
	}
	deps.Extra = map[string]Handler{
		"compilation-status": func(map[string]string) (any, error) { return map[string]any{"status": "IDLE"}, nil },
		"broken":             func(map[string]string) (any, error) { return nil, errors.New("boom") },
	}
	if _, body := call(t, deps, "admin", "/api/compilation-status"); body["status"] != "IDLE" {
		t.Fatalf("%v", body)
	}
	if code, body := call(t, deps, "admin", "/api/broken"); code != 500 || body["error"] != "boom" {
		t.Fatalf("%d %v", code, body)
	}
}

func TestEachRoleReachesOnlyItsCommands(t *testing.T) {
	deps, sink := depsWith(&fakeRuntime{status: valid("STATUS:RUNNING")})
	everyone := []string{"status", "ping"}
	engineering := []string{"start-plc", "stop-plc", "runtime-logs", "compilation-status", "serial-ports", "switch"}
	for _, role := range httpx.Roles {
		for _, command := range append(append([]string{}, everyone...), engineering...) {
			code, _ := call(t, deps, role, "/api/"+command)
			allowed := role == "admin" || role == "engineer" || command == "status" || command == "ping"
			if allowed != (code != http.StatusForbidden) {
				t.Errorf("%s %s: %d", role, command, code)
			}
		}
	}
	found := false
	for _, line := range sink.lines {
		found = found || line == "Refused GET start-plc for role viewer"
	}
	if !found {
		t.Fatalf("log %v", sink.lines)
	}
}

func TestPyInt(t *testing.T) {
	for in, want := range map[string]int64{"12": 12, " -3 ": -3, "+4": 4, "1_000": 1000} {
		if got, err := pyInt(in); err != nil || got != want {
			t.Errorf("%q: %d %v", in, got, err)
		}
	}
	for _, bad := range []string{"", "1.5", "_1", "1__0", "x"} {
		if _, err := pyInt(bad); err == nil {
			t.Errorf("%q must fail", bad)
		}
	}
}

func TestRegisterRequiresASignedInAccount(t *testing.T) {
	dir := t.TempDir()
	secrets, err := auth.LoadOrCreateSecrets(filepath.Join(dir, ".env"), filepath.Join(dir, "restapi.db"))
	if err != nil {
		t.Fatal(err)
	}
	db, err := sql.Open("sqlite", "file:"+filepath.Join(dir, "restapi.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	store := &auth.Store{DB: db, Secrets: secrets}
	ctx := context.Background()
	if err := store.EnsureSchema(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := store.CreateUser(ctx, "viewer", "Rt-2026!xY", "viewer"); err != nil {
		t.Fatal(err)
	}
	token, _, err := store.Login(ctx, "viewer", "Rt-2026!xY")
	if err != nil {
		t.Fatal(err)
	}
	deps, _ := depsWith(&fakeRuntime{status: valid("STATUS:RUNNING"), switchPos: valid("SWITCH:RUN")})
	deps.Auth = store
	mux := http.NewServeMux()
	Register(mux, deps)
	for _, c := range []struct {
		target, token string
		code          int
		body          string
	}{
		{"/api/status", "", 401, `{"msg":"Missing Authorization Header"}`},
		{"/api/status", token, 200, `{"status":"STATUS:RUNNING","switchPosition":"run"}`},
		{"/api/start-plc", token, 403, `{"msg":"This account's role may not use this endpoint"}`},
	} {
		req := httptest.NewRequest(http.MethodGet, c.target, nil)
		if c.token != "" {
			req.Header.Set("Authorization", "Bearer "+c.token)
		}
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		if rec.Code != c.code || strings.TrimSpace(rec.Body.String()) != c.body {
			t.Errorf("%s: %d %s", c.target, rec.Code, rec.Body.String())
		}
	}
}

func symlink(t *testing.T, target, link string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(link), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, link); err != nil {
		t.Fatal(err)
	}
}

func write(t *testing.T, path, text string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(text), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestSerialPortsFollowPyserial(t *testing.T) {
	root := t.TempDir()
	dev, sys := filepath.Join(root, "dev"), filepath.Join(root, "sys", "class", "tty")
	for _, name := range []string{"ttyS0", "ttyS1", "ttyUSB0", "ttyACM0", "ttyAMA0", "tty0"} {
		write(t, filepath.Join(dev, name), "")
	}
	bus := filepath.Join(root, "sys", "bus")
	for _, name := range []string{"platform", "usb-serial", "usb", "amba"} {
		if err := os.MkdirAll(filepath.Join(bus, name), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	devices := filepath.Join(root, "sys", "devices")
	// ttyS0: an absent platform port, hidden.
	symlink(t, filepath.Join(bus, "platform"), filepath.Join(devices, "serial8250", "subsystem"))
	symlink(t, filepath.Join(devices, "serial8250"), filepath.Join(sys, "ttyS0", "device"))
	// ttyUSB0: usb-serial interface of a USB device with product and interface names.
	usbDevice := filepath.Join(devices, "usb1", "1-1")
	for field, value := range map[string]string{"bNumInterfaces": " 1\n", "idVendor": "0403\n", "idProduct": "6001\n", "product": "FT232R USB UART\n"} {
		write(t, filepath.Join(usbDevice, field), value)
	}
	write(t, filepath.Join(usbDevice, "1-1:1.0", "interface"), "Serial\n")
	symlink(t, filepath.Join(bus, "usb-serial"), filepath.Join(usbDevice, "1-1:1.0", "ttyUSB0", "subsystem"))
	symlink(t, filepath.Join(usbDevice, "1-1:1.0", "ttyUSB0"), filepath.Join(sys, "ttyUSB0", "device"))
	// ttyACM0: CDC-ACM interface, product only.
	acmDevice := filepath.Join(devices, "usb1", "1-2")
	for field, value := range map[string]string{"bNumInterfaces": " 2\n", "idVendor": "2341\n", "idProduct": "0043\n", "product": "Arduino Uno\n"} {
		write(t, filepath.Join(acmDevice, field), value)
	}
	symlink(t, filepath.Join(bus, "usb"), filepath.Join(acmDevice, "1-2:1.0", "subsystem"))
	symlink(t, filepath.Join(acmDevice, "1-2:1.0"), filepath.Join(sys, "ttyACM0", "device"))
	// ttyAMA0: the Raspberry Pi UART.
	symlink(t, filepath.Join(bus, "amba"), filepath.Join(devices, "uart", "subsystem"))
	symlink(t, filepath.Join(devices, "uart"), filepath.Join(sys, "ttyAMA0", "device"))

	got, err := json.Marshal(SerialPorts{DevDir: dev, SysDir: sys}.List())
	if err != nil {
		t.Fatal(err)
	}
	want, err := json.Marshal(map[string]any{"ports": []Port{
		{filepath.Join(dev, "ttyS1"), "n/a"},
		{filepath.Join(dev, "ttyUSB0"), "FT232R USB UART - Serial"},
		{filepath.Join(dev, "ttyACM0"), "Arduino Uno"},
		{filepath.Join(dev, "ttyAMA0"), "ttyAMA0"},
	}})
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, want) {
		t.Fatalf("got  %s\nwant %s", got, want)
	}
}
