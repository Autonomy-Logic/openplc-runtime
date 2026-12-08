// SPDX-License-Identifier: GPL-3.0-only
// Copyright (c) 2026 Autonomy®

package auth

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"log/slog"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	_ "modernc.org/sqlite"
)

type fakeClock struct {
	mu  sync.Mutex
	now time.Time
}

func (c *fakeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *fakeClock) Advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = c.now.Add(d)
}

type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

type fixture struct {
	store *Store
	clock *fakeClock
	logs  *syncBuffer
	path  string
}

func openDB(t *testing.T, path string) *sql.DB {
	t.Helper()
	db, err := sql.Open("sqlite", "file:"+path+"?_pragma=busy_timeout(5000)")
	if err != nil {
		t.Fatal(err)
	}
	db.SetMaxOpenConns(1)
	t.Cleanup(func() { db.Close() })
	return db
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	path := filepath.Join(t.TempDir(), "restapi.db")
	f := &fixture{clock: &fakeClock{now: time.Now()}, logs: &syncBuffer{}, path: path}
	f.store = &Store{
		DB:      openDB(t, path),
		Secrets: Secrets{JWTSecret: strings.Repeat("b", 64), Pepper: strings.Repeat("a", 64)},
		Logger:  slog.New(slog.NewTextHandler(f.logs, nil)),
		Clock:   f.clock.Now,
	}
	if err := f.store.Boot(context.Background()); err != nil {
		t.Fatal(err)
	}
	return f
}

func (f *fixture) exec(t *testing.T, statements ...string) {
	t.Helper()
	for _, stmt := range statements {
		if _, err := f.store.DB.Exec(stmt); err != nil {
			t.Fatalf("%s: %v", stmt, err)
		}
	}
}

