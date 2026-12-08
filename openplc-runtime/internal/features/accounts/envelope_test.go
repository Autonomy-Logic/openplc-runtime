// SPDX-License-Identifier: GPL-3.0-only
// Copyright (c) 2026 Autonomy®

package accounts

import (
	"context"
	"os"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Autonomy-Logic/openplc-runtime/openplc-runtime/internal/auth"
)

func writeFile(path, content string) error { return os.WriteFile(path, []byte(content), 0o644) }

var roles = []string{"admin", "engineer", "operator", "viewer"}

func passwordOf(role string) string { return role + "-pass" }

// tokens bootstraps the admin and returns a token per role, as the tokens fixture of
// test_security_envelope.py.
func (h *harness) tokens() map[string]string {
	h.t.Helper()
	out := map[string]string{"admin": h.adminToken()}
	for _, role := range roles[1:] {
		expect(h.t, h.createUser(role, passwordOf(role), out["admin"], role), 201)
		out[role] = h.tokenFor(role, passwordOf(role))
	}
	return out
}

func TestEachRoleReachesOnlyItsAccountEndpoints(t *testing.T) {
	engineering := map[string]bool{"admin": true, "engineer": true}
	everyone := map[string]bool{"admin": true, "engineer": true, "operator": true, "viewer": true}
	adminOnly := map[string]bool{"admin": true}
	endpoints := []struct {
		name    string
		allowed map[string]bool
		send    func(h *harness, role, token string) response
	}{
		{"whoami", everyone, func(h *harness, _, token string) response { return h.whoami(token) }},
		{"get-users-info", engineering, func(h *harness, _, token string) response {
			return h.do(call{method: "GET", path: "/api/get-users-info", token: token})
		}},
		{"get-user-info", engineering, func(h *harness, _, token string) response {
			return h.do(call{method: "GET", path: userPath("/api/get-user-info/", h.idOf("admin")), token: token})
		}},
		{"rename self", engineering, func(h *harness, role, token string) response {
			return h.update(h.idOf(role), obj{"username": "renamed-" + role}, token)
		}},
		{"reset the admin password", adminOnly, func(h *harness, _, token string) response {
			return h.update(h.idOf("admin"), obj{"password": "x"}, token)
		}},
		{"create-user", adminOnly, func(h *harness, _, token string) response {
			return h.createUser("x", "y", token, "")
		}},
	}
	for _, endpoint := range endpoints {
		t.Run(endpoint.name, func(t *testing.T) {
			h := newHarness(t)
			tokens := h.tokens()
			for _, role := range []string{"viewer", "operator", "engineer", "admin"} {
				resp := endpoint.send(h, role, tokens[role])
				if endpoint.allowed[role] && resp.Code == 403 {
					t.Errorf("%s refused: %s", role, resp.Body)
				}
				if !endpoint.allowed[role] && resp.Code != 403 {
					t.Errorf("%s got %d, want 403", role, resp.Code)
				}
			}
		})
	}
}

func TestEveryRoleChangesItsOwnPasswordWhichEndsItsSessions(t *testing.T) {
	h := newHarness(t)
	tokens := h.tokens()
	for _, role := range roles {
		other := h.tokenFor(role, passwordOf(role))
		h.clock.Advance(time.Millisecond)
		resp := h.update(h.idOf(role), obj{"password": "changed", "current_password": passwordOf(role)}, tokens[role])
		expect(t, resp, 200)
		h.clock.Advance(time.Millisecond)
		expect(t, h.whoami(other), 401)
		expect(t, h.login(role, "changed"), 200)
	}
}

func TestHMIRolesMayNotDeleteAccounts(t *testing.T) {
	h := newHarness(t)
	tokens := h.tokens()
	for _, role := range []string{"operator", "viewer"} {
		expect(t, h.remove(h.idOf("engineer"), tokens[role]), 403)
	}
}

