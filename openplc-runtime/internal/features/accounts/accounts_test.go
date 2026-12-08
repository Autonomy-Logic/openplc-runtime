// SPDX-License-Identifier: GPL-3.0-only
// Copyright (c) 2026 Autonomy®

package accounts

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	_ "modernc.org/sqlite"

	"github.com/Autonomy-Logic/openplc-runtime/openplc-runtime/internal/auth"
)

type clock struct {
	mu  sync.Mutex
	now time.Time
}

func (c *clock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *clock) Advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = c.now.Add(d)
}

type logBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *logBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *logBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

type harness struct {
	t      *testing.T
	path   string
	store  *auth.Store
	mux    *http.ServeMux
	clock  *clock
	logs   *logBuffer
	logger *slog.Logger
}

const testVersion = "v9.9.9-test"

func newHarness(t *testing.T) *harness {
	t.Helper()
	h := &harness{t: t, path: filepath.Join(t.TempDir(), "restapi.db"), clock: &clock{now: time.Now()}, logs: &logBuffer{}}
	h.logger = slog.New(slog.NewTextHandler(h.logs, nil))
	h.restart()
	if err := h.store.Boot(context.Background()); err != nil {
		t.Fatal(err)
	}
	return h
}

// restart drops every in-process handle, as a runtime restart does.
func (h *harness) restart() {
	h.t.Helper()
	if h.store != nil {
		if err := h.store.DB.Close(); err != nil {
			h.t.Fatal(err)
		}
	}
	db, err := sql.Open("sqlite", "file:"+h.path+"?_pragma=busy_timeout(5000)")
	if err != nil {
		h.t.Fatal(err)
	}
	db.SetMaxOpenConns(1)
	h.t.Cleanup(func() { db.Close() })
	h.store = &auth.Store{
		DB:      db,
		Secrets: auth.Secrets{JWTSecret: strings.Repeat("1", 64), Pepper: strings.Repeat("2", 64)},
		Logger:  h.logger, Clock: h.clock.Now,
	}
	h.mux = http.NewServeMux()
	Register(h.mux, Deps{Store: h.store, Logger: h.logger, Version: testVersion})
}

type response struct {
	*httptest.ResponseRecorder
}

func (r response) json(t *testing.T) any {
	t.Helper()
	var value any
	if err := json.Unmarshal(r.Body.Bytes(), &value); err != nil {
		t.Fatalf("body %q: %v", r.Body.String(), err)
	}
	return value
}

func (r response) object(t *testing.T) map[string]any {
	t.Helper()
	object, ok := r.json(t).(map[string]any)
	if !ok {
		t.Fatalf("body %q is not an object", r.Body.String())
	}
	return object
}

type call struct {
	method, path, token, addr string
	body                      any
	raw                       *string
}

func (h *harness) do(c call) response {
	h.t.Helper()
	var reader io.Reader = http.NoBody
	if c.raw != nil {
		reader = strings.NewReader(*c.raw)
	} else if c.body != nil {
		raw, err := json.Marshal(c.body)
		if err != nil {
			h.t.Fatal(err)
		}
		reader = bytes.NewReader(raw)
	}
	r := httptest.NewRequest(c.method, c.path, reader)
	if c.body != nil {
		r.Header.Set("Content-Type", "application/json")
	}
	if c.token != "" {
		r.Header.Set("Authorization", "Bearer "+c.token)
	}
	if c.addr != "" {
		r.RemoteAddr = c.addr + ":40000"
	}
	w := httptest.NewRecorder()
	h.mux.ServeHTTP(w, r)
	return response{w}
}

type obj = map[string]any

func (h *harness) createUser(username, password, token, role string) response {
	body := obj{"username": username, "password": password}
	if role != "" {
		body["role"] = role
	}
	return h.do(call{method: "POST", path: "/api/create-user", body: body, token: token})
}

func (h *harness) login(username, password string) response {
	return h.do(call{method: "POST", path: "/api/login", body: obj{"username": username, "password": password}})
}

