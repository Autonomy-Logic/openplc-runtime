// SPDX-License-Identifier: GPL-3.0-only
// Copyright (c) 2026 Autonomy®

package discovery

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"
)

// fakeEtherDog answers each command with a canned reply and records every call.
type fakeEtherDog struct {
	mu       sync.Mutex
	replies  map[string]map[string]any
	features []string
	version  *string
	calls    []map[string]any
	timeouts []time.Duration
}

func reply(t *testing.T, raw string) map[string]any {
	t.Helper()
	decoder := json.NewDecoder(strings.NewReader(raw))
	decoder.UseNumber()
	var m map[string]any
	if err := decoder.Decode(&m); err != nil {
		t.Fatal(err)
	}
	return m
}

func newFake(t *testing.T, replies map[string]string) *fakeEtherDog {
	f := &fakeEtherDog{replies: map[string]map[string]any{
		"status": reply(t, `{"configured": true, "masters": [{"name": "ethercat0"}, {"name": "ethercat1"}]}`),
	}}
	for command, raw := range replies {
		f.replies[command] = reply(t, raw)
	}
	return f
}

func (f *fakeEtherDog) PluginStyleCommand(_ context.Context, request map[string]any, timeout time.Duration) map[string]any {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, request)
	f.timeouts = append(f.timeouts, timeout)
	command, _ := request["command"].(string)
	if r, ok := f.replies[command]; ok {
		copied := map[string]any{}
		for k, v := range r {
			copied[k] = v
		}
		return copied
	}
	return map[string]any{"error": "no reply configured for " + command}
}

func (f *fakeEtherDog) LastHello() ([]string, *string) { return f.features, f.version }

// callsJSON renders the recorded calls as JSON, the way EtherDOG receives them.
func (f *fakeEtherDog) callsJSON(t *testing.T) string {
	t.Helper()
	raw, err := json.Marshal(f.calls)
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}

var sharedAccounts *accounts

func TestMain(m *testing.M) {
	dir, err := os.MkdirTemp("", "discovery-test")
	if err != nil {
		panic(err)
	}
	sharedAccounts, err = newAccountsIn(dir, "engineer", "operator")
	if err != nil {
		panic(err)
	}
	code := m.Run()
	_ = sharedAccounts.store.DB.Close()
	_ = os.RemoveAll(dir)
	os.Exit(code)
}

func engineer(*testing.T) *accounts { return sharedAccounts }

type harness struct {
	t     *testing.T
	fake  *fakeEtherDog
	h     http.Handler
	token string
}

func setup(t *testing.T, replies map[string]string) *harness {
	t.Helper()
	a := engineer(t)
	fake := newFake(t, replies)
	mux := http.NewServeMux()
	Register(mux, Deps{Auth: a.store, Logger: discardLogger(), EtherDog: fake})
	return &harness{t: t, fake: fake, h: mux, token: a.tokens["engineer"]}
}

type response struct {
	code int
	body map[string]any
	raw  string
}

func (h *harness) do(method, path, body string, authed bool) response {
	h.t.Helper()
	req := httptest.NewRequest(method, path, bytes.NewReader([]byte(body)))
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	if authed {
		req.Header.Set("Authorization", "Bearer "+h.token)
	}
	rec := httptest.NewRecorder()
	h.h.ServeHTTP(rec, req)
	out := response{code: rec.Code, raw: rec.Body.String()}
	if strings.HasPrefix(rec.Header().Get("Content-Type"), "application/json") {
		decoder := json.NewDecoder(bytes.NewReader(rec.Body.Bytes()))
		decoder.UseNumber()
		var v any
		if err := decoder.Decode(&v); err != nil {
			h.t.Fatalf("%s: %v", rec.Body, err)
		}
		out.body, _ = v.(map[string]any)
	}
	return out
}

func (h *harness) post(path, body string) response { return h.do("POST", path, body, true) }
func (h *harness) get(path string) response        { return h.do("GET", path, "", true) }

func asJSON(t *testing.T, v any) string {
	t.Helper()
	raw, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}

// scan-modules