func TestRenewalRotatesAndAReusedTokenEndsTheSession(t *testing.T) {
	h := newHarness(t)
	admin := h.adminToken()
	var rotated []string
	h.store.OnRotation(func(old, renewed string) { rotated = append(rotated, old, renewed) })
	first := h.do(call{method: "POST", path: "/api/renew", token: admin})
	expect(t, first, 200)
	renewed, ok := first.object(t)["access_token"].(string)
	if !ok {
		t.Fatal(first.Body.String())
	}
	presented, err := h.store.ParseToken(admin)
	if err != nil {
		t.Fatal(err)
	}
	if len(rotated) != 2 || rotated[0] != presented.JTI || rotated[1] != renewed {
		t.Fatalf("the rotation listeners get the old jti and the new token: %v", rotated)
	}
	expect(t, h.whoami(renewed), 200)
	expect(t, h.whoami(admin), 401)
	expect(t, h.whoami(renewed), 200)
	again := h.do(call{method: "POST", path: "/api/renew", token: admin})
	expect(t, again, 401)

	h.clock.Advance(auth.RotationGrace + time.Second)
	expect(t, h.whoami(admin), 401)
	expect(t, h.whoami(renewed), 401)
}

func TestAlreadyRenewedTokenGetsItsOwnMessage(t *testing.T) {
	h := newHarness(t)
	admin := h.adminToken()
	claims, err := h.store.ParseToken(admin)
	if err != nil {
		t.Fatal(err)
	}
	user, err := h.store.UserByUsername(context.Background(), "admin")
	if err != nil {
		t.Fatal(err)
	}
	svc := &Service{Store: h.store, Logger: h.logger}
	if reply := svc.Renew(context.Background(), user, claims); reply.Status != 200 {
		t.Fatalf("%+v", reply)
	}
	reply := svc.Renew(context.Background(), user, claims)
	body, ok := reply.Body.(map[string]string)
	if reply.Status != 401 || !ok || body["msg"] != "This token was already renewed" {
		t.Fatalf("%+v", reply)
	}
}

func TestRenewalKeepsTheSessionAndRole(t *testing.T) {
	h := newHarness(t)
	tokens := h.tokens()
	resp := h.do(call{method: "POST", path: "/api/renew", token: tokens["operator"]})
	expect(t, resp, 200)
	renewed, _ := resp.object(t)["access_token"].(string)
	before, err := h.store.ParseToken(tokens["operator"])
	if err != nil {
		t.Fatal(err)
	}
	after, err := h.store.ParseToken(renewed)
	if err != nil || after.SID != before.SID {
		t.Fatal("a renewal keeps the session")
	}
	if h.whoami(renewed).object(t)["role"] != "operator" {
		t.Fatal("a renewal keeps the role")
	}
}

func TestARenewalPurgesExpiredRevocations(t *testing.T) {
	h := newHarness(t)
	admin := h.adminToken()
	if _, err := h.store.DB.Exec(`INSERT INTO revoked_tokens VALUES ('old', 'gone', 1.0, 2.0, 'rotated')`); err != nil {
		t.Fatal(err)
	}
	expect(t, h.do(call{method: "POST", path: "/api/renew", token: admin}), 200)
	var n int
	if err := h.store.DB.QueryRow(`SELECT COUNT(*) FROM revoked_tokens WHERE jti = 'old'`).Scan(&n); err != nil || n != 0 {
		t.Fatal("expired revocations are purged")
	}
}

func TestSigningOutEndsOnlyThatSessionAndSurvivesARestart(t *testing.T) {
	h := newHarness(t)
	admin := h.adminToken()
	other := h.tokenFor("admin", "admin-pass")
	resp := h.do(call{method: "POST", path: "/api/logout", token: admin})
	expect(t, resp, 200)
	if resp.object(t)["msg"] != "User logged out successfully" {
		t.Fatal(resp.Body.String())
	}
	h.restart()
	expect(t, h.whoami(admin), 401)
	expect(t, h.whoami(other), 200)
}