func (h *harness) loginFrom(username, password, addr string) response {
	return h.do(call{method: "POST", path: "/api/login", body: obj{"username": username, "password": password}, addr: addr})
}

func (h *harness) tokenFor(username, password string) string {
	h.t.Helper()
	resp := h.login(username, password)
	if resp.Code != 200 {
		h.t.Fatalf("login %s: %d %s", username, resp.Code, resp.Body)
	}
	token, ok := resp.object(h.t)["access_token"].(string)
	if !ok {
		h.t.Fatal("no access_token")
	}
	return token
}

func (h *harness) adminToken() string {
	h.t.Helper()
	if resp := h.createUser("admin", "admin-pass", "", ""); resp.Code != 201 {
		h.t.Fatalf("bootstrap: %d %s", resp.Code, resp.Body)
	}
	return h.tokenFor("admin", "admin-pass")
}

func (h *harness) whoami(token string) response {
	return h.do(call{method: "GET", path: "/api/whoami", token: token})
}

func (h *harness) idOf(username string) int64 {
	h.t.Helper()
	u, err := h.store.UserByUsername(context.Background(), username)
	if err != nil || u == nil {
		h.t.Fatalf("no user %s: %v", username, err)
	}
	return u.ID
}

func userPath(prefix string, id int64) string { return prefix + strconv.FormatInt(id, 10) }

func (h *harness) update(id int64, body obj, token string) response {
	return h.do(call{method: "PUT", path: userPath("/api/update-user/", id), body: body, token: token})
}

func (h *harness) remove(id int64, token string) response {
	return h.do(call{method: "DELETE", path: userPath("/api/delete-user/", id), token: token})
}

func expect(t *testing.T, resp response, status int) {
	t.Helper()
	if resp.Code != status {
		t.Fatalf("status %d, want %d: %s", resp.Code, status, resp.Body)
	}
}

// --- version and capabilities ---------------------------------------------

func TestVersionAndCapabilitiesAreReachableWithoutAToken(t *testing.T) {
	h := newHarness(t)
	h.adminToken()
	caps := h.do(call{method: "GET", path: "/api/capabilities"})
	expect(t, caps, 200)
	body := caps.object(t)
	if body["runtimeVersion"] != testVersion || body["minEditorVersion"] != "4.3.5" || body["projectSnapshot"] != true ||
		body["hmi"] != true || len(body) != 4 {
		t.Fatalf("capabilities %v", body)
	}
	if caps.Header().Get("X-OpenPLC-Runtime-Version") != testVersion {
		t.Fatal("the version header is on every response")
	}
	version := h.do(call{method: "GET", path: "/api/version"})
	expect(t, version, 200)
	if version.object(t)["version"] != testVersion {
		t.Fatal(version.Body.String())
	}
}

func TestResolveVersionPrefersTheEnvironmentThenTheVersionFile(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("RUNTIME_VERSION", "")
	if got := ResolveVersion(dir); got != "dev" {
		t.Fatal(got)
	}
	if err := writeFile(filepath.Join(dir, "VERSION"), " v4.1.3\n"); err != nil {
		t.Fatal(err)
	}
	if got := ResolveVersion(dir); got != "v4.1.3" {
		t.Fatal(got)
	}
	t.Setenv("RUNTIME_VERSION", "dev")
	if got := ResolveVersion(dir); got != "v4.1.3" {
		t.Fatal(got)
	}
	t.Setenv("RUNTIME_VERSION", "v5.0.0")
	if got := ResolveVersion(dir); got != "v5.0.0" {
		t.Fatal(got)
	}
}

// --- bootstrap and create ------------------------------------------------

func TestFirstUserBootstrapsAsAdminWithoutAuth(t *testing.T) {
	h := newHarness(t)
	resp := h.createUser("admin", "admin-pass", "", "")
	expect(t, resp, 201)
	if body := resp.object(t); body["role"] != "admin" || body["msg"] != "User created" || body["id"] != float64(1) {
		t.Fatal(body)
	}
}