func TestScanModulesTranslatesIdentsToSlots(t *testing.T) {
	h := setup(t, map[string]string{"scan-modules": `{"status":"success","master":0,"slave":1,"idents":["0x00001A0F","0x00001A10"]}`})
	r := h.post("/api/discovery/ethercat/scan-modules", `{"bus_name":"ethercat0","slave_position":1}`)
	if r.code != 200 || r.raw != `{"bus_name":"ethercat0","modules":[{"ident":"0x00001A0F","slot":1},{"ident":"0x00001A10","slot":2}],"slave_position":1,"status":"success"}`+"\n" {
		t.Fatalf("%d %s", r.code, r.raw)
	}
	if got := h.fake.callsJSON(t); got != `[{"command":"status"},{"command":"scan-modules","params":{"master":0,"slave":1}}]` {
		t.Fatalf("calls %s", got)
	}
}

func TestScanModulesRefusesBadRequests(t *testing.T) {
	h := setup(t, nil)
	for body, want := range map[string]string{
		`{"slave_position":1}`:                           "bus_name",
		`{"bus_name":"ethercat0","slave_position":"1"}`:  "slave_position",
		`{"bus_name":"ethercat0","slave_position":true}`: "slave_position",
		`{"bus_name":"ethercat0","slave_position":1.0}`:  "slave_position",
		`[1, 2]`: "bus_name",
	} {
		if r := h.post("/api/discovery/ethercat/scan-modules", body); r.code != 400 || !strings.Contains(r.body["message"].(string), want) {
			t.Errorf("%s: %d %s", body, r.code, r.raw)
		}
	}
}

func TestScanModulesForwardsEtherDogFailures(t *testing.T) {
	h := setup(t, map[string]string{"scan-modules": `{"error":"EtherDOG is not reachable"}`})
	r := h.post("/api/discovery/ethercat/scan-modules", `{"bus_name":"ethercat0","slave_position":1}`)
	if r.code != 502 || r.body["status"] != "error" || r.body["message"] != "EtherDOG is not reachable" || asJSON(t, r.body["modules"]) != "[]" {
		t.Fatalf("%d %s", r.code, r.raw)
	}
	h = setup(t, map[string]string{"scan-modules": `{"status":"error","message":"slave 7 unreachable"}`})
	r = h.post("/api/discovery/ethercat/scan-modules", `{"bus_name":"ethercat0","slave_position":7}`)
	if r.code != 502 || r.body["message"] != "slave 7 unreachable" {
		t.Fatalf("%d %s", r.code, r.raw)
	}
}

func TestDiscoveryRequiresAuthAndRole(t *testing.T) {
	h := setup(t, nil)
	for _, path := range []string{"scan-modules", "diagnostics"} {
		if r := h.do("POST", "/api/discovery/ethercat/"+path, `{"bus_name":"ethercat0","slave_position":1}`, false); r.code != 401 {
			t.Errorf("%s: %d", path, r.code)
		}
	}
	if r := h.do("GET", "/api/discovery/ethercat/capabilities", "", false); r.code != 401 {
		t.Errorf("capabilities: %d", r.code)
	}
	h.token = engineer(t).tokens["operator"]
	if r := h.get("/api/discovery/interfaces"); r.code != 403 {
		t.Errorf("an operator must be refused: %d", r.code)
	}
}

func TestBusNameSelectsTheMasterByName(t *testing.T) {
	for path, command := range map[string]string{"scan-modules": "scan-modules", "diagnostics": "diagnostics-slave"} {
		h := setup(t, map[string]string{command: `{"status":"success","idents":[],"modules":[]}`})
		if r := h.post("/api/discovery/ethercat/"+path, `{"bus_name":"ethercat1","slave_position":3}`); r.code != 200 {
			t.Fatalf("%s: %d %s", path, r.code, r.raw)
		}
		if got := asJSON(t, h.fake.calls[len(h.fake.calls)-1]); got != `{"command":"`+command+`","params":{"master":1,"slave":3}}` {
			t.Fatalf("%s: %s", path, got)
		}
	}
}

