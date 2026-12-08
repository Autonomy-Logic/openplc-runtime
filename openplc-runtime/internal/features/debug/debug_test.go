// SPDX-License-Identifier: GPL-3.0-only
// Copyright (c) 2026 Autonomy®

package debug

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	_ "modernc.org/sqlite"

	"github.com/Autonomy-Logic/openplc-runtime/openplc-runtime/internal/auth"
	"github.com/Autonomy-Logic/openplc-runtime/openplc-runtime/internal/features/license"
	"github.com/Autonomy-Logic/openplc-runtime/openplc-runtime/internal/plc"
	"github.com/Autonomy-Logic/openplc-runtime/openplc-runtime/internal/socketio"
	"github.com/Autonomy-Logic/openplc-runtime/openplc-runtime/internal/socketio/siotest"
)

const anchor = "8625807b0a83ae7d"

var (
	_ Tokens  = (*auth.Store)(nil)
	_ Runtime = (*plc.Client)(nil)
	_ License = (*license.VPP)(nil)
)

type fakeRuntime struct {
	mu        sync.Mutex
	connected bool
	response  string
	sent      []string
}

func (f *fakeRuntime) IsConnected() bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.connected
}

func (f *fakeRuntime) SendAndReceive(message string, _ time.Duration) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.sent = append(f.sent, message)
	return f.response, nil
}

func (f *fakeRuntime) set(connected bool, response string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.connected, f.response = connected, response
}

func (f *fakeRuntime) sentCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.sent)
}

type harness struct {
	t       *testing.T
	store   *auth.Store
	debug   *Debug
	runtime *fakeRuntime
	base    string
	admin   string
}

func newHarness(t *testing.T) *harness {
	t.Helper()
	dir := t.TempDir()
	db, err := sql.Open("sqlite", "file:"+filepath.Join(dir, "restapi.db")+"?_pragma=busy_timeout(5000)")
	if err != nil {
		t.Fatal(err)
	}
	db.SetMaxOpenConns(1)
	t.Cleanup(func() { _ = db.Close() })
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	store := &auth.Store{DB: db, Secrets: auth.Secrets{JWTSecret: strings.Repeat("ab", 32), Pepper: strings.Repeat("cd", 16)}, Logger: logger}
	if err := store.Boot(context.Background()); err != nil {
		t.Fatal(err)
	}
	anchorFile := filepath.Join(dir, "serial-number")
	if err := os.WriteFile(anchorFile, []byte(anchor+"\x00"), 0o600); err != nil {
		t.Fatal(err)
	}
	vpp := license.NewVPP(dir, logger)
	vpp.AnchorPath = anchorFile
	vpp.ConfPath = filepath.Join(dir, "vpp_plugins.conf")
	vpp.RuntimeRoot = dir

	srv := socketio.NewServer(socketio.FlaskConfig())
	runtime := &fakeRuntime{connected: true, response: "DEBUG:41 00 01"}
	d := Register(http.NewServeMux(), Deps{SocketIO: srv, Tokens: store, Runtime: runtime, License: vpp, Logger: logger})
	httpSrv := httptest.NewServer(srv)
	t.Cleanup(func() {
		srv.Close()
		httpSrv.Close()
	})
	h := &harness{t: t, store: store, debug: d, runtime: runtime, base: httpSrv.URL}
	h.admin = h.user("admin", "admin")
	return h
}

func (h *harness) user(name, role string) string {
	h.t.Helper()
	ctx := context.Background()
	if _, err := h.store.CreateUser(ctx, name, "pw-"+name, role); err != nil {
		h.t.Fatal(err)
	}
	token, user, err := h.store.Login(ctx, name, "pw-"+name)
	if err != nil || user == nil {
		h.t.Fatalf("login %s: %v", name, err)
	}
	return token
}

func (h *harness) userID(name string) int64 {
	h.t.Helper()
	u, err := h.store.UserByUsername(context.Background(), name)
	if err != nil || u == nil {
		h.t.Fatalf("user %s: %v", name, err)
	}
	return u.ID
}