func TestGetUsersInfoReportsExistenceWithoutAToken(t *testing.T) {
	h := newHarness(t)
	expect(t, h.do(call{method: "GET", path: "/api/get-users-info"}), 404)
	h.createUser("admin", "admin-pass", "", "")
	resp := h.do(call{method: "GET", path: "/api/get-users-info"})
	expect(t, resp, 200)
	if resp.object(t)["msg"] != "Users found" {
		t.Fatal(resp.Body.String())
	}
	expect(t, h.do(call{method: "GET", path: "/api/get-users-info", token: "garbage"}), 200)
}

func TestCreateUserRequiresAuthOnceAUserExists(t *testing.T) {
	h := newHarness(t)
	h.adminToken()
	resp := h.createUser("bob", "bob-pass", "", "")
	expect(t, resp, 401)
	if resp.object(t)["msg"] != "Authentication required" {
		t.Fatal(resp.Body.String())
	}
}

func TestNonAdminCannotCreateUser(t *testing.T) {
	h := newHarness(t)
	admin := h.adminToken()
	expect(t, h.createUser("bob", "bob-pass", admin, "engineer"), 201)
	bob := h.tokenFor("bob", "bob-pass")
	expect(t, h.createUser("carol", "carol-pass", bob, "engineer"), 403)
}

func TestAdminCreatesUsersWithRoles(t *testing.T) {
	h := newHarness(t)
	admin := h.adminToken()
	resp := h.createUser("bob", "bob-pass", admin, "engineer")
	expect(t, resp, 201)
	if resp.object(t)["role"] != "engineer" {
		t.Fatal(resp.Body.String())
	}
	expect(t, h.createUser("x", "y", admin, "superuser"), 400)
	resp = h.createUser("carol", "carol-pass", admin, "")
	expect(t, resp, 201)
	if resp.object(t)["role"] != "engineer" {
		t.Fatal("the role defaults to engineer")
	}
	expect(t, h.createUser("bob", "other", admin, "viewer"), 409)
	expect(t, h.createUser("", "other", admin, "viewer"), 400)
	if !strings.Contains(h.logs.String(), "Account bob created with role engineer by admin") {
		t.Fatal(h.logs.String())
	}
}

func TestTheRoleUserIsRefusedWithAHint(t *testing.T) {
	h := newHarness(t)
	admin := h.adminToken()
	resp := h.createUser("new", "pw", admin, "user")
	expect(t, resp, 400)
	if msg, _ := resp.object(t)["msg"].(string); !strings.Contains(msg, "'user' is now 'engineer'") {
		t.Fatal(msg)
	}
}

func TestABodyThatIsNotJSONGetsFlasksReply(t *testing.T) {
	h := newHarness(t)
	raw := "username=admin"
	resp := h.do(call{method: "POST", path: "/api/create-user", raw: &raw})
	expect(t, resp, 415)
	if !strings.HasPrefix(resp.Header().Get("Content-Type"), "text/html") {
		t.Fatal("Werkzeug answers with an HTML page")
	}
}

func TestConcurrentBootstrapCreatesExactlyOneAdmin(t *testing.T) {
	h := newHarness(t)
	const n = 5
	codes := make([]int, n)
	var start, done sync.WaitGroup
	start.Add(1)
	for i := range n {
		done.Add(1)
		go func() {
			defer done.Done()
			start.Wait()
			codes[i] = h.createUser("racer"+strconv.Itoa(i), "race-test-pw-12", "", "").Code
		}()
	}
	start.Done()
	done.Wait()
	sort.Ints(codes)
	if codes[0] != 201 || codes[1] != 401 || codes[n-1] != 401 {
		t.Fatalf("codes %v", codes)
	}
	users, err := h.store.ListUsers(context.Background())
	if err != nil || len(users) != 1 || users[0].Role != "admin" {
		t.Fatalf("users %v %v", users, err)
	}
	var markers int
	if err := h.store.DB.QueryRow(`SELECT COUNT(*) FROM bootstrap_marker`).Scan(&markers); err != nil || markers != 1 {
		t.Fatal("the sentinel row lands with the first admin")
	}
}