func (f *fixture) roles(t *testing.T) map[string]string {
	t.Helper()
	users, err := f.store.ListUsers(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	roles := map[string]string{}
	for _, u := range users {
		roles[u.Username] = u.Role
	}
	return roles
}

func mustCreate(t *testing.T, s *Store, username, password, role string) int64 {
	t.Helper()
	id, err := s.CreateUser(context.Background(), username, password, role)
	if err != nil {
		t.Fatal(err)
	}
	return id
}

func TestHashPasswordIsWerkzeugCompatible(t *testing.T) {
	hash, err := HashPassword("secret", "pepper")
	if err != nil || !strings.HasPrefix(hash, "pbkdf2:sha256:600000$") {
		t.Fatalf("unexpected hash %q %v", hash, err)
	}
	if salt := strings.Split(hash, "$")[1]; len(salt) != 16 || strings.Trim(salt, saltChars) != "" {
		t.Fatalf("salt %q is not 16 Werkzeug salt characters", salt)
	}
	if !CheckPassword(hash, "secret", "pepper") {
		t.Fatal("the hash must verify")
	}
	if CheckPassword(hash, "secret", "other") {
		t.Fatal("the pepper must be part of the hash")
	}
	if CheckPassword("scrypt:32768:8:1$x$y", "secret", "pepper") {
		t.Fatal("an unreadable hash must not verify")
	}
}

// The shared vector of tests/pytest/restapi/test_bootloader_auth_vector.py.
const (
	vectorHash  = "pbkdf2:sha256:600000$WCXqtZujfdFXqzAB$4be2d44037a7d62f2483d1a189bd2dacb66871b323871f185a73a8e2d3230611"
	vectorToken = "eyJhbGciOiJIUzI1NiIsInR5cCI6IkpXVCJ9." +
		"eyJmcmVzaCI6ZmFsc2UsImlhdCI6MTc4ODQ2NTIwMCwianRpIjoiNWYwNjVlOTctM2M2NC00" +
		"ZGU0LWFlYmYtMDMyZjdjNDM5M2M3IiwidHlwZSI6ImFjY2VzcyIsInN1YiI6IjciLCJuYmYi" +
		"OjE3ODg0NjUyMDAsImNzcmYiOiJjMThiMDFiMy05NmVjLTQwZDQtYjJmZS1jNjVhYTNiZjUx" +
		"NTciLCJleHAiOjE3ODg0NjYxMDB9." +
		"xM9AVtdXVFd5mU6gWm842aHwVQpYybL4A3EMyEWSLjc"
)

func TestTheBootloaderVectorStillVerifies(t *testing.T) {
	pepper := strings.Repeat("a", 64)
	if !CheckPassword(vectorHash, "correct horse battery staple", pepper) {
		t.Fatal("the vector hash must verify with the pepper appended")
	}
	if ok, _ := VerifyPassword(vectorHash, pepper+"correct horse battery staple", ""); ok {
		t.Fatal("the pepper is appended, not prepended")
	}
	store := &Store{Secrets: Secrets{JWTSecret: strings.Repeat("b", 64)}, Clock: func() time.Time { return time.Unix(1788465300, 0) }}
	claims, err := store.DecodeToken(vectorToken, false)
	if err != nil || claims.Sub != "7" || claims.Type != "access" || claims.CSRF == "" {
		t.Fatalf("the vector token must verify: %+v %v", claims, err)
	}
	store.Clock = func() time.Time { return time.Unix(1788466100, 0) }
	if _, err := store.DecodeToken(vectorToken, false); !IsExpired(err) {
		t.Fatalf("at exp the token is expired, got %v", err)
	}
	if _, err := store.DecodeToken(vectorToken, true); err != nil {
		t.Fatalf("allow_expired must skip exp: %v", err)
	}
	other := &Store{Secrets: Secrets{JWTSecret: strings.Repeat("c", 64)}}
	var refusal *Refusal
	if _, err := other.DecodeToken(vectorToken, true); !errors.As(err, &refusal) || refusal.Status != 422 ||
		refusal.Message != "Signature verification failed" {
		t.Fatalf("another secret must be refused, got %v", err)
	}
}

func TestIssuedTokensHaveTheFlaskJWTExtendedShape(t *testing.T) {
	f := newFixture(t)
	token, err := f.store.IssueToken(7, "the-sid", 1234)
	if err != nil {
		t.Fatal(err)
	}
	parts := strings.Split(token, ".")
	if parts[0] != "eyJhbGciOiJIUzI1NiIsInR5cCI6IkpXVCJ9" {
		t.Fatalf("header %s differs from PyJWT's", parts[0])
	}
	raw, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		t.Fatal(err)
	}
	var keys []string
	decoder := json.NewDecoder(bytes.NewReader(raw))
	if _, err := decoder.Token(); err != nil {
		t.Fatal(err)
	}
	for decoder.More() {
		key, err := decoder.Token()
		if err != nil {
			t.Fatal(err)
		}
		name, ok := key.(string)
		if !ok {
			t.Fatalf("key %v", key)
		}
		keys = append(keys, name)
		var skip any
		if err := decoder.Decode(&skip); err != nil {
			t.Fatal(err)
		}
	}
	if got := strings.Join(keys, ","); got != "fresh,iat,jti,type,sub,nbf,csrf,exp,sid,iat_ms" {
		t.Fatalf("claims %s", got)
	}
	claims, err := f.store.ParseToken(token)
	if err != nil || claims.Exp-claims.IAT != 900 || claims.SID != "the-sid" || claims.IssuedM != 1234 || claims.Sub != "7" {
		t.Fatalf("claims %+v %v", claims, err)
	}
}

func TestMalformedTokensGetThePyJWTReplies(t *testing.T) {
	f := newFixture(t)
	good, err := f.store.IssueToken(1, "sid", 1)
	if err != nil {
		t.Fatal(err)
	}
	parts := strings.Split(good, ".")
	sign := func(header, payload string) string {
		input := segment([]byte(header)) + "." + segment([]byte(payload))
		return input + "." + segment(f.store.mac(input))
	}
	now := f.clock.Now().Unix()
	cases := []struct {
		token   string
		status  int
		message string
	}{
		{"abc", 422, "Not enough segments"},
		{good + "x", 422, "Signature verification failed"},
		{good + "xx", 422, "Invalid crypto padding"},
		{parts[0] + "." + parts[1] + "." + segment([]byte("wrong-signature-of-32-bytes-long")), 422, "Signature verification failed"},
		{sign(`{"alg":"none"}`, `{"sub":"1"}`), 422, "The specified alg value is not allowed"},
		{sign(`{"typ":"JWT"}`, `{"sub":"1"}`), 422, "Algorithm not specified"},
		{sign(`{"alg":"HS256"}`, `{"type":"access"}`), 422, "Missing claim: sub"},
		{sign(`{"alg":"HS256"}`, `{"sub":1}`), 422, "Subject must be a string"},
		{sign(`{"alg":"HS256"}`, `{"sub":"1","exp":1}`), 401, "Token has expired"},
		{sign(`{"alg":"HS256"}`, `{"sub":"1","nbf":`+jsonInt(now+100)+`}`), 422, "The token is not yet valid (nbf)"},
		{sign(`{"alg":"HS256"}`, `{"sub":"1","type":"refresh"}`), 422, "Only non-refresh tokens are allowed"},
		{sign(`{"alg":"HS256"}`, `[1]`), 422, "Invalid payload string: must be a json object"},
	}
	for _, c := range cases {
		_, err := f.store.ParseToken(c.token)
		var refusal *Refusal
		if !errors.As(err, &refusal) || refusal.Status != c.status || refusal.Message != c.message {
			t.Errorf("%s: got %v, want %d %s", c.token, err, c.status, c.message)
		}
	}
}