// expired is the live token re-minted with the same subject, session and key, already past exp.
func (h *harness) expired(token string) string {
	h.t.Helper()
	c, err := h.store.DecodeToken(token, true)
	if err != nil {
		h.t.Fatal(err)
	}
	now := time.Now().Unix()
	payload, err := json.Marshal(map[string]any{
		"fresh": false, "iat": now - 60, "jti": c.JTI + "-old", "type": "access", "sub": c.Sub, "nbf": now - 60,
		"csrf": "x", "exp": now - 30, "sid": c.SID, "iat_ms": c.IssuedM,
	})
	if err != nil {
		h.t.Fatal(err)
	}
	segment := base64.RawURLEncoding.EncodeToString
	input := segment([]byte(`{"alg":"HS256","typ":"JWT"}`)) + "." + segment(payload)
	mac := hmac.New(sha256.New, []byte(h.store.Secrets.JWTSecret))
	mac.Write([]byte(input))
	return input + "." + segment(mac.Sum(nil))
}

func (h *harness) logout(token string) {
	h.t.Helper()
	c, err := h.store.DecodeToken(token, false)
	if err != nil {
		h.t.Fatal(err)
	}
	if err := h.store.SignOut(context.Background(), c); err != nil {
		h.t.Fatal(err)
	}
}

func testCtx(t *testing.T) context.Context {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	t.Cleanup(cancel)
	return ctx
}

func (h *harness) connect(token any) (*siotest.Client, error) {
	opts := siotest.Options{Namespace: Namespace}
	if token != nil {
		opts.Auth = map[string]any{"token": token}
	}
	return siotest.Dial(testCtx(h.t), h.base, opts)
}

func (h *harness) mustConnect(token string) *siotest.Client {
	h.t.Helper()
	c, err := h.connect(token)
	if err != nil {
		h.t.Fatalf("connect: %v", err)
	}
	h.t.Cleanup(c.Disconnect)
	if _, err := c.WaitEvent(testCtx(h.t), "connected"); err != nil {
		h.t.Fatalf("connected event: %v", err)
	}
	return c
}

func refused(t *testing.T, err error) {
	t.Helper()
	var refusal *siotest.ConnectError
	if !errors.As(err, &refusal) {
		t.Fatalf("connect was not refused: %v", err)
	}
	if got, _ := json.Marshal(refusal.Data); string(got) != `{"message":"Connection rejected by server"}` {
		t.Fatalf("refusal %s", got)
	}
}

func command(t *testing.T, c *siotest.Client, payload any) map[string]any {
	t.Helper()
	if err := c.Emit("debug_command", payload); err != nil {
		t.Fatal(err)
	}
	ev, err := c.WaitEvent(testCtx(t), "debug_response")
	if err != nil {
		t.Fatal(err)
	}
	reply, ok := ev.Args[0].(map[string]any)
	if !ok {
		t.Fatalf("reply %v", ev.Args)
	}
	return reply
}

func run(t *testing.T, c *siotest.Client, hexCommand string) map[string]any {
	t.Helper()
	return command(t, c, map[string]any{"command": hexCommand})
}

func anchorOf(t *testing.T, data any) string {
	t.Helper()
	parts := strings.Fields(as[string](t, data))
	if len(parts) < 3 || strings.Join(parts[:3], " ") != "48 7E 10" {
		t.Fatalf("anchor reply %v", data)
	}
	raw, err := hex.DecodeString(strings.Join(parts[3:], ""))
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}

func TestConnectWithoutATokenIsRefused(t *testing.T) {
	h := newHarness(t)
	_, err := h.connect(nil)
	refused(t, err)
}

func TestConnectWithAGarbageTokenIsRefused(t *testing.T) {
	h := newHarness(t)
	_, err := h.connect("not-a-jwt")
	refused(t, err)
	_, err = h.connect(5)
	refused(t, err)
}

func TestConnectWithAValidAdminTokenIsAccepted(t *testing.T) {
	h := newHarness(t)
	c, err := h.connect(h.admin)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Disconnect()
	ev, err := c.WaitEvent(testCtx(t), "connected")
	if err != nil || as[map[string]any](t, ev.Args[0])["status"] != "ok" {
		t.Fatalf("connected %v %v", ev, err)
	}
}