func TestTheBootstrapSentinelBlocksASecondBootstrapAfterUserDeletion(t *testing.T) {
	h := newHarness(t)
	expect(t, h.createUser("founder", "pw-abcd-1234", "", ""), 201)
	if _, err := h.store.DB.Exec(`DELETE FROM users`); err != nil {
		t.Fatal(err)
	}
	expect(t, h.createUser("pretender", "pw-abcd-1234", "", ""), 401)
}

// --- login and whoami ----------------------------------------------------

func TestLoginAndWhoami(t *testing.T) {
	h := newHarness(t)
	admin := h.adminToken()
	wrong := h.login("admin", "nope")
	expect(t, wrong, 401)
	if wrong.json(t) != "Wrong username or password" {
		t.Fatal("the refusal is a bare JSON string")
	}
	resp := h.whoami(admin)
	expect(t, resp, 200)
	if body := resp.object(t); body["username"] != "admin" || body["role"] != "admin" || body["id"] == nil {
		t.Fatal(body)
	}
	expect(t, h.whoami(""), 401)
}

func TestASignInBodyThatIsNotAnObjectIsABadRequest(t *testing.T) {
	h := newHarness(t)
	h.adminToken()
	expect(t, h.do(call{method: "POST", path: "/api/login", body: []string{"admin", "admin-pass"}}), 400)
	expect(t, h.do(call{method: "POST", path: "/api/login", body: obj{"username": "admin", "password": 1}}), 401)
}

func TestGetUsersInfoWithATokenListsRoles(t *testing.T) {
	h := newHarness(t)
	admin := h.adminToken()
	h.createUser("bob", "bob-pass", admin, "engineer")
	resp := h.do(call{method: "GET", path: "/api/get-users-info", token: admin})
	expect(t, resp, 200)
	list, ok := resp.json(t).([]any)
	if !ok || len(list) != 2 {
		t.Fatal(resp.Body.String())
	}
	roles := map[string]any{}
	for _, item := range list {
		if u, ok := item.(map[string]any); ok {
			if name, ok := u["username"].(string); ok {
				roles[name] = u["role"]
			}
		}
	}
	if roles["admin"] != "admin" || roles["bob"] != "engineer" {
		t.Fatal(roles)
	}
	one := h.do(call{method: "GET", path: userPath("/api/get-user-info/", h.idOf("bob")), token: admin})
	expect(t, one, 200)
	if one.object(t)["username"] != "bob" {
		t.Fatal(one.Body.String())
	}
	expect(t, h.do(call{method: "GET", path: "/api/get-user-info/9999", token: admin}), 404)
	expect(t, h.do(call{method: "GET", path: "/api/get-user-info/abc", token: admin}), 404)
}

// --- update-user -----------------------------------------------------------

func TestUpdateUserRenames(t *testing.T) {
	h := newHarness(t)
	admin := h.adminToken()
	h.createUser("bob", "bob-pass", admin, "engineer")
	bob := h.idOf("bob")
	resp := h.update(bob, obj{"username": "bobby"}, admin)
	expect(t, resp, 200)
	user, _ := resp.object(t)["user"].(map[string]any)
	if user["username"] != "bobby" {
		t.Fatal(resp.Body.String())
	}
	expect(t, h.update(bob, obj{"username": "admin"}, admin), 409)
	expect(t, h.update(h.idOf("admin"), obj{"username": "   "}, admin), 400)
	expect(t, h.update(h.idOf("admin"), obj{}, admin), 400)
	expect(t, h.update(9999, obj{"username": "x"}, admin), 404)
}