func jsonInt(n int64) string { return strconv.FormatInt(n, 10) }

func TestTheAuthorizationHeaderIsParsedLikeFlaskJWTExtended(t *testing.T) {
	cases := []struct {
		header, token string
		missing       bool
		status        int
		message       string
	}{
		{"", "", true, 401, "Missing Authorization Header"},
		{"Basic abc", "", true, 401, "Missing 'Bearer' type in 'Authorization' header. Expected 'Authorization: Bearer <JWT>'"},
		{"Bearer a b", "", false, 422, "Bad Authorization header. Expected 'Authorization: Bearer <JWT>'"},
		{"Bearer tok", "tok", false, 0, ""},
		{"Basic x, Bearer tok", "tok", false, 0, ""},
	}
	for _, c := range cases {
		token, missing, refusal := ParseAuthorization(c.header)
		if token != c.token || missing != c.missing || (refusal == nil) != (c.status == 0) ||
			(refusal != nil && (refusal.Status != c.status || refusal.Message != c.message)) {
			t.Errorf("%q: got %q %v %+v", c.header, token, missing, refusal)
		}
	}
}

func TestLoginIssuesATokenThatVerifies(t *testing.T) {
	ctx := context.Background()
	f := newFixture(t)
	mustCreate(t, f.store, "admin", "Rt-2026!xY", "admin")
	if _, user, _ := f.store.Login(ctx, "admin", "wrong"); user != nil {
		t.Fatal("a wrong password must not sign in")
	}
	token, user, err := f.store.Login(ctx, "admin", "Rt-2026!xY")
	if err != nil || user == nil {
		t.Fatalf("sign-in failed: %v", err)
	}
	if got, _, err := f.store.Verify(ctx, token); err != nil || got.Username != "admin" {
		t.Fatalf("the token must verify: %v", err)
	}
	if _, _, err := f.store.Verify(ctx, token+"x"); err == nil {
		t.Fatal("a tampered token must be refused")
	}
	f.exec(t, `UPDATE auth_sessions SET revoked_at = 1`)
	var refusal *Refusal
	if _, _, err := f.store.Verify(ctx, token); !errors.As(err, &refusal) || refusal.Message != "Token has been revoked" {
		t.Fatalf("an ended session must refuse its token, got %v", err)
	}
}

func TestThrottleDelayDoublesFromFiveSecondsUpToFiveMinutes(t *testing.T) {
	var got []float64
	for n := int64(1); n <= 8; n++ {
		got = append(got, ThrottleDelay(n))
	}
	want := []float64{5, 10, 20, 40, 80, 160, 300, 300}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("delays %v, want %v", got, want)
		}
	}
}

func wait(t *testing.T, s *Store, key string, at float64) int {
	t.Helper()
	n, err := s.ThrottleWait(context.Background(), key, at)
	if err != nil {
		t.Fatal(err)
	}
	return n
}

func fail(t *testing.T, s *Store, key string, at float64) {
	t.Helper()
	if err := s.RecordFailure(context.Background(), key, at); err != nil {
		t.Fatal(err)
	}
}

func TestThrottleIsKeyedByClientAddressOnly(t *testing.T) {
	s := newFixture(t).store
	key := ThrottleKey("10.0.0.1")
	if key != "addr:10.0.0.1" {
		t.Fatal(key)
	}
	fail(t, s, key, 1000)
	if wait(t, s, key, 1001) != 4 || wait(t, s, ThrottleKey("10.0.0.2"), 1001) != 0 || wait(t, s, ThrottleKey(""), 1001) != 0 {
		t.Fatal("a failure delays only its own address")
	}
	fail(t, s, key, 1006)
	if wait(t, s, key, 1006) != 10 {
		t.Fatal("the second failure waits 10 s")
	}
	later := 1006 + ThrottleForget + 1
	fail(t, s, key, later)
	if wait(t, s, key, later) != int(ThrottleFirstDelay) {
		t.Fatal("a counter idle for an hour starts again")
	}
}