func TestTheTokenQueryParameterIsAccepted(t *testing.T) {
	h := newHarness(t)
	c, err := siotest.Dial(testCtx(t), h.base, siotest.Options{Namespace: Namespace, Query: "token=" + h.admin})
	if err != nil {
		t.Fatal(err)
	}
	c.Disconnect()
}

func TestHMIRolesMayNotConnectOrReauth(t *testing.T) {
	h := newHarness(t)
	for _, role := range []string{"operator", "viewer"} {
		token := h.user(role, role)
		_, err := h.connect(token)
		refused(t, err)
		ws := h.mustConnect(h.admin)
		if err := ws.Emit("reauth", map[string]any{"token": token}); err != nil {
			t.Fatal(err)
		}
		ev, err := ws.WaitEvent(testCtx(t), "reauth_result")
		if err != nil {
			t.Fatal(err)
		}
		if got, _ := json.Marshal(ev.Args[0]); string(got) != `{"error":"Forbidden","success":false}` {
			t.Fatalf("%s: %s", role, got)
		}
	}
}

func TestADemotedAccountStopsWorkingOnAnAlreadyOpenSocket(t *testing.T) {
	h := newHarness(t)
	tech := h.user("tech", "engineer")
	ws := h.mustConnect(tech)
	if run(t, ws, "48")["success"] != true {
		t.Fatal("first command refused")
	}
	operator := "operator"
	if err := h.store.UpdateUser(context.Background(), h.userID("tech"), auth.UserChanges{Role: &operator}); err != nil {
		t.Fatal(err)
	}
	if run(t, ws, "48")["success"] != false {
		t.Fatal("demoted account still served")
	}
}

func TestARevokedTokenStopsWorkingOnAnAlreadyOpenSocket(t *testing.T) {
	h := newHarness(t)
	ws := h.mustConnect(h.admin)
	if run(t, ws, "48")["success"] != true {
		t.Fatal("first command refused")
	}
	h.logout(h.admin)
	reply := run(t, ws, "48")
	if reply["success"] != false || reply["error"] != "Unauthorized" {
		t.Fatalf("reply %v", reply)
	}
	if _, has := reply["data"]; has {
		t.Fatal("data leaked")
	}
}

func TestACommandOnASessionWithNoCapturedTokenIsRefused(t *testing.T) {
	h := newHarness(t)
	ws := h.mustConnect(h.admin)
	h.debug.mu.Lock()
	clear(h.debug.tokens)
	h.debug.mu.Unlock()
	if reply := run(t, ws, "48"); reply["success"] != false || reply["error"] != "Unauthorized" {
		t.Fatalf("reply %v", reply)
	}
}

func TestAnExpiredTokenKeepsAnOpenSocketWorking(t *testing.T) {
	h := newHarness(t)
	ws := h.mustConnect(h.admin)
	if run(t, ws, "48")["success"] != true {
		t.Fatal("first command refused")
	}
	h.debug.mu.Lock()
	for id := range h.debug.tokens {
		h.debug.tokens[id] = h.expired(h.admin)
	}
	h.debug.mu.Unlock()
	reply := run(t, ws, "48")
	if reply["success"] != true || anchorOf(t, reply["data"]) != anchor {
		t.Fatalf("reply %v", reply)
	}
	if run(t, ws, "41 00 00")["success"] != true {
		t.Fatal("ordinary command refused")
	}
}

func TestConnectWithAnExpiredTokenIsRefused(t *testing.T) {
	h := newHarness(t)
	_, err := h.connect(h.expired(h.admin))
	refused(t, err)
}

func TestAnExpiredTokenCannotBeInstalledByReauth(t *testing.T) {
	h := newHarness(t)
	ws := h.mustConnect(h.admin)
	if err := ws.Emit("reauth", map[string]any{"token": h.expired(h.admin)}); err != nil {
		t.Fatal(err)
	}
	ev, err := ws.WaitEvent(testCtx(t), "reauth_result")
	if err != nil {
		t.Fatal(err)
	}
	if got, _ := json.Marshal(ev.Args[0]); string(got) != `{"error":"Unauthorized","success":false}` {
		t.Fatalf("reauth %s", got)
	}
}