func TestUnknownBusNameIs404WithoutABusCommand(t *testing.T) {
	for _, path := range []string{"scan-modules", "diagnostics"} {
		h := setup(t, nil)
		r := h.post("/api/discovery/ethercat/"+path, `{"bus_name":"missing","slave_position":1}`)
		if r.code != 404 || !strings.Contains(r.body["message"].(string), "missing") || h.fake.callsJSON(t) != `[{"command":"status"}]` {
			t.Fatalf("%s: %d %s", path, r.code, r.raw)
		}
	}
}

func TestScanOfABusNotLoadedGoesThroughItsInterface(t *testing.T) {
	h := setup(t, map[string]string{"scan-modules": `{"status":"success","idents":["0x00091F84"]}`})
	r := h.post("/api/discovery/ethercat/scan-modules", `{"bus_name":"new_bus","slave_position":2,"interface":"eth1"}`)
	if r.code != 200 || asJSON(t, r.body["modules"]) != `[{"ident":"0x00091F84","slot":1}]` {
		t.Fatalf("%d %s", r.code, r.raw)
	}
	if got := asJSON(t, h.fake.calls[len(h.fake.calls)-1]); got != `{"command":"scan-modules","params":{"interface":"eth1","slave":2}}` {
		t.Fatal(got)
	}

	h = setup(t, map[string]string{"scan-modules": `{"status":"success","idents":[]}`})
	h.post("/api/discovery/ethercat/scan-modules", `{"bus_name":"ethercat1","slave_position":1,"interface":"eth1"}`)
	if got := asJSON(t, h.fake.calls[len(h.fake.calls)-1]["params"]); got != `{"master":1,"slave":1}` {
		t.Fatal(got)
	}
}

func TestScanRefusesAnInvalidInterface(t *testing.T) {
	for _, iface := range []string{"5", `""`, `"eth0; rm -rf /"`} {
		h := setup(t, nil)
		r := h.post("/api/discovery/ethercat/scan-modules", `{"bus_name":"new_bus","slave_position":1,"interface":`+iface+`}`)
		if r.code != 400 || len(h.fake.calls) != 0 {
			t.Fatalf("%s: %d %s", iface, r.code, r.raw)
		}
	}
}

func TestEtherDogStatusFailureIs502(t *testing.T) {
	h := setup(t, map[string]string{"status": `{"error":"down"}`})
	if r := h.post("/api/discovery/ethercat/scan-modules", `{"bus_name":"new_bus","slave_position":1,"interface":"eth1"}`); r.code != 502 {
		t.Fatalf("%d", r.code)
	}
	for _, path := range []string{"scan-modules", "diagnostics"} {
		h := setup(t, map[string]string{"status": `{"error":"EtherDOG not connected"}`})
		r := h.post("/api/discovery/ethercat/"+path, `{"bus_name":"ethercat0","slave_position":1}`)
		if r.code != 502 || r.body["message"] != "EtherDOG status unavailable: EtherDOG not connected" {
			t.Fatalf("%s: %d %s", path, r.code, r.raw)
		}
	}
}

func TestSlavePositionOutsideTheRangeIsRefused(t *testing.T) {
	for _, path := range []string{"scan-modules", "diagnostics"} {
		for _, position := range []string{"0", "-1", "65536", "100000000000000000000"} {
			h := setup(t, nil)
			r := h.post("/api/discovery/ethercat/"+path, `{"bus_name":"ethercat0","slave_position":`+position+`}`)
			if r.code != 400 || !strings.Contains(r.body["message"].(string), "1 to 65535") || len(h.fake.calls) != 0 {
				t.Fatalf("%s %s: %d %s", path, position, r.code, r.raw)
			}
		}
	}
}

func TestScanModulesTimeoutIsClamped(t *testing.T) {
	for timeout, want := range map[string]time.Duration{
		"": 7 * time.Second, "10": 2100 * time.Millisecond, "3000": 5 * time.Second, "1000000000": 62 * time.Second,
		`"5000"`: 7 * time.Second, "true": 7 * time.Second, "NaN": 7 * time.Second, "Infinity": 7 * time.Second,
		"-Infinity": 7 * time.Second, "250.9": 2250 * time.Millisecond,
	} {
		h := setup(t, map[string]string{"scan-modules": `{"status":"success","idents":[]}`})
		body := `{"bus_name":"ethercat0","slave_position":1`
		if timeout != "" {
			body += `,"timeout_ms":` + timeout
		}
		if r := h.post("/api/discovery/ethercat/scan-modules", body+"}"); r.code != 200 {
			t.Fatalf("%s: %d %s", timeout, r.code, r.raw)
		}
		if got := h.fake.timeouts[len(h.fake.timeouts)-1]; got != want {
			t.Errorf("%s: %v, want %v", timeout, got, want)
		}
	}
}