func TestAnAccountChangeEndsEverySessionOfTheAccount(t *testing.T) {
	for _, change := range []string{"password", "role", "delete"} {
		t.Run(change, func(t *testing.T) {
			h := newHarness(t)
			tokens := h.tokens()
			second := h.tokenFor("operator", passwordOf("operator"))
			target := h.idOf("operator")
			h.clock.Advance(time.Millisecond)
			var resp response
			switch change {
			case "password":
				resp = h.update(target, obj{"password": "new"}, tokens["admin"])
			case "role":
				resp = h.update(target, obj{"role": "viewer"}, tokens["admin"])
			default:
				resp = h.remove(target, tokens["admin"])
			}
			expect(t, resp, 200)
			h.clock.Advance(time.Millisecond)
			h.restart()
			expect(t, h.whoami(tokens["operator"]), 401)
			expect(t, h.whoami(second), 401)
			expect(t, h.whoami(tokens["engineer"]), 200)
			if change == "role" {
				fresh := h.tokenFor("operator", passwordOf("operator"))
				if h.whoami(fresh).object(t)["role"] != "viewer" {
					t.Fatal("the new role is in force")
				}
			}
		})
	}
}

func TestFailedSignInsAreThrottledWithAGrowingDelay(t *testing.T) {
	h := newHarness(t)
	h.adminToken()
	expect(t, h.login("admin", "wrong"), 401)
	held := h.login("admin", "admin-pass")
	expect(t, held, 429)
	if wait, err := strconv.Atoi(held.Header().Get("Retry-After")); err != nil || wait < 1 || wait > 5 {
		t.Fatal(held.Header())
	}
	if held.object(t)["msg"] != "Too many failed attempts. Try again in 5 s." {
		t.Fatal(held.Body.String())
	}
}

func TestFailuresForManyUsernamesFromOneAddressAreThrottledTogether(t *testing.T) {
	h := newHarness(t)
	h.adminToken()
	for n, delay := range []int{5, 10, 20, 40} {
		expect(t, h.loginFrom("user"+strconv.Itoa(n), "wrong", "10.6.6.6"), 401)
		held := h.loginFrom("next"+strconv.Itoa(n), "wrong", "10.6.6.6")
		expect(t, held, 429)
		if held.Header().Get("Retry-After") != strconv.Itoa(delay) {
			t.Fatalf("Retry-After %s, want %d", held.Header().Get("Retry-After"), delay)
		}
		h.clock.Advance(time.Duration(delay) * time.Second)
	}
}

func TestTheSameUsernameFromTwoAddressesIsThrottledIndependently(t *testing.T) {
	h := newHarness(t)
	h.adminToken()
	expect(t, h.loginFrom("admin", "wrong", "10.0.0.1"), 401)
	expect(t, h.loginFrom("admin", "admin-pass", "10.0.0.1"), 429)
	expect(t, h.loginFrom("admin", "admin-pass", "10.0.0.2"), 200)
	expect(t, h.loginFrom("admin", "wrong", "10.0.0.2"), 401)
	for _, address := range []string{"10.0.0.1", "10.0.0.2"} {
		if wait, err := h.store.ThrottleWait(context.Background(), auth.ThrottleKey(address), h.store.NowSeconds()); err != nil || wait != 5 {
			t.Fatalf("%s waits %d", address, wait)
		}
	}
}

func TestASuccessfulSignInKeepsTheAddressCounter(t *testing.T) {
	h := newHarness(t)
	h.adminToken()
	expect(t, h.loginFrom("admin", "wrong", "10.0.0.1"), 401)
	h.clock.Advance(5 * time.Second)
	expect(t, h.loginFrom("admin", "admin-pass", "10.0.0.1"), 200)
	expect(t, h.loginFrom("admin", "wrong", "10.0.0.1"), 401)
	if wait, err := h.store.ThrottleWait(context.Background(), auth.ThrottleKey("10.0.0.1"), h.store.NowSeconds()); err != nil || wait != 10 {
		t.Fatalf("wait %d", wait)
	}
}