func TestReauthInstallsAValidTokenAndRefusesNone(t *testing.T) {
	h := newHarness(t)
	ws := h.mustConnect(h.admin)
	second, _, err := h.store.Login(context.Background(), "admin", "pw-admin")
	if err != nil {
		t.Fatal(err)
	}
	for payload, want := range map[string]any{
		second: `{"success":true}`,
		"":     `{"error":"no token","success":false}`,
	} {
		if err := ws.Emit("reauth", map[string]any{"token": payload}); err != nil {
			t.Fatal(err)
		}
		ev, err := ws.WaitEvent(testCtx(t), "reauth_result")
		if err != nil {
			t.Fatal(err)
		}
		if got, _ := json.Marshal(ev.Args[0]); string(got) != want {
			t.Fatalf("reauth %q: %s", payload, got)
		}
	}
	h.logout(h.admin)
	if run(t, ws, "41 00 00")["success"] != true {
		t.Fatal("the reauth token was not the one in use")
	}
}

func TestARenewalMovesTheSocketToTheNewToken(t *testing.T) {
	h := newHarness(t)
	ws := h.mustConnect(h.admin)
	ctx := context.Background()
	claims, err := h.store.DecodeToken(h.admin, false)
	if err != nil {
		t.Fatal(err)
	}
	sid, issued, ok, err := h.store.Rotate(ctx, claims)
	if err != nil || !ok {
		t.Fatalf("rotate %v %v", ok, err)
	}
	renewed, err := h.store.IssueToken(h.userID("admin"), sid, issued)
	if err != nil {
		t.Fatal(err)
	}
	h.store.NotifyRotated(claims.JTI, renewed)
	h.debug.mu.Lock()
	for _, token := range h.debug.tokens {
		if token != renewed {
			t.Error("socket kept the old token")
		}
	}
	h.debug.mu.Unlock()
	if run(t, ws, "41 00 00")["success"] != true {
		t.Fatal("renewed socket refused")
	}
}

func TestADeletedAccountStopsWorkingOnAnAlreadyOpenSocket(t *testing.T) {
	h := newHarness(t)
	tech := h.user("tech", "engineer")
	ws := h.mustConnect(tech)
	if run(t, ws, "48")["success"] != true {
		t.Fatal("first command refused")
	}
	if err := h.store.DeleteUser(context.Background(), h.userID("tech")); err != nil {
		t.Fatal(err)
	}
	reply := run(t, ws, "48")
	if reply["success"] != false || reply["error"] != "Unauthorized" {
		t.Fatalf("reply %v", reply)
	}
	if _, has := reply["data"]; has {
		t.Fatal("data leaked")
	}
}

func TestDisconnectDropsTheCapturedToken(t *testing.T) {
	h := newHarness(t)
	c, err := h.connect(h.admin)
	if err != nil {
		t.Fatal(err)
	}
	if h.debug.SessionCount() != 1 {
		t.Fatal("token not captured")
	}
	c.Disconnect()
	deadline := time.Now().Add(3 * time.Second)
	for h.debug.SessionCount() != 0 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if h.debug.SessionCount() != 0 {
		t.Fatal("token kept after disconnect")
	}
}

func TestANonLicenseCommandAlsoRequiresALiveToken(t *testing.T) {
	h := newHarness(t)
	ws := h.mustConnect(h.admin)
	if run(t, ws, "41 00 00")["success"] != true {
		t.Fatal("first command refused")
	}
	h.logout(h.admin)
	if run(t, ws, "41 00 00")["error"] != "Unauthorized" {
		t.Fatal("served after logout")
	}
}

func TestAnAdminCanReadTheAnchor(t *testing.T) {
	h := newHarness(t)
	reply := run(t, h.mustConnect(h.admin), "48")
	if reply["success"] != true || anchorOf(t, reply["data"]) != anchor {
		t.Fatalf("reply %v", reply)
	}
}

func TestANonAdminCanUseTheLicenseFCs(t *testing.T) {
	h := newHarness(t)
	ws := h.mustConnect(h.user("tech", "engineer"))
	for _, cmd := range []string{"48", "49 00 62" + strings.Repeat(" 00", 98), "4A"} {
		reply := run(t, ws, cmd)
		if reply["error"] == "Admin privileges required" {
			t.Fatalf("%s: %v", cmd, reply)
		}
		if cmd == "48" && (reply["success"] != true || anchorOf(t, reply["data"]) != anchor) {
			t.Fatalf("48: %v", reply)
		}
	}
}

