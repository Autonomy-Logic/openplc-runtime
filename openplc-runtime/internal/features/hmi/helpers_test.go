// SPDX-License-Identifier: GPL-3.0-only
// Copyright (c) 2026 Autonomy®

package hmi

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	_ "modernc.org/sqlite"

	"github.com/Autonomy-Logic/openplc-runtime/openplc-runtime/internal/auth"
)

var roles = []string{"admin", "engineer", "operator", "viewer"}

// logs records the log lines, like the warnings fixture.
type logs struct {
	mu    sync.Mutex
	lines []string
}

func (l *logs) Enabled(context.Context, slog.Level) bool { return true }

func (l *logs) Handle(_ context.Context, r slog.Record) error {
	l.mu.Lock()
	l.lines = append(l.lines, r.Message)
	l.mu.Unlock()
	return nil
}

func (l *logs) WithAttrs([]slog.Attr) slog.Handler { return l }
func (l *logs) WithGroup(string) slog.Handler      { return l }

func (l *logs) count(fragment string) int {
	l.mu.Lock()
	defer l.mu.Unlock()
	n := 0
	for _, line := range l.lines {
		if strings.Contains(line, fragment) {
			n++
		}
	}
	return n
}

func (l *logs) has(fragment string) bool { return l.count(fragment) > 0 }

func waitFor(t *testing.T, condition func() bool) bool {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if condition() {
			return true
		}
		time.Sleep(5 * time.Millisecond)
	}
	return condition()
}

// accounts is an auth.Store with one account per role, signed in without password hashing.
type accounts struct {
	t      *testing.T
	store  *auth.Store
	tokens map[string]string
}

func newAccounts(t *testing.T) *accounts {
	t.Helper()
	db, err := sql.Open("sqlite", "file:"+filepath.Join(t.TempDir(), "restapi.db")+"?_pragma=busy_timeout(5000)")
	if err != nil {
		t.Fatal(err)
	}
	db.SetMaxOpenConns(1)
	t.Cleanup(func() { _ = db.Close() })
	store := &auth.Store{DB: db, Secrets: auth.Secrets{JWTSecret: strings.Repeat("ef", 32), Pepper: "pepper"},
		Logger: slog.New(&logs{})}
	if err := store.Boot(context.Background()); err != nil {
		t.Fatal(err)
	}
	a := &accounts{t: t, store: store, tokens: map[string]string{}}
	for _, role := range roles {
		a.tokens[role] = a.add(role, role)
	}
	return a
}

func (a *accounts) add(name, role string) string {
	a.t.Helper()
	ctx := context.Background()
	result, err := a.store.DB.ExecContext(ctx,
		`INSERT INTO users (username, password_hash, role, sessions_valid_after_ms) VALUES (?, 'x', ?, 0)`, name, role)
	if err != nil {
		a.t.Fatal(err)
	}
	id, err := result.LastInsertId()
	if err != nil {
		a.t.Fatal(err)
	}
	return a.signIn(id)
}

func (a *accounts) signIn(id int64) string {
	a.t.Helper()
	sid, err := a.store.StartSession(context.Background(), id)
	if err != nil {
		a.t.Fatal(err)
	}
	token, err := a.store.IssueToken(id, sid, a.store.NowMilli())
	if err != nil {
		a.t.Fatal(err)
	}
	return token
}

func (a *accounts) id(name string) int64 {
	a.t.Helper()
	u, err := a.store.UserByUsername(context.Background(), name)
	if err != nil || u == nil {
		a.t.Fatalf("user %s: %v", name, err)
	}
	return u.ID
}

func (a *accounts) setRole(name, role string) {
	a.t.Helper()
	if _, err := a.store.DB.Exec(`UPDATE users SET role = ? WHERE username = ?`, role, name); err != nil {
		a.t.Fatal(err)
	}
}

func (a *accounts) remove(name string) {
	a.t.Helper()
	if err := a.store.DeleteUser(context.Background(), a.id(name)); err != nil {
		a.t.Fatal(err)
	}
}

func (a *accounts) logout(token string) {
	a.t.Helper()
	c, err := a.store.DecodeToken(token, false)
	if err != nil {
		a.t.Fatal(err)
	}
	if err := a.store.SignOut(context.Background(), c); err != nil {
		a.t.Fatal(err)
	}
}