func TestScanModulesTimeoutTooLargeForAFloatIs500(t *testing.T) {
	h := setup(t, nil)
	r := h.post("/api/discovery/ethercat/scan-modules", `{"bus_name":"ethercat0","slave_position":1,"timeout_ms":1`+strings.Repeat("0", 400)+`}`)
	if r.code != 500 || !strings.Contains(r.raw, "<title>500 Internal Server Error</title>") {
		t.Fatalf("%d %s", r.code, r.raw)
	}
}

// diagnostics

func TestSlaveDiagnosticsShapesTheResponse(t *testing.T) {
	h := setup(t, map[string]string{"diagnostics-slave": `{"status":"success","master":0,"slave":1,
		"coupler":{"status_word":0,"poll_at_ms":1700000000000.0},"modules":[{"slot":1,"status_byte":0},{"slot":2,"status_byte":0}]}`})
	r := h.post("/api/discovery/ethercat/diagnostics", `{"bus_name":"ethercat0","slave_position":1}`)
	want := `{"bus_name":"ethercat0","coupler":{"poll_at_ms":1700000000000.0,"status_word":0},"modules":[{"slot":1,"status_byte":0},{"slot":2,"status_byte":0}],"slave_position":1,"status":"success"}` + "\n"
	if r.code != 200 || r.raw != want {
		t.Fatalf("%d %s", r.code, r.raw)
	}
	if got := h.fake.callsJSON(t); got != `[{"command":"status"},{"command":"diagnostics-slave","params":{"master":0,"slave":1}}]` {
		t.Fatal(got)
	}
}

func TestSlaveDiagnosticsCases(t *testing.T) {
	h := setup(t, map[string]string{"diagnostics-slave": `{"status":"success","coupler":{"status_word":192},"modules":[]}`})
	if r := h.post("/api/discovery/ethercat/diagnostics", `{"bus_name":"ethercat0","slave_position":1}`); asJSON(t, r.body["coupler"]) != `{"status_word":192}` {
		t.Fatalf("poll_at_ms must be dropped: %s", r.raw)
	}
	if r := h.post("/api/discovery/ethercat/diagnostics", `{}`); r.code != 400 {
		t.Fatalf("missing params: %d", r.code)
	}
	h = setup(t, map[string]string{"diagnostics-slave": `{"error":"EtherDOG unreachable"}`})
	if r := h.post("/api/discovery/ethercat/diagnostics", `{"bus_name":"ethercat0","slave_position":1}`); r.code != 502 || !strings.Contains(r.raw, "unreachable") {
		t.Fatalf("%d %s", r.code, r.raw)
	}
	h = setup(t, map[string]string{"diagnostics-slave": `{"status":"success","coupler":{"status_word":null},"modules":[{"slot":1,"status_byte":null},{"slot":2,"status_byte":32}]}`})
	if r := h.post("/api/discovery/ethercat/diagnostics", `{"bus_name":"ethercat0","slave_position":1}`); asJSON(t, r.body["coupler"]) != `{"status_word":null}` ||
		asJSON(t, r.body["modules"]) != `[{"slot":1,"status_byte":null},{"slot":2,"status_byte":32}]` {
		t.Fatalf("%s", r.raw)
	}
	for _, word := range []string{`"0x00C0"`, "-1", "65536", "true", "1.5"} {
		h = setup(t, map[string]string{"diagnostics-slave": `{"status":"success","coupler":{"status_word":` + word + `},"modules":[]}`})
		if r := h.post("/api/discovery/ethercat/diagnostics", `{"bus_name":"ethercat0","slave_position":1}`); r.code != 502 || !strings.Contains(r.raw, "status word") {
			t.Fatalf("%s: %d %s", word, r.code, r.raw)
		}
	}
	h = setup(t, map[string]string{"diagnostics-slave": `{"status":"success","coupler":{"status_word":0},"modules":[
		{"slot":0,"status_byte":0},{"slot":1,"status_byte":256},{"slot":2,"status_byte":"0"},{"slot":3,"status_byte":1}]}`})
	if r := h.post("/api/discovery/ethercat/diagnostics", `{"bus_name":"ethercat0","slave_position":1}`); asJSON(t, r.body["modules"]) != `[{"slot":3,"status_byte":1}]` {
		t.Fatalf("%s", r.raw)
	}
}