func TestANonAdminCanStillRunOrdinaryDebugCommands(t *testing.T) {
	h := newHarness(t)
	reply := run(t, h.mustConnect(h.user("tech", "engineer")), "41 00 00")
	if reply["success"] != true || reply["data"] != "41 00 01" {
		t.Fatalf("reply %v", reply)
	}
}

func TestLicenseFCsAreAnsweredWhileTheCoreIsStopped(t *testing.T) {
	h := newHarness(t)
	h.runtime.set(false, "DEBUG:41 00 01")
	reply := run(t, h.mustConnect(h.admin), "48")
	if reply["success"] != true || !strings.HasPrefix(as[string](t, reply["data"]), "48 7E") {
		t.Fatalf("reply %v", reply)
	}
	if h.runtime.sentCount() != 0 {
		t.Fatal("a license FC reached the core")
	}
}

func TestANonLicenseCommandStillNeedsTheCore(t *testing.T) {
	h := newHarness(t)
	h.runtime.set(false, "")
	reply := run(t, h.mustConnect(h.admin), "41 00 00")
	if reply["success"] != false || reply["error"] != "Runtime not connected" {
		t.Fatalf("reply %v", reply)
	}
}

func TestTheCoreRepliesReachTheEditor(t *testing.T) {
	cases := map[string]string{
		"DEBUG:ERROR_BAD_FC":     `{"error":"ERROR_BAD_FC","success":false}`,
		"COMMAND:ERROR_TOO_LONG": `{"error":"Debug command too long; request fewer variables","success":false}`,
		"":                       `{"error":"No response from runtime","success":false}`,
		"PONG":                   `{"error":"Unexpected response format","success":false}`,
		"DEBUG:7E 00 ":           `{"data":"7E 00","success":true}`,
	}
	h := newHarness(t)
	ws := h.mustConnect(h.admin)
	for response, want := range cases {
		h.runtime.set(true, response)
		if got, _ := json.Marshal(run(t, ws, "41 00 00")); string(got) != want {
			t.Errorf("%q: %s", response, got)
		}
	}
	h.runtime.mu.Lock()
	last := h.runtime.sent[len(h.runtime.sent)-1]
	h.runtime.mu.Unlock()
	if last != "DEBUG:41 00 00\n" {
		t.Fatalf("sent %q", last)
	}
}

func TestMalformedCommandsGetThePythonErrors(t *testing.T) {
	h := newHarness(t)
	ws := h.mustConnect(h.admin)
	cases := []struct {
		payload any
		want    string
	}{
		{map[string]any{}, "Empty command"},
		{map[string]any{"command": ""}, "Empty command"},
		{map[string]any{"command": 0}, "Empty command"},
		{"41 00", "'str' object has no attribute 'get'"},
		{[]any{1}, "'list' object has no attribute 'get'"},
		{nil, "'NoneType' object has no attribute 'get'"},
		{map[string]any{"command": 72}, "'int' object has no attribute 'split'"},
		{map[string]any{"command": []any{"48"}}, "'list' object has no attribute 'split'"},
	}
	for _, tc := range cases {
		reply := command(t, ws, tc.payload)
		if reply["success"] != false || reply["error"] != tc.want {
			t.Errorf("%v: %v", tc.payload, reply)
		}
	}
}

func TestACommandWithAnAckIsAcknowledged(t *testing.T) {
	h := newHarness(t)
	ws := h.mustConnect(h.admin)
	args, err := ws.EmitWithAck(testCtx(t), "debug_command", map[string]any{"command": "41 00 00"})
	if err != nil || len(args) != 0 {
		t.Fatalf("ack %v %v", args, err)
	}
}

// as is a checked type assertion for tests.
func as[T any](t *testing.T, value any) T {
	t.Helper()
	out, ok := value.(T)
	if !ok {
		t.Fatalf("%T is not %T", value, out)
	}
	return out
}