// renew is POST /api/renew: rotate, issue the successor and notify the listeners.
func (a *accounts) renew(token string) string {
	a.t.Helper()
	c, err := a.store.DecodeToken(token, false)
	if err != nil {
		a.t.Fatal(err)
	}
	sid, issued, ok, err := a.store.Rotate(context.Background(), c)
	if err != nil || !ok {
		a.t.Fatalf("rotate: %v %v", ok, err)
	}
	renewed, err := a.store.IssueToken(subject(a.t, c.Sub), sid, issued)
	if err != nil {
		a.t.Fatal(err)
	}
	a.store.NotifyRotated(c.JTI, renewed)
	return renewed
}

func subject(t *testing.T, sub string) int64 {
	t.Helper()
	var id int64
	if err := json.Unmarshal([]byte(sub), &id); err != nil {
		t.Fatal(err)
	}
	return id
}

// expired is the token re-minted with the same subject and session, already past exp.
func (a *accounts) expired(token string) string {
	a.t.Helper()
	c, err := a.store.DecodeToken(token, true)
	if err != nil {
		a.t.Fatal(err)
	}
	now := time.Now().Unix()
	payload, err := json.Marshal(map[string]any{
		"fresh": false, "iat": now - 60, "jti": c.JTI + "-old", "type": "access", "sub": c.Sub, "nbf": now - 60,
		"csrf": "x", "exp": now - 30, "sid": c.SID, "iat_ms": c.IssuedM,
	})
	if err != nil {
		a.t.Fatal(err)
	}
	segment := base64.RawURLEncoding.EncodeToString
	input := segment([]byte(`{"alg":"HS256","typ":"JWT"}`)) + "." + segment(payload)
	mac := hmac.New(sha256.New, []byte(a.store.Secrets.JWTSecret))
	mac.Write([]byte(input))
	return input + "." + segment(mac.Sum(nil))
}