func TestMasterDiagnostics(t *testing.T) {
	h := setup(t, map[string]string{"diagnostics": `{"masters":[{"name":"m","state":"OPERATIONAL"}]}`})
	r := h.get("/api/discovery/ethercat/diagnostics")
	if r.code != 200 || r.raw != `{"masters":[{"name":"m","plugin_state":"OPERATIONAL","state":"OPERATIONAL"}]}`+"\n" || h.fake.callsJSON(t) != `[{"command":"diagnostics"}]` {
		t.Fatalf("%d %s", r.code, r.raw)
	}
	if r := setup(t, nil).get("/api/discovery/ethercat/diagnostics"); r.code != 503 {
		t.Fatalf("unavailable: %d", r.code)
	}
	if r := setup(t, nil).get("/api/discovery/ethercat/master-diagnostics"); r.code != 404 {
		t.Fatalf("gone: %d", r.code)
	}
	h = setup(t, map[string]string{"status": `{"masters":[{"name":"m","state":"IDLE","plugin_state":"kept"}]}`})
	if r := h.get("/api/discovery/ethercat/runtime-status"); r.raw != `{"masters":[{"name":"m","plugin_state":"kept","state":"IDLE"}]}`+"\n" {
		t.Fatalf("%s", r.raw)
	}
	h = setup(t, map[string]string{"status": `{"masters":null}`})
	if r := h.get("/api/discovery/ethercat/runtime-status"); r.code != 500 {
		t.Fatalf("a null masters list fails like Python: %d", r.code)
	}
}

// capabilities, status, interfaces, scan, test, validate

func TestCapabilities(t *testing.T) {
	h := setup(t, map[string]string{"status": `{"status":"success"}`})
	version := "0.5.0"
	h.fake.features, h.fake.version = []string{"ethercat.dynamic_alloc", "ethercat.scan_modules"}, &version
	if r := h.get("/api/discovery/ethercat/capabilities"); r.raw != `{"available":true,"features":["ethercat.dynamic_alloc","ethercat.scan_modules"],"message":"ok","version":"0.5.0"}`+"\n" {
		t.Fatalf("%s", r.raw)
	}
	h.fake.features, h.fake.version = nil, nil
	if r := h.get("/api/discovery/ethercat/capabilities"); r.raw != `{"available":true,"features":[],"message":"ok","version":null}`+"\n" {
		t.Fatalf("%s", r.raw)
	}
	h = setup(t, map[string]string{"status": `{"error":"EtherDOG is not reachable"}`})
	if r := h.get("/api/discovery/ethercat/capabilities"); r.code != 200 ||
		r.raw != `{"available":false,"features":[],"message":"EtherDOG is not reachable","version":null}`+"\n" {
		t.Fatalf("%s", r.raw)
	}
}

func TestStatusAndInterfaces(t *testing.T) {
	h := setup(t, map[string]string{"list-interfaces": `{"interfaces":[{"name":"eth0"}]}`})
	if r := h.get("/api/discovery/ethercat/status"); r.raw != `{"available":true,"message":"Discovery service is ready (EtherDOG)"}`+"\n" {
		t.Fatalf("%s", r.raw)
	}
	if r := h.get("/api/discovery/interfaces"); r.code != 200 || r.raw != `{"interfaces":[{"name":"eth0"}],"message":"","status":"success"}`+"\n" {
		t.Fatalf("%s", r.raw)
	}
	h = setup(t, map[string]string{"status": `{"error":"down"}`})
	if r := h.get("/api/discovery/ethercat/status"); r.code != 200 || r.raw != `{"available":false,"message":"EtherDOG unavailable: down"}`+"\n" {
		t.Fatalf("%s", r.raw)
	}
	if r := h.get("/api/discovery/interfaces"); r.code != 500 || r.raw != `{"interfaces":[],"message":"no reply configured for list-interfaces","status":"error"}`+"\n" {
		t.Fatalf("%s", r.raw)
	}
}