func TestUpdateUserPasswords(t *testing.T) {
	h := newHarness(t)
	admin := h.adminToken()
	h.createUser("bob", "bob-pass", admin, "engineer")
	expect(t, h.update(h.idOf("bob"), obj{"password": "new-pass"}, admin), 200)
	expect(t, h.login("bob", "new-pass"), 200)
	expect(t, h.whoami(admin), 200)
	me := h.idOf("admin")
	expect(t, h.update(me, obj{"password": "new-pass"}, admin), 400)
	expect(t, h.update(me, obj{"password": "", "current_password": "admin-pass"}, admin), 400)
	h.clock.Advance(time.Minute)
	expect(t, h.update(me, obj{"password": "new-pass", "current_password": "admin-pass"}, admin), 200)
	expect(t, h.whoami(admin), 401)
	expect(t, h.login("admin", "new-pass"), 200)
}

func TestAWrongCurrentPasswordIsRefusedAndThrottled(t *testing.T) {
	h := newHarness(t)
	admin := h.adminToken()
	h.createUser("op", "op-pass", admin, "operator")
	op := h.tokenFor("op", "op-pass")
	me := h.idOf("op")
	body := obj{"password": "new", "current_password": "guess"}
	expect(t, h.update(me, body, op), 403)
	held := h.update(me, body, op)
	expect(t, held, 429)
	if wait, err := strconv.Atoi(held.Header().Get("Retry-After")); err != nil || wait < 1 || wait > 5 {
		t.Fatal(held.Header())
	}
}

func TestUpdateUserAuthorizationAndRoles(t *testing.T) {
	h := newHarness(t)
	admin := h.adminToken()
	h.createUser("bob", "bob-pass", admin, "engineer")
	h.createUser("carol", "carol-pass", admin, "engineer")
	bob := h.tokenFor("bob", "bob-pass")
	expect(t, h.update(h.idOf("carol"), obj{"username": "x"}, bob), 403)
	expect(t, h.update(h.idOf("bob"), obj{"role": "admin"}, bob), 403)
	expect(t, h.update(h.idOf("bob"), obj{"username": "bobby"}, bob), 200)
	expect(t, h.update(h.idOf("admin"), obj{"role": "engineer"}, admin), 409)
	expect(t, h.update(h.idOf("carol"), obj{"role": "root"}, admin), 400)
	resp := h.update(h.idOf("bobby"), obj{"role": "admin"}, admin)
	expect(t, resp, 200)
	if user, _ := resp.object(t)["user"].(map[string]any); user["role"] != "admin" {
		t.Fatal(resp.Body.String())
	}
	expect(t, h.update(h.idOf("admin"), obj{"role": "engineer"}, admin), 200)
}

// --- delete-user -----------------------------------------------------------

func TestDeleteUser(t *testing.T) {
	h := newHarness(t)
	admin := h.adminToken()
	h.createUser("bob", "bob-pass", admin, "engineer")
	h.createUser("carol", "carol-pass", admin, "engineer")
	bob := h.tokenFor("bob", "bob-pass")
	expect(t, h.remove(h.idOf("carol"), bob), 403)
	expect(t, h.remove(h.idOf("admin"), admin), 403)
	resp := h.remove(h.idOf("bob"), admin)
	expect(t, resp, 200)
	if resp.object(t)["msg"] != "User bob deleted successfully" {
		t.Fatal(resp.Body.String())
	}
	expect(t, h.login("bob", "bob-pass"), 401)
	expect(t, h.remove(9999, admin), 404)
}

func TestAccountIDsAreNeverReused(t *testing.T) {
	h := newHarness(t)
	admin := h.adminToken()
	h.createUser("eng", "p", admin, "engineer")
	old := h.idOf("eng")
	stale := h.tokenFor("eng", "p")
	expect(t, h.remove(old, admin), 200)
	h.createUser("other", "p", admin, "admin")
	if h.idOf("other") <= old {
		t.Fatal("ids must grow")
	}
	expect(t, h.whoami(stale), 401)
}