func TestUnknownAddressesShareOneCounter(t *testing.T) {
	s := newFixture(t).store
	if ThrottleKey("") != "addr:unknown" {
		t.Fatal(ThrottleKey(""))
	}
	fail(t, s, ThrottleKey(""), 1000)
	if wait(t, s, ThrottleKey(""), 1001) != 4 || wait(t, s, ThrottleKey("10.0.0.1"), 1001) != 0 {
		t.Fatal("unknown addresses share one counter")
	}
}

func signIn(t *testing.T, f *fixture) (string, *Claims) {
	t.Helper()
	token, user, err := f.store.Login(context.Background(), "admin", "admin-pass")
	if err != nil || user == nil {
		t.Fatalf("sign-in failed: %v", err)
	}
	claims, err := f.store.ParseToken(token)
	if err != nil {
		t.Fatal(err)
	}
	return token, claims
}

func TestATokenRenewedTwiceGivesOneSuccessor(t *testing.T) {
	f := newFixture(t)
	mustCreate(t, f.store, "admin", "admin-pass", "admin")
	_, claims := signIn(t, f)
	ctx := context.Background()
	if _, _, ok, err := f.store.Rotate(ctx, claims); !ok || err != nil {
		t.Fatalf("first rotation failed: %v", err)
	}
	if _, _, ok, err := f.store.Rotate(ctx, claims); ok || err != nil {
		t.Fatalf("second rotation must give no successor: %v", err)
	}
}

func TestAReusedRotatedTokenEndsTheSessionAfterTheGrace(t *testing.T) {
	f := newFixture(t)
	mustCreate(t, f.store, "admin", "admin-pass", "admin")
	ctx := context.Background()
	token, claims := signIn(t, f)
	var got []string
	f.store.OnRotation(func(old, renewed string) { got = append(got, old, renewed) })
	sid, issued, _, err := f.store.Rotate(ctx, claims)
	if err != nil {
		t.Fatal(err)
	}
	renewed, err := f.store.IssueToken(subjectID(claims.Sub), sid, issued)
	if err != nil {
		t.Fatal(err)
	}
	f.store.NotifyRotated(claims.JTI, renewed)
	if len(got) != 2 || got[0] != claims.JTI || got[1] != renewed {
		t.Fatalf("listener got %v", got)
	}
	if _, _, err := f.store.Verify(ctx, token); err == nil {
		t.Fatal("the rotated token must be refused")
	}
	if _, _, err := f.store.Verify(ctx, renewed); err != nil {
		t.Fatalf("within the grace the successor stays valid: %v", err)
	}
	f.clock.Advance(RotationGrace + time.Second)
	if _, _, err := f.store.Verify(ctx, token); err == nil {
		t.Fatal("the rotated token must be refused")
	}
	if _, _, err := f.store.Verify(ctx, renewed); err == nil {
		t.Fatal("reusing a rotated token past the grace ends the session")
	}
	if !strings.Contains(f.logs.String(), "Refused a token of account admin: token rotated") {
		t.Fatal("a reused rotated token is logged")
	}
}

func TestAPurgeDropsEndedAndDayIdleSessions(t *testing.T) {
	f := newFixture(t)
	mustCreate(t, f.store, "admin", "admin-pass", "admin")
	ctx := context.Background()
	_, claims := signIn(t, f)
	if err := f.store.EndSession(ctx, claims.SID, "signed out"); err != nil {
		t.Fatal(err)
	}
	now := f.store.NowSeconds() + TokenLifetime.Seconds() + 1
	if err := f.store.Purge(ctx, now); err != nil {
		t.Fatal(err)
	}
	if sessionCount(t, f, claims.SID) != 0 {
		t.Fatal("an ended, expired session is purged")
	}
	idle, err := f.store.StartSession(ctx, 1)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.store.Purge(ctx, now); err != nil || sessionCount(t, f, idle) != 1 {
		t.Fatalf("an open session survives its expiry: %v", err)
	}
	if err := f.store.Purge(ctx, now+IdleSessionPurge); err != nil || sessionCount(t, f, idle) != 0 {
		t.Fatalf("a session idle for a day is purged: %v", err)
	}
	f.exec(t, `INSERT INTO revoked_tokens VALUES ('old', 'gone', 1.0, 2.0, 'rotated')`)
	if err := f.store.Purge(ctx, now); err != nil {
		t.Fatal(err)
	}
	var n int
	if err := f.store.DB.QueryRow(`SELECT COUNT(*) FROM revoked_tokens WHERE jti = 'old'`).Scan(&n); err != nil || n != 0 {
		t.Fatalf("expired revocations are purged: %d %v", n, err)
	}
}