func TestScan(t *testing.T) {
	h := setup(t, map[string]string{"scan": `{"status":"success","devices":[{"position":1}],"message":"Found 1"}`})
	r := h.post("/api/discovery/ethercat/scan", `{"interface":"eth0"}`)
	if r.code != 200 || r.raw != `{"devices":[{"position":1}],"interface":"eth0","message":"Found 1","scan_time_ms":0,"status":"success"}`+"\n" {
		t.Fatalf("%s", r.raw)
	}
	if got := asJSON(t, h.fake.calls[0]); got != `{"command":"scan","params":{"interface":"eth0"}}` {
		t.Fatal(got)
	}
	if r := h.post("/api/discovery/ethercat/scan", `{"interface":"eth0\n"}`); r.code != 200 {
		t.Fatalf("Python's $ accepts a trailing newline: %d", r.code)
	}
	for body, want := range map[string]string{
		"": "Missing required field: 'interface'", `{}`: "Missing required field: 'interface'",
		`{"interface":"averyveryverylongname"}`: "Interface name too long (max 15 chars)",
		`{"interface":"0eth"}`:                  "Invalid interface name format",
		`{"interface":"éééééééé"}`:              "Invalid interface name format",
	} {
		if r := h.post("/api/discovery/ethercat/scan", body); r.code != 400 || r.body["message"] != want {
			t.Errorf("%q: %d %s", body, r.code, r.raw)
		}
	}
	if r := h.post("/api/discovery/ethercat/scan", `{"interface":"\\Device\\NPF_Loopback"}`); r.code != 200 {
		t.Fatalf("an Npcap device is accepted: %d %s", r.code, r.raw)
	}
	for _, body := range []string{`[1]`, `{"interface":5}`} {
		if r := h.post("/api/discovery/ethercat/scan", body); r.code != 500 {
			t.Errorf("%s fails like Python: %d", body, r.code)
		}
	}
	h = setup(t, nil)
	if r := h.post("/api/discovery/ethercat/scan", `{"interface":"eth0"}`); r.code != 500 ||
		r.raw != `{"devices":[],"interface":"eth0","message":"no reply configured for scan","scan_time_ms":0,"status":"error"}`+"\n" {
		t.Fatalf("%s", r.raw)
	}
}

func TestConnectionTest(t *testing.T) {
	h := setup(t, map[string]string{"test": `{"status":"success","connected":true,"device":{"position":1}}`})
	r := h.post("/api/discovery/ethercat/test", `{"interface":"eth0","position":1}`)
	if r.code != 200 || r.raw != `{"connected":true,"device":{"position":1},"message":"","response_time_ms":0,"status":"success"}`+"\n" {
		t.Fatalf("%s", r.raw)
	}
	if got := asJSON(t, h.fake.calls[0]); got != `{"command":"test","params":{"interface":"eth0","position":1}}` {
		t.Fatal(got)
	}
	for body, want := range map[string]string{
		`{"position":1}`:                      "Missing required field: 'interface'",
		`{"interface":"eth0"}`:                "Missing required field: 'position'",
		`{"interface":"eth0","position":0}`:   "'position' must be a positive integer",
		`{"interface":"eth0","position":1.0}`: "'position' must be a positive integer",
		`{"interface":"0eth","position":1}`:   "Invalid interface name format",
	} {
		if r := h.post("/api/discovery/ethercat/test", body); r.code != 400 || r.body["message"] != want {
			t.Errorf("%s: %d %s", body, r.code, r.raw)
		}
	}
	if r := h.post("/api/discovery/ethercat/test", `{"interface":"eth0","position":true}`); r.code != 200 ||
		asJSON(t, h.fake.calls[len(h.fake.calls)-1]) != `{"command":"test","params":{"interface":"eth0","position":true}}` {
		t.Fatalf("True is an int in Python: %d %s", r.code, r.raw)
	}
}