func TestFailuresFromOneAddressNeverDelayASignInFromAnother(t *testing.T) {
	h := newHarness(t)
	h.adminToken()
	end := h.clock.Now().Add(2 * time.Hour)
	failures, last := 0, ""
	for h.clock.Now().Before(end) {
		expect(t, h.loginFrom("admin", "wrong", "10.6.6.6"), 401)
		failures++
		early := h.loginFrom("admin", "admin-pass", "10.6.6.6")
		expect(t, early, 429)
		expect(t, h.loginFrom("admin", "admin-pass", "10.0.0.5"), 200)
		last = early.Header().Get("Retry-After")
		wait, err := strconv.Atoi(last)
		if err != nil {
			t.Fatal(err)
		}
		h.clock.Advance(time.Duration(wait) * time.Second)
	}
	if failures < 20 || last != "300" {
		t.Fatalf("%d failures, last wait %s", failures, last)
	}
}

func TestConcurrentWrongPasswordsAreHeldOneAtATime(t *testing.T) {
	h := newHarness(t)
	h.adminToken()
	const n = 6
	codes := make([]int, n)
	var wg sync.WaitGroup
	for i := range n {
		wg.Add(1)
		go func() {
			defer wg.Done()
			codes[i] = h.login("admin", "bad"+strconv.Itoa(i)).Code
		}()
	}
	wg.Wait()
	sort.Ints(codes)
	if codes[0] != 401 || codes[1] != 429 || codes[n-1] != 429 {
		t.Fatalf("codes %v", codes)
	}
}

func TestRoleChangesSessionEndsAndThrottledSignInsAreLogged(t *testing.T) {
	h := newHarness(t)
	tokens := h.tokens()
	h.update(h.idOf("operator"), obj{"role": "viewer"}, tokens["admin"])
	h.login("engineer", "wrong")
	h.login("engineer", passwordOf("engineer"))
	h.do(call{method: "GET", path: "/api/get-users-info", token: tokens["viewer"]})
	logs := h.logs.String()
	for _, want := range []string{
		"Role of account operator changed from operator to viewer by admin",
		"Every session of account",
		"Throttled a sign-in for engineer",
		"Refused get-users-info for role viewer",
	} {
		if !strings.Contains(logs, want) {
			t.Errorf("missing log %q", want)
		}
	}
}

func TestTheRepairedAccountCanUseAdminEndpoints(t *testing.T) {
	h := newHarness(t)
	if _, err := h.store.CreateUser(context.Background(), "op", "pass-for-op", "engineer"); err != nil {
		t.Fatal(err)
	}
	token := h.tokenFor("op", "pass-for-op")
	expect(t, h.createUser("new-admin", "pw", token, "admin"), 403)
	expect(t, h.update(h.idOf("op"), obj{"role": "admin"}, token), 403)
	if ok, err := h.store.RepairMissingAdmin(context.Background()); !ok || err != nil {
		t.Fatal("the lone account must be promoted")
	}
	fresh := h.tokenFor("op", "pass-for-op")
	if h.whoami(fresh).object(t)["role"] != "admin" {
		t.Fatal("the promotion is in force")
	}
	expect(t, h.createUser("second", "pw", fresh, "engineer"), 201)
}

func TestBootstrapStillProducesAnAdminAfterTheRepairRuns(t *testing.T) {
	h := newHarness(t)
	if ok, err := h.store.RepairMissingAdmin(context.Background()); ok || err != nil {
		t.Fatal("nothing to repair")
	}
	resp := h.createUser("first", "first-pass", "", "")
	expect(t, resp, 201)
	if resp.object(t)["role"] != "admin" {
		t.Fatal(resp.Body.String())
	}
}