func sessionCount(t *testing.T, f *fixture, sid string) int {
	t.Helper()
	var n int
	if err := f.store.DB.QueryRow(`SELECT COUNT(*) FROM auth_sessions WHERE sid = ?`, sid).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func TestASignInThatBeganBeforeAPasswordChangeDoesNotSurviveIt(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	id := mustCreate(t, f.store, "admin", "admin-pass", "admin")
	began := f.store.NowMilli()
	cutoff, err := f.store.EndAccountSessions(ctx, id, "password changed")
	if err != nil {
		t.Fatal(err)
	}
	if err := f.store.SetSessionsValidAfter(ctx, id, cutoff); err != nil {
		t.Fatal(err)
	}
	sid, err := f.store.StartSession(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	claims := &Claims{JTI: "late", SID: sid, IssuedM: began, hasJTI: true, hasSID: true, issuedInt: true}
	refusal, err := f.store.CheckToken(ctx, claims, cutoff)
	if err != nil || refusal == nil {
		t.Fatalf("the late session must be refused: %v", err)
	}
}

func TestTheMigrationBackfillsTheRoleColumn(t *testing.T) {
	f := newFixture(t)
	f.exec(t, `DROP TABLE users`,
		`CREATE TABLE users (id INTEGER PRIMARY KEY, username TEXT NOT NULL UNIQUE, password_hash TEXT NOT NULL)`,
		`INSERT INTO users (username, password_hash) VALUES ('legacy', 'x')`)
	if err := f.store.ApplyUserSchemaMigrations(context.Background()); err != nil {
		t.Fatal(err)
	}
	if roles := f.roles(t); roles["legacy"] != "admin" {
		t.Fatalf("roles %v", roles)
	}
}

func TestANullRoleBecomesEngineerAndTheLoneAccountIsPromoted(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	f.exec(t, `DROP TABLE users`,
		`CREATE TABLE users (id INTEGER NOT NULL, username TEXT NOT NULL, password_hash TEXT NOT NULL, role VARCHAR(20), PRIMARY KEY (id), UNIQUE (username))`,
		`INSERT INTO users (username, password_hash, role) VALUES ('op', 'x', NULL)`)
	if err := f.store.ApplyUserSchemaMigrations(ctx); err != nil {
		t.Fatal(err)
	}
	if roles := f.roles(t); roles["op"] != "engineer" {
		t.Fatalf("roles %v", roles)
	}
	if n, err := f.store.AdminCount(ctx); err != nil || n != 0 {
		t.Fatal("no admin yet")
	}
	if promoted, err := f.store.RepairMissingAdmin(ctx); err != nil || !promoted {
		t.Fatalf("the lone account must be promoted: %v", err)
	}
	if roles := f.roles(t); roles["op"] != "admin" {
		t.Fatalf("roles %v", roles)
	}
}

func TestTheMigrationRebuildsAUsersTableThatReusesIDs(t *testing.T) {
	f := newFixture(t)
	f.exec(t, `DROP TABLE users`,
		`CREATE TABLE users (id INTEGER NOT NULL, username TEXT NOT NULL, password_hash TEXT NOT NULL, role VARCHAR(20), PRIMARY KEY (id), UNIQUE (username))`,
		`INSERT INTO users (id, username, password_hash, role) VALUES (1, 'a', 'x', 'admin'), (2, 'b', 'y', 'user')`)
	if err := f.store.ApplyUserSchemaMigrations(context.Background()); err != nil {
		t.Fatal(err)
	}
	var ddl string
	if err := f.store.DB.QueryRow(`SELECT sql FROM sqlite_master WHERE type = 'table' AND name = 'users'`).Scan(&ddl); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(strings.ToUpper(ddl), "AUTOINCREMENT") {
		t.Fatal(ddl)
	}
	if roles := f.roles(t); roles["a"] != "admin" || roles["b"] != "engineer" {
		t.Fatalf("roles %v", roles)
	}
	f.exec(t, `DELETE FROM users WHERE id = 2`, `INSERT INTO users (username, password_hash, role) VALUES ('c', 'z', 'viewer')`)
	var id int
	if err := f.store.DB.QueryRow(`SELECT id FROM users WHERE username = 'c'`).Scan(&id); err != nil || id != 3 {
		t.Fatalf("id %d %v", id, err)
	}
	if !strings.Contains(f.logs.String(), "Migrated 1 account(s) from the role 'user' to 'engineer'") {
		t.Fatal("the role migration is logged")
	}
}

func TestBootIsIdempotentAndCreatesEveryTable(t *testing.T) {
	f := newFixture(t)
	if err := f.store.Boot(context.Background()); err != nil {
		t.Fatal(err)
	}
	for _, table := range []string{"users", "bootstrap_marker", "auth_sessions", "revoked_tokens", "login_throttle"} {
		var n int
		if err := f.store.DB.QueryRow(`SELECT COUNT(*) FROM sqlite_master WHERE type = 'table' AND name = ?`, table).Scan(&n); err != nil || n != 1 {
			t.Fatalf("table %s: %d %v", table, n, err)
		}
	}
}

func TestRepairMissingAdmin(t *testing.T) {
	ctx := context.Background()
	t.Run("a lone non-admin is promoted, once", func(t *testing.T) {
		f := newFixture(t)
		mustCreate(t, f.store, "op", "p", "engineer")
		if ok, err := f.store.RepairMissingAdmin(ctx); !ok || err != nil {
			t.Fatal("must promote")
		}
		if ok, err := f.store.RepairMissingAdmin(ctx); ok || err != nil {
			t.Fatal("a later boot is a no-op")
		}
		if f.roles(t)["op"] != "admin" {
			t.Fatal("op must be admin")
		}
	})
	t.Run("several accounts with no admin are left alone and reported", func(t *testing.T) {
		f := newFixture(t)
		mustCreate(t, f.store, "alice", "p", "engineer")
		mustCreate(t, f.store, "bob", "p", "engineer")
		if ok, err := f.store.RepairMissingAdmin(ctx); ok || err != nil {
			t.Fatal("must not choose")
		}
		if roles := f.roles(t); roles["alice"] != "engineer" || roles["bob"] != "engineer" {
			t.Fatalf("roles %v", roles)
		}
		if logs := f.logs.String(); !strings.Contains(logs, "alice") || !strings.Contains(logs, "bob") || !strings.Contains(logs, "level=ERROR") {
			t.Fatal(logs)
		}
	})
	t.Run("an existing admin is untouched", func(t *testing.T) {
		f := newFixture(t)
		mustCreate(t, f.store, "admin", "p", "admin")
		mustCreate(t, f.store, "op", "p", "engineer")
		if ok, err := f.store.RepairMissingAdmin(ctx); ok || err != nil || f.roles(t)["op"] != "engineer" {
			t.Fatal("must not change anything")
		}
	})
	t.Run("a device with no accounts is left to bootstrap", func(t *testing.T) {
		f := newFixture(t)
		if ok, err := f.store.RepairMissingAdmin(ctx); ok || err != nil {
			t.Fatal("must not change anything")
		}
	})
}

func TestTheFirstAdminLandsWithItsMarkerOnce(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	if open, err := f.store.BootstrapOpen(ctx); !open || err != nil {
		t.Fatal("a fresh device is open")
	}
	if _, ok, err := f.store.CreateFirstAdmin(ctx, "founder", "pw"); !ok || err != nil {
		t.Fatalf("first admin: %v", err)
	}
	f.exec(t, `DELETE FROM users`)
	if open, err := f.store.BootstrapOpen(ctx); open || err != nil {
		t.Fatal("the marker keeps bootstrap closed")
	}
	if _, ok, err := f.store.CreateFirstAdmin(ctx, "pretender", "pw"); ok || err != nil {
		t.Fatalf("a second bootstrap must collide on the marker: %v", err)
	}
	if n, err := f.store.CountUsers(ctx); n != 0 || err != nil {
		t.Fatal("the colliding user must roll back")
	}
}