func TestValidateRoute(t *testing.T) {
	h := setup(t, nil)
	r := h.post("/api/discovery/ethercat/validate", `{"interface":"eth0","slaves":[{"position":1,"vendor_id":2,"product_code":3}],"cycle_time_ms":4}`)
	if r.code != 200 || r.raw != `{"errors":[],"valid":true,"warnings":[]}`+"\n" {
		t.Fatalf("%s", r.raw)
	}
	for _, body := range []string{"", "{}", "[]", "0", "null", `""`} {
		if r := h.post("/api/discovery/ethercat/validate", body); r.code != 400 || r.raw != `{"errors":["Empty configuration"],"valid":false,"warnings":[]}`+"\n" {
			t.Errorf("%q: %s", body, r.raw)
		}
	}
	r = h.post("/api/discovery/ethercat/validate", `{"slaves":[{"position":0}]}`)
	if r.code != 400 || r.raw != `{"errors":["Missing required field: 'interface'","slaves[0]: 'position' must be a positive integer"],"valid":false,"warnings":["slaves[0]: Missing 'vendor_id' - device matching may fail","slaves[0]: Missing 'product_code' - device matching may fail"]}`+"\n" {
		t.Fatalf("%s", r.raw)
	}
	if r := h.post("/api/discovery/ethercat/validate", `5`); r.code != 500 {
		t.Fatalf("an int body fails like Python: %d", r.code)
	}
	if r := h.post("/api/discovery/ethercat/validate", `["interface"]`); r.code != 400 || r.raw != `{"errors":["Missing required field: 'slaves'"],"valid":false,"warnings":[]}`+"\n" {
		t.Fatalf("a list body uses membership like Python: %s", r.raw)
	}
	if r := h.post("/api/discovery/ethercat/validate", strings.Repeat("[", 2000)+strings.Repeat("]", 2000)); r.code != 500 {
		t.Fatalf("deep nesting fails like Python's RecursionError: %d", r.code)
	}
	req := httptest.NewRequest("POST", "/api/discovery/ethercat/validate", strings.NewReader(`{"interface":"eth0"}`))
	req.Header.Set("Authorization", "Bearer "+h.token)
	req.Header.Set("Content-Type", "text/plain")
	rec := httptest.NewRecorder()
	h.h.ServeHTTP(rec, req)
	if rec.Code != 400 || !strings.Contains(rec.Body.String(), "Empty configuration") {
		t.Fatalf("a non-JSON content type reads as no body: %s", rec.Body)
	}
}

func TestBodyLimit(t *testing.T) {
	h := setup(t, nil)
	r := h.post("/api/discovery/ethercat/validate", `{"interface":"`+strings.Repeat("x", MaxBodyBytes)+`"}`)
	if r.code != 413 {
		t.Fatalf("%d", r.code)
	}
}

func TestResponsesAreFlaskShaped(t *testing.T) {
	h := setup(t, nil)
	if r := h.post("/api/discovery/ethercat/scan", `{}`); !reflect.DeepEqual(r.body, map[string]any{"status": "error", "message": "Missing required field: 'interface'"}) {
		t.Fatalf("%s", r.raw)
	}
}

// orderedRecord stands for plc.Record, the ordered object the EtherDOG client may return.
type orderedRecord struct{ *object }

func (r orderedRecord) SetDefault(key string, value any) {
	if _, ok := r.values[key]; !ok {
		r.set(key, value)
	}
}

func TestOrderedEtherDogRecordsAreDicts(t *testing.T) {
	master := orderedRecord{newObject()}
	master.set("name", "ethercat9")
	master.set("state", "OPERATIONAL")
	h := setup(t, map[string]string{"scan-modules": `{"status":"success","idents":[]}`})
	h.fake.replies["status"] = map[string]any{"masters": []any{master}}
	if r := h.post("/api/discovery/ethercat/scan-modules", `{"bus_name":"ethercat9","slave_position":1}`); r.code != 200 {
		t.Fatalf("%d %s", r.code, r.raw)
	}
	if r := h.get("/api/discovery/ethercat/runtime-status"); !strings.Contains(r.raw, `"plugin_state":"OPERATIONAL"`) {
		t.Fatalf("%s", r.raw)
	}
}