func digest(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

var (
	wasm  = []byte("\x00asm-screens")
	build = digest(wasm)
)

// install writes a built HMI: plugin, client files and a seal over all of them (or the given seal).
func install(t *testing.T, dir string, files map[string][]byte, seal []string, plugin bool) {
	t.Helper()
	if files == nil {
		files = map[string][]byte{"index.html": []byte("<!doctype html><title>hmi</title>")}
	}
	client := filepath.Join(dir, ClientDir)
	if err := os.MkdirAll(client, 0o755); err != nil {
		t.Fatal(err)
	}
	var lines []string
	if plugin {
		elf := []byte("\x7fELF")
		if err := os.WriteFile(filepath.Join(dir, PluginName), elf, 0o644); err != nil {
			t.Fatal(err)
		}
		lines = append(lines, digest(elf)+"  "+PluginName)
	}
	for name, data := range files {
		if err := os.WriteFile(filepath.Join(client, name), data, 0o644); err != nil {
			t.Fatal(err)
		}
		lines = append(lines, digest(data)+"  client/"+name)
	}
	if seal != nil {
		lines = seal
	}
	if err := os.WriteFile(filepath.Join(dir, SealName), []byte(strings.Join(lines, "\n")+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
}

// socketPath is an owner-only folder short enough for AF_UNIX, with the socket path inside.
func socketPath(t *testing.T) string {
	t.Helper()
	dir, err := os.MkdirTemp("/tmp", "hmi")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	return filepath.Join(dir, "hmi.socket")
}

type message struct {
	kind    byte
	payload []byte
}

// fakeHost is the HMI host side of hmi.socket: one connection at a time, messages recorded.
type fakeHost struct {
	t        *testing.T
	path     string
	listener net.Listener

	mu          sync.Mutex
	reply       string
	conn        net.Conn
	connections int
	messages    []message
	running     bool
	done        chan struct{}
}

func startHost(t *testing.T, path string) *fakeHost {
	t.Helper()
	listener, err := net.Listen("unix", path)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(path, 0o600); err != nil {
		t.Fatal(err)
	}
	h := &fakeHost{t: t, path: path, listener: listener, reply: "opened", running: true, done: make(chan struct{})}
	go h.serve()
	t.Cleanup(h.stop)
	return h
}

func (h *fakeHost) setReply(reply string) {
	h.mu.Lock()
	h.reply = reply
	h.mu.Unlock()
}

func (h *fakeHost) serve() {
	defer close(h.done)
	for {
		conn, err := h.listener.Accept()
		if err != nil {
			return
		}
		h.mu.Lock()
		h.conn = conn
		h.connections++
		h.mu.Unlock()
		h.read(conn)
	}
}

func (h *fakeHost) read(conn net.Conn) {
	var buf []byte
	chunk := make([]byte, 65536)
	for {
		n, err := conn.Read(chunk)
		if err != nil {
			return
		}
		buf = append(buf, chunk[:n]...)
		for len(buf) >= 5 {
			length := int(binary.LittleEndian.Uint32(buf))
			if len(buf) < 4+length {
				break
			}
			m := message{buf[4], append([]byte(nil), buf[5:4+length]...)}
			buf = buf[4+length:]
			h.mu.Lock()
			h.messages = append(h.messages, m)
			reply := h.reply
			h.mu.Unlock()
			if m.kind == MsgOpen {
				switch reply {
				case "opened":
					h.send(MsgOpened, m.payload[:4])
				case "busy":
					h.send(MsgBusy, m.payload[:4])
				case "out_of_date":
					h.send(MsgStatus, []byte{1})
				}
			}
		}
	}
}

func (h *fakeHost) send(kind byte, payload []byte) {
	h.sendRaw(encode(kind, payload))
}

func (h *fakeHost) sendRaw(raw []byte) {
	h.mu.Lock()
	conn := h.conn
	h.mu.Unlock()
	if conn == nil {
		h.t.Error("fake host: no connection")
		return
	}
	if _, err := conn.Write(raw); err != nil && !errors.Is(err, net.ErrClosed) {
		h.t.Logf("fake host send: %v", err)
	}
}

// stop is the PLC stopping: the socket goes away with its connection.
func (h *fakeHost) stop() {
	h.mu.Lock()
	if !h.running {
		h.mu.Unlock()
		return
	}
	h.running = false
	conn := h.conn
	h.mu.Unlock()
	_ = h.listener.Close()
	if conn != nil {
		_ = conn.Close()
	}
	<-h.done
	_ = os.Remove(h.path)
}

func (h *fakeHost) ofType(kind byte) [][]byte {
	h.mu.Lock()
	defer h.mu.Unlock()
	var out [][]byte
	for _, m := range h.messages {
		if m.kind == kind {
			out = append(out, m.payload)
		}
	}
	return out
}

func (h *fakeHost) all() []message {
	h.mu.Lock()
	defer h.mu.Unlock()
	return append([]message(nil), h.messages...)
}

func (h *fakeHost) connectionCount() int {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.connections
}

type opened struct {
	viewer uint32
	role   int
	name   string
}

func decodeOpen(t *testing.T, payload []byte) opened {
	t.Helper()
	if len(payload) < 6 || len(payload) != 6+int(payload[5]) {
		t.Fatalf("OPEN payload %x", payload)
	}
	return opened{binary.LittleEndian.Uint32(payload), int(payload[4]), string(payload[6:])}
}

func valuesPayload(viewer uint32, page uint16, writes uint32, tags []uint16, values [][]byte) []byte {
	out := binary.LittleEndian.AppendUint32(nil, viewer)
	out = binary.LittleEndian.AppendUint16(out, page)
	out = binary.LittleEndian.AppendUint32(out, writes)
	out = binary.LittleEndian.AppendUint16(out, uint16(len(tags)))
	for i, tag := range tags {
		out = binary.LittleEndian.AppendUint16(out, tag)
		out = binary.LittleEndian.AppendUint16(out, uint16(len(values[i])))
		out = append(out, values[i]...)
	}
	return out
}

type unpacked struct {
	page   uint16
	writes uint32
	values map[uint16]string
}

func unpackValues(t *testing.T, data []byte) unpacked {
	t.Helper()
	le := binary.LittleEndian
	u := unpacked{le.Uint16(data), le.Uint32(data[2:]), map[uint16]string{}}
	count := int(le.Uint16(data[6:]))
	off := 8
	for range count {
		tag, size := le.Uint16(data[off:]), int(le.Uint16(data[off+2:]))
		u.values[tag] = string(data[off+4 : off+4+size])
		off += 4 + size
	}
	if off != len(data) {
		t.Fatalf("hmi_values trailing bytes: %x", data)
	}
	return u
}

func u32(v uint32) []byte { return binary.LittleEndian.AppendUint32(nil, v) }
