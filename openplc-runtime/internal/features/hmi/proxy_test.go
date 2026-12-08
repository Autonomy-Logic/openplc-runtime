// SPDX-License-Identifier: GPL-3.0-only
// Copyright (c) 2026 Autonomy®

package hmi

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math/rand"
	"net"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/Autonomy-Logic/openplc-runtime/openplc-runtime/internal/socketio/siotest"
)

func testCtx(t *testing.T) context.Context {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	t.Cleanup(cancel)
	return ctx
}

// withHost is a site with an installed HMI and a fake host on its socket.
func withHost(t *testing.T) (*site, *fakeHost) {
	t.Helper()
	s := newSite(t)
	install(t, s.dir, map[string][]byte{"index.html": []byte("<!doctype html>"), "hmi.wasm": wasm}, nil, true)
	return s, startHost(t, s.sockPath)
}

func (s *site) viewer(token string) (*siotest.Client, error) {
	return siotest.Dial(testCtx(s.t), s.base, siotest.Options{Namespace: Namespace, Auth: map[string]any{"token": token}, AutoAck: true})
}

func (s *site) mustViewer(token string) *siotest.Client {
	s.t.Helper()
	c, err := s.viewer(token)
	if err != nil {
		s.t.Fatalf("viewer: %v", err)
	}
	s.t.Cleanup(c.Drop)
	return c
}

func (s *site) openViewer(token string, host *fakeHost) (*siotest.Client, opened) {
	s.t.Helper()
	c := s.mustViewer(token)
	if !waitFor(s.t, func() bool { return host.connectionCount() >= 1 }) {
		s.t.Fatal("host never connected")
	}
	before := len(host.ofType(MsgOpen))
	if err := c.Emit("in", map[string]any{"t": "o", "n": 0}); err != nil {
		s.t.Fatal(err)
	}
	if !waitFor(s.t, func() bool { return len(host.ofType(MsgOpen)) > before }) {
		s.t.Fatal("no OPEN")
	}
	opens := host.ofType(MsgOpen)
	return c, decodeOpen(s.t, opens[len(opens)-1])
}

func waitStatus(t *testing.T, c *siotest.Client, state string) map[string]any {
	t.Helper()
	for {
		ev, err := c.WaitEvent(testCtx(t), "hmi_status")
		if err != nil {
			t.Fatalf("waiting for %s: %v", state, err)
		}
		payload, _ := ev.Args[0].(map[string]any)
		if payload["state"] == state {
			return payload
		}
	}
}

func emit(t *testing.T, c *siotest.Client, event map[string]any) {
	t.Helper()
	if err := c.Emit("in", event); err != nil {
		t.Fatal(err)
	}
}

func showMsg(viewer uint32, page uint16) message {
	return message{MsgShow, binary.LittleEndian.AppendUint16(u32(viewer), page)}
}

func writeMsg(viewer uint32, tag uint16, value []byte) message {
	payload := binary.LittleEndian.AppendUint16(u32(viewer), tag)
	payload = binary.LittleEndian.AppendUint16(payload, uint16(len(value)))
	return message{MsgWrite, append(payload, value...)}
}

func afterOpen(h *fakeHost) []message {
	var out []message
	for _, m := range h.all() {
		if m.kind != MsgOpen {
			out = append(out, m)
		}
	}
	return out
}

func sameMessages(a, b []message) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i].kind != b[i].kind || !bytes.Equal(a[i].payload, b[i].payload) {
			return false
		}
	}
	return true
}

// ---- value delivery (pure proxy, fake emitter) ----

type slowBrowser struct {
	mu        sync.Mutex
	t         *testing.T
	sent      []unpacked
	callbacks []func()
	statuses  []string
}

func (b *slowBrowser) emit(event string, data any, _ string, callback func()) {
	b.mu.Lock()
	defer b.mu.Unlock()
	switch event {
	case "hmi_values":
		payload, _ := data.([]byte)
		b.sent = append(b.sent, unpackValues(b.t, payload))
		b.callbacks = append(b.callbacks, callback)
	case "hmi_status":
		if status, ok := data.(statusPayload); ok {
			b.statuses = append(b.statuses, status.State)
		}
	}
}

func (b *slowBrowser) count() int {
	b.mu.Lock()
	defer b.mu.Unlock()
	return len(b.sent)
}

func (b *slowBrowser) at(i int) unpacked {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.sent[i]
}

func (b *slowBrowser) ack(i int) {
	b.mu.Lock()
	callback := b.callbacks[i]
	b.mu.Unlock()
	callback()
}

func pureProxy(t *testing.T, ackTimeout time.Duration) (*Proxy, *slowBrowser) {
	t.Helper()
	browser := &slowBrowser{t: t}
	p := NewProxy(filepath.Join(t.TempDir(), "hmi"), socketPath(t), nil, quiet(),
		Timing{Retry: 20 * time.Millisecond, AckTimeout: ackTimeout, Reverify: time.Hour}, browser.emit, func(string) {})
	p.Start()
	t.Cleanup(p.Shutdown)
	if !waitFor(t, func() bool { p.mu.Lock(); defer p.mu.Unlock(); return p.hostState != "" }) {
		t.Fatal("host state never set")
	}
	return p, browser
}

func sameValues(u unpacked, page uint16, writes uint32, values map[uint16]string) bool {
	if u.page != page || u.writes != writes || len(u.values) != len(values) {
		return false
	}
	for k, v := range values {
		if u.values[k] != v {
			return false
		}
	}
	return true
}

func TestASlowBrowserGetsEveryChangeMergedOnceItAcknowledges(t *testing.T) {
	p, browser := pureProxy(t, 30*time.Second)
	v := p.AddViewer("s1", "admin", "admin", "t")
	other := p.AddViewer("s2", "eng", "engineer", "t")
	must := func(err error) {
		if err != nil {
			t.Fatal(err)
		}
	}
	must(p.dispatch(MsgValues, valuesPayload(v.ID, 0, 0, []uint16{0, 1}, [][]byte{{1}, {5, 0}})))
	if !waitFor(t, func() bool { return browser.count() == 1 }) {
		t.Fatal("first batch not sent")
	}
	for i := 2; i < 50; i++ {
		must(p.dispatch(MsgValues, valuesPayload(v.ID, 0, uint32(i), []uint16{1}, [][]byte{{byte(i), 0}})))
	}
	must(p.dispatch(MsgValues, valuesPayload(v.ID, 0, 50, []uint16{2}, [][]byte{[]byte("txt")})))
	must(p.dispatch(MsgValues, valuesPayload(other.ID, 1, 0, []uint16{3}, [][]byte{{0x63}})))
	if !waitFor(t, func() bool { return browser.count() == 2 }) {
		t.Fatal("other viewer's batch held back")
	}
	time.Sleep(100 * time.Millisecond)
	if browser.count() != 2 || !sameValues(browser.at(0), 0, 0, map[uint16]string{0: "\x01", 1: "\x05\x00"}) ||
		!sameValues(browser.at(1), 1, 0, map[uint16]string{3: "\x63"}) {
		t.Fatalf("sent %+v", browser.sent)
	}
	browser.ack(0)
	if !waitFor(t, func() bool { return browser.count() == 3 }) {
		t.Fatal("merged batch not sent after the ack")
	}
	if !sameValues(browser.at(2), 0, 50, map[uint16]string{1: "\x31\x00", 2: "txt"}) {
		t.Fatalf("merged %+v", browser.at(2))
	}
	browser.ack(0)
	time.Sleep(100 * time.Millisecond)
	must(p.dispatch(MsgValues, valuesPayload(12345, 0, 0, []uint16{0}, [][]byte{{1}})))
	time.Sleep(50 * time.Millisecond)
	if browser.count() != 3 {
		t.Fatalf("sent %d", browser.count())
	}
}

func TestUnacknowledgedValuesStopHoldingBackAfterTheTimeout(t *testing.T) {
	p, browser := pureProxy(t, 100*time.Millisecond)
	v := p.AddViewer("s1", "admin", "admin", "t")
	if err := p.dispatch(MsgValues, valuesPayload(v.ID, 0, 0, []uint16{0}, [][]byte{[]byte("a")})); err != nil {
		t.Fatal(err)
	}
	if !waitFor(t, func() bool { return browser.count() == 1 }) {
		t.Fatal("not sent")
	}
	if err := p.dispatch(MsgValues, valuesPayload(v.ID, 0, 0, []uint16{0}, [][]byte{[]byte("b")})); err != nil {
		t.Fatal(err)
	}
	if !waitFor(t, func() bool { return browser.count() == 2 }) {
		t.Fatal("held back past the timeout")
	}
	browser.mu.Lock()
	defer browser.mu.Unlock()
	if len(browser.statuses) != 1 || browser.statuses[0] != StateUnavailable {
		t.Fatalf("statuses %v", browser.statuses)
	}
}

// ---- viewer authentication ----

func TestEveryRoleMayViewAndTheHostLearnsRoleAndAccount(t *testing.T) {
	s, host := withHost(t)
	for _, role := range roles {
		c, open := s.openViewer(s.accounts.tokens[role], host)
		if open.role != RoleCodes[role] || open.name != role {
			t.Fatalf("%s: %+v", role, open)
		}
		live := waitStatus(t, c, StateLive)
		if fmt.Sprint(live["role"]) != fmt.Sprint(RoleCodes[role]) || live["build"] != build || len(live) != 3 {
			t.Fatalf("%s: %v", role, live)
		}
	}
}

func refusedConnect(t *testing.T, err error) {
	t.Helper()
	var refusal *siotest.ConnectError
	if !errors.As(err, &refusal) {
		t.Fatalf("not refused: %v", err)
	}
	if data, _ := refusal.Data.(map[string]any); data["message"] != "unauthorized" {
		t.Fatalf("refusal %v", refusal.Data)
	}
}

func TestRefusedTokensCannotConnect(t *testing.T) {
	s := newSite(t)
	_, err := siotest.Dial(testCtx(t), s.base, siotest.Options{Namespace: Namespace})
	refusedConnect(t, err)
	for _, token := range []string{"", "garbage", s.accounts.expired(s.accounts.tokens["operator"])} {
		_, err := s.viewer(token)
		refusedConnect(t, err)
	}
	s.accounts.logout(s.accounts.tokens["viewer"])
	_, err = s.viewer(s.accounts.tokens["viewer"])
	refusedConnect(t, err)
	s.accounts.remove("engineer")
	_, err = s.viewer(s.accounts.tokens["engineer"])
	refusedConnect(t, err)
}

func TestAnUnknownRoleCannotConnect(t *testing.T) {
	s := newSite(t)
	s.accounts.setRole("operator", "user")
	_, err := s.viewer(s.accounts.tokens["operator"])
	refusedConnect(t, err)
}

func TestARevokedSessionIsDisconnectedByThePeriodicCheck(t *testing.T) {
	s, host := withHost(t)
	ws, open := s.openViewer(s.accounts.tokens["operator"], host)
	keep, _ := s.openViewer(s.accounts.tokens["viewer"], host)
	s.proxy.ReverifyAll()
	if !ws.Connected() {
		t.Fatal("disconnected while in force")
	}
	s.accounts.logout(s.accounts.tokens["operator"])
	s.proxy.ReverifyAll()
	if !ws.WaitDisconnected(testCtx(t)) || !keep.Connected() {
		t.Fatal("wrong viewer disconnected")
	}
	if !waitFor(t, func() bool {
		closes := host.ofType(MsgClose)
		return len(closes) == 1 && binary.LittleEndian.Uint32(closes[0]) == open.viewer
	}) {
		t.Fatalf("closes %x", host.ofType(MsgClose))
	}
}

func TestThePeriodicCheckRunsOnItsOwn(t *testing.T) {
	s, _ := withHost(t)
	s.proxy.Shutdown()
	s.proxy.timing.Reverify = 50 * time.Millisecond
	s.proxy.Start()
	ws := s.mustViewer(s.accounts.tokens["viewer"])
	s.accounts.logout(s.accounts.tokens["viewer"])
	if !ws.WaitDisconnected(testCtx(t)) {
		t.Fatal("still connected")
	}
}

func TestAWriteAfterTheAccountIsDeletedDisconnects(t *testing.T) {
	s, host := withHost(t)
	ws, _ := s.openViewer(s.accounts.tokens["operator"], host)
	s.accounts.remove("operator")
	emit(t, ws, map[string]any{"t": "w", "h": build, "g": 0, "v": []byte{1}, "n": 1})
	if !ws.WaitDisconnected(testCtx(t)) {
		t.Fatal("still connected")
	}
	if len(host.ofType(MsgWrite)) != 0 {
		t.Fatal("write reached the host")
	}
}

func TestARoleChangeClosesTheViewer(t *testing.T) {
	s, host := withHost(t)
	ws, _ := s.openViewer(s.accounts.tokens["operator"], host)
	s.accounts.setRole("operator", "viewer")
	s.proxy.ReverifyAll()
	if !ws.WaitDisconnected(testCtx(t)) {
		t.Fatal("still connected")
	}
}

func TestARenewedTokenKeepsTheViewer(t *testing.T) {
	s, host := withHost(t)
	ws, _ := s.openViewer(s.accounts.tokens["operator"], host)
	renewed := s.accounts.renew(s.accounts.tokens["operator"])
	s.proxy.ReverifyAll()
	time.Sleep(50 * time.Millisecond)
	if !ws.Connected() || s.proxy.Token(s.proxy.Viewers()[0]) != renewed {
		t.Fatal("viewer lost or kept the old token")
	}
}

func setToken(p *Proxy, token string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, v := range p.viewersLocked() {
		v.token = token
	}
}

func TestAnExpiredTokenOnAnOpenViewerIsNotRefused(t *testing.T) {
	s, host := withHost(t)
	ws, _ := s.openViewer(s.accounts.tokens["operator"], host)
	setToken(s.proxy, s.accounts.expired(s.accounts.tokens["operator"]))
	s.proxy.ReverifyAll()
	time.Sleep(50 * time.Millisecond)
	if !ws.Connected() {
		t.Fatal("expired token refused")
	}
}

func TestATokenThatDoesNotVerifyDisconnects(t *testing.T) {
	s, host := withHost(t)
	ws, _ := s.openViewer(s.accounts.tokens["operator"], host)
	token := s.accounts.tokens["operator"]
	setToken(s.proxy, token[:len(token)-4]+"AAAA")
	s.proxy.ReverifyAll()
	if !ws.WaitDisconnected(testCtx(t)) {
		t.Fatal("still connected")
	}
}

// ---- events through the proxy ----

func TestEventsReachTheHostRebuiltAndInOrder(t *testing.T) {
	s, host := withHost(t)
	ws, open := s.openViewer(s.accounts.tokens["engineer"], host)
	waitStatus(t, ws, StateLive)
	emit(t, ws, map[string]any{"t": "w", "h": build, "g": 1, "v": []byte{7, 0}, "n": 3})
	emit(t, ws, map[string]any{"t": "s", "h": build, "p": 0, "n": 1, "evil": 1})
	emit(t, ws, map[string]any{"t": "w", "h": build, "g": 2, "v": "not bytes", "n": 2})
	emit(t, ws, map[string]any{"t": "s", "h": build, "p": -5, "n": 4})
	emit(t, ws, map[string]any{"t": "w", "h": build, "g": 3, "v": []byte{1}})
	if err := ws.Emit("in", "nonsense"); err != nil {
		t.Fatal(err)
	}
	if !waitFor(t, func() bool { return len(host.all()) >= 5 }) {
		t.Fatal("events missing")
	}
	time.Sleep(50 * time.Millisecond)
	want := []message{showMsg(open.viewer, 0), writeMsg(open.viewer, NoID, nil), writeMsg(open.viewer, 1, []byte{7, 0}), showMsg(open.viewer, NoID)}
	if got := afterOpen(host); !sameMessages(got, want) {
		t.Fatalf("messages %v", got)
	}
	if !s.logs.has("forwarded as a request to refuse") {
		t.Fatal("not logged")
	}
}

func TestAThousandWritesArriveInOrder(t *testing.T) {
	s, host := withHost(t)
	ws, open := s.openViewer(s.accounts.tokens["operator"], host)
	waitStatus(t, ws, StateLive)
	type write struct {
		tag   int
		value byte
	}
	var writes []write
	var numbered []map[string]any
	for i := range 1000 {
		writes = append(writes, write{i % 3, byte(i % 2)})
		numbered = append(numbered, map[string]any{"t": "w", "h": build, "g": i % 3, "v": []byte{byte(i % 2)}, "n": i + 1})
	}
	rng := rand.New(rand.NewSource(15))
	for start := 0; start < len(numbered); start += 16 {
		chunk := numbered[start:min(start+16, len(numbered))]
		rng.Shuffle(len(chunk), func(i, j int) { chunk[i], chunk[j] = chunk[j], chunk[i] })
	}
	for _, event := range numbered {
		emit(t, ws, event)
	}
	if !waitFor(t, func() bool { return len(host.ofType(MsgWrite)) == 1000 }) {
		t.Fatalf("%d writes", len(host.ofType(MsgWrite)))
	}
	got := host.ofType(MsgWrite)
	for i, w := range writes {
		if want := writeMsg(open.viewer, uint16(w.tag), []byte{w.value}); !bytes.Equal(got[i], want.payload) {
			t.Fatalf("write %d: %x", i, got[i])
		}
	}
	if !ws.Connected() {
		t.Fatal("disconnected")
	}
}

func TestRequestsBeforeTheViewerOpensAreNotForwarded(t *testing.T) {
	s, host := withHost(t)
	ws := s.mustViewer(s.accounts.tokens["admin"])
	waitFor(t, func() bool { return host.connectionCount() == 1 })
	emit(t, ws, map[string]any{"t": "s", "h": build, "p": 0, "n": 0})
	emit(t, ws, map[string]any{"t": "w", "h": build, "g": 0, "v": []byte{1}, "n": 1})
	time.Sleep(100 * time.Millisecond)
	if len(host.all()) != 0 {
		t.Fatalf("forwarded %v", host.all())
	}
}

func TestASecondOpenStartsTheViewerAfreshOnTheHost(t *testing.T) {
	s, host := withHost(t)
	ws, open := s.openViewer(s.accounts.tokens["operator"], host)
	emit(t, ws, map[string]any{"t": "o", "n": 1})
	if !waitFor(t, func() bool { return len(host.ofType(MsgOpen)) == 2 }) {
		t.Fatal("no second OPEN")
	}
	closes := host.ofType(MsgClose)
	if len(closes) != 1 || !bytes.Equal(closes[0], u32(open.viewer)) || decodeOpen(t, host.ofType(MsgOpen)[1]) != open {
		t.Fatalf("closes %x", closes)
	}
}

func TestDisconnectingClosesTheViewerOnTheHost(t *testing.T) {
	s, host := withHost(t)
	ws, open := s.openViewer(s.accounts.tokens["viewer"], host)
	if err := ws.LeaveNamespace(); err != nil {
		t.Fatal(err)
	}
	if !waitFor(t, func() bool {
		closes := host.ofType(MsgClose)
		return len(closes) == 1 && bytes.Equal(closes[0], u32(open.viewer))
	}) || len(s.proxy.Viewers()) != 0 {
		t.Fatal("viewer not closed")
	}
}

func TestEachSocketGetsItsOwnViewerID(t *testing.T) {
	s, host := withHost(t)
	_, first := s.openViewer(s.accounts.tokens["admin"], host)
	_, second := s.openViewer(s.accounts.tokens["admin"], host)
	if first.viewer == second.viewer {
		t.Fatal("same viewer id")
	}
}

// ---- values, refusals and statuses through the proxy ----

func TestValuesReachTheirViewerOnly(t *testing.T) {
	s, host := withHost(t)
	ws, open := s.openViewer(s.accounts.tokens["operator"], host)
	other, _ := s.openViewer(s.accounts.tokens["viewer"], host)
	host.send(MsgValues, valuesPayload(open.viewer, 0, 3, []uint16{1}, [][]byte{{0x2a, 0}}))
	ev, err := ws.WaitEvent(testCtx(t), "hmi_values")
	if err != nil {
		t.Fatal(err)
	}
	payload, isBytes := ev.Args[0].([]byte)
	if !isBytes || !sameValues(unpackValues(t, payload), 0, 3, map[uint16]string{1: "\x2a\x00"}) || ev.AckID == "" {
		t.Fatalf("values %v", ev)
	}
	time.Sleep(50 * time.Millisecond)
	for _, e := range other.Events() {
		if e.Name == "hmi_values" {
			t.Fatal("values reached the other viewer")
		}
	}
}

func TestARefusalReachesItsViewerAndIsLogged(t *testing.T) {
	s, host := withHost(t)
	ws, open := s.openViewer(s.accounts.tokens["viewer"], host)
	host.send(MsgRefused, append(append(u32(open.viewer), 1), 4, 0))
	host.send(MsgRefused, append(append(u32(open.viewer), 0), 2, 0))
	for _, want := range []string{`map[id:4 what:write]`, `map[id:2 what:show]`} {
		ev, err := ws.WaitEvent(testCtx(t), "hmi_refused")
		if err != nil || fmt.Sprint(ev.Args[0]) != want {
			t.Fatalf("refused %v %v", ev, err)
		}
	}
	if !s.logs.has("HMI viewer viewer: the host refused write 4") {
		t.Fatal("not logged")
	}
	host.send(MsgRefused, append(append(u32(999999), 1), 4, 0))
	time.Sleep(100 * time.Millisecond)
	if !ws.Connected() || host.connectionCount() != 1 {
		t.Fatal("unknown viewer broke the link")
	}
}

func TestStopAndStartKeepsViewersAndReopensThem(t *testing.T) {
	s, host := withHost(t)
	ws, first := s.openViewer(s.accounts.tokens["operator"], host)
	waitStatus(t, ws, StateLive)
	host.stop()
	waitStatus(t, ws, StateStopped)
	if !ws.Connected() {
		t.Fatal("viewer dropped")
	}
	emit(t, ws, map[string]any{"t": "w", "h": build, "g": 0, "v": []byte{1}, "n": 1})
	restarted := startHost(t, s.sockPath)
	if !waitFor(t, func() bool { return len(restarted.ofType(MsgOpen)) == 1 }) {
		t.Fatal("not reopened")
	}
	if decodeOpen(t, restarted.ofType(MsgOpen)[0]) != first || len(restarted.ofType(MsgWrite)) != 0 {
		t.Fatal("reopened differently or replayed a write")
	}
	waitStatus(t, ws, StateLive)
}

func TestANewSealChangesTheBuildIDSentWithLive(t *testing.T) {
	s, host := withHost(t)
	ws, _ := s.openViewer(s.accounts.tokens["operator"], host)
	if live := waitStatus(t, ws, StateLive); live["build"] != build {
		t.Fatalf("build %v", live["build"])
	}
	host.stop()
	waitStatus(t, ws, StateStopped)
	newer := []byte("\x00asm-new-screens")
	install(t, s.dir, map[string][]byte{"index.html": []byte("<!doctype html>"), "hmi.wasm": newer}, nil, true)
	startHost(t, s.sockPath)
	if live := waitStatus(t, ws, StateLive); live["build"] != digest(newer) {
		t.Fatalf("build %v", live["build"])
	}
}

func TestWritesOfAnotherBuildNeverReachTheHost(t *testing.T) {
	s, host := withHost(t)
	ws, _ := s.openViewer(s.accounts.tokens["operator"], host)
	waitStatus(t, ws, StateLive)
	host.stop()
	waitStatus(t, ws, StateStopped)
	newer := []byte("\x00asm-new-screens")
	newBuild := digest(newer)
	install(t, s.dir, map[string][]byte{"index.html": []byte("<!doctype html>"), "hmi.wasm": newer}, nil, true)
	restarted := startHost(t, s.sockPath)
	if !waitFor(t, func() bool { return len(restarted.ofType(MsgOpen)) == 1 }) {
		t.Fatal("not reopened")
	}
	vid := decodeOpen(t, restarted.ofType(MsgOpen)[0]).viewer
	waitStatus(t, ws, StateLive)
	emit(t, ws, map[string]any{"t": "w", "h": build, "g": 0, "v": []byte{1}, "n": 1})
	emit(t, ws, map[string]any{"t": "b", "h": build, "g": 0, "b": 1, "v": 1, "n": 2})
	emit(t, ws, map[string]any{"t": "s", "h": build, "p": 1, "n": 3})
	emit(t, ws, map[string]any{"t": "w", "g": 0, "v": []byte{1}, "n": 4})
	emit(t, ws, map[string]any{"t": "s", "h": newBuild, "p": 0, "n": 5})
	emit(t, ws, map[string]any{"t": "w", "h": newBuild, "g": 2, "v": []byte{5}, "n": 6})
	if !waitFor(t, func() bool { return len(restarted.ofType(MsgWrite)) == 1 }) {
		t.Fatal("write missing")
	}
	time.Sleep(50 * time.Millisecond)
	if got := afterOpen(restarted); !sameMessages(got, []message{showMsg(vid, 0), writeMsg(vid, 2, []byte{5})}) {
		t.Fatalf("messages %v", got)
	}
	if n := s.logs.count("of HMI build"); n != 4 {
		t.Fatalf("%d drops logged", n)
	}
}

func TestWithoutAnHMIAViewerSeesUnavailable(t *testing.T) {
	s := newSite(t)
	waitStatus(t, s.mustViewer(s.accounts.tokens["viewer"]), StateUnavailable)
}

func TestInstalledButStoppedReadsStopped(t *testing.T) {
	s := newSite(t)
	install(t, s.dir, nil, nil, true)
	waitStatus(t, s.mustViewer(s.accounts.tokens["viewer"]), StateStopped)
}

func TestAnOutOfDateHMIReportsOutOfDate(t *testing.T) {
	s, host := withHost(t)
	host.setReply("out_of_date")
	ws, _ := s.openViewer(s.accounts.tokens["operator"], host)
	waitStatus(t, ws, StateOutOfDate)
	waitStatus(t, s.mustViewer(s.accounts.tokens["viewer"]), StateOutOfDate)
}

func TestStatusLiveAfterOutOfDateReachesOpenViewers(t *testing.T) {
	s, host := withHost(t)
	ws, _ := s.openViewer(s.accounts.tokens["operator"], host)
	waitStatus(t, ws, StateLive)
	host.send(MsgStatus, []byte{1})
	waitStatus(t, ws, StateOutOfDate)
	host.send(MsgStatus, []byte{0})
	time.Sleep(100 * time.Millisecond)
	for _, e := range ws.Events() {
		if e.Name == "hmi_status" {
			t.Fatalf("status sent to a viewer that is not open: %v", e.Args)
		}
	}
	emit(t, ws, map[string]any{"t": "o", "n": 1})
	if !waitFor(t, func() bool { return len(host.ofType(MsgOpen)) == 2 }) {
		t.Fatal("no reopen")
	}
	waitStatus(t, ws, StateLive)
}

func TestABusyHostReportsBusyAndTheNextOpenRetries(t *testing.T) {
	s, host := withHost(t)
	host.setReply("busy")
	ws, _ := s.openViewer(s.accounts.tokens["operator"], host)
	waitStatus(t, ws, StateBusy)
	emit(t, ws, map[string]any{"t": "w", "h": build, "g": 0, "v": []byte{1}, "n": 1})
	time.Sleep(100 * time.Millisecond)
	if len(host.ofType(MsgWrite)) != 0 {
		t.Fatal("write forwarded while busy")
	}
	host.setReply("opened")
	emit(t, ws, map[string]any{"t": "o", "n": 2})
	if !waitFor(t, func() bool { return len(host.ofType(MsgOpen)) == 2 }) {
		t.Fatal("no retry")
	}
	waitStatus(t, ws, StateLive)
	host.send(MsgOpened, u32(4242))
	host.send(MsgBusy, u32(4242))
	time.Sleep(100 * time.Millisecond)
	if !ws.Connected() || host.connectionCount() != 1 {
		t.Fatal("unknown viewer broke the link")
	}
}

func TestAMessageThatCannotBeHandledReconnectsInsteadOfEndingTheHostLink(t *testing.T) {
	s, host := withHost(t)
	s.openViewer(s.accounts.tokens["operator"], host)
	s.proxy.mu.Lock()
	s.proxy.handleStatus = func(byte) { panic("boom") }
	s.proxy.mu.Unlock()
	host.send(MsgStatus, []byte{HostStatusLive})
	if !waitFor(t, func() bool { return host.connectionCount() == 2 }) {
		t.Fatal("no reconnect")
	}
	if !s.logs.has("could not be handled") {
		t.Fatal("not logged")
	}
}

func TestAMalformedHostMessageDropsTheConnectionAndReconnects(t *testing.T) {
	frames := [][]byte{
		le(uint32(1), uint8(0x99)),
		le(uint32(1), uint8(0x86)),
		append(le(uint32(2), uint8(MsgStatus)), 7),
		append(le(uint32(3), uint8(MsgStatus)), 0, 0),
		append(le(uint32(3), uint8(MsgOpened)), 0, 0),
		append(le(uint32(5), uint8(MsgRefused)), 0, 0, 0, 0),
		append(le(uint32(8), uint8(MsgRefused)), 0, 0, 0, 0, 7, 0, 0),
		append(le(uint32(3), uint8(MsgValues)), 0, 0),
		le(uint32(0), uint8(MsgValues)),
		le(uint32(MaxMessage+1), uint8(MsgValues)),
	}
	for i, raw := range frames {
		t.Run(fmt.Sprint(i), func(t *testing.T) {
			s, host := withHost(t)
			ws, _ := s.openViewer(s.accounts.tokens["operator"], host)
			host.sendRaw(raw)
			if !waitFor(t, func() bool { return host.connectionCount() == 2 && len(host.ofType(MsgOpen)) == 2 }) {
				t.Fatal("no reconnect and reopen")
			}
			if !ws.Connected() || !s.logs.has("malformed") {
				t.Fatal("viewer dropped or not logged")
			}
		})
	}
}

func TestAHostSocketOpenToOthersIsNotUsed(t *testing.T) {
	s := newSite(t)
	install(t, s.dir, nil, nil, true)
	if err := os.Chmod(filepath.Dir(s.sockPath), 0o755); err != nil {
		t.Fatal(err)
	}
	loose := startHost(t, s.sockPath)
	waitStatus(t, s.mustViewer(s.accounts.tokens["admin"]), StateStopped)
	time.Sleep(100 * time.Millisecond)
	if loose.connectionCount() != 0 || !s.logs.has("not owner-only") {
		t.Fatal("loose socket used")
	}
}

type brokenConn struct{ net.Conn }

func (brokenConn) Write([]byte) (int, error) { return 0, errors.New("broken pipe") }

func TestASendFailureDropsTheHostConnection(t *testing.T) {
	s, host := withHost(t)
	ws, _ := s.openViewer(s.accounts.tokens["operator"], host)
	waitStatus(t, ws, StateLive)
	s.proxy.sendMu.Lock()
	s.proxy.mu.Lock()
	s.proxy.host = brokenConn{s.proxy.host}
	s.proxy.mu.Unlock()
	s.proxy.sendMu.Unlock()
	emit(t, ws, map[string]any{"t": "s", "h": build, "p": 0, "n": 1})
	if !waitFor(t, func() bool { return host.connectionCount() == 2 && len(host.ofType(MsgOpen)) == 2 }) {
		t.Fatal("no reconnect")
	}
}

func TestAnOpenRacingADisconnectNeverOpensTheViewerOnTheHost(t *testing.T) {
	s, host := withHost(t)
	s.mustViewer(s.accounts.tokens["viewer"])
	waitFor(t, func() bool { return host.connectionCount() == 1 })
	v := s.proxy.Viewers()[0]
	s.proxy.RemoveViewer(v.SID)
	v.mu.Lock()
	for _, ready := range v.order(0, OpenEvent{}, quiet()) {
		s.proxy.forward(v, ready)
	}
	v.mu.Unlock()
	time.Sleep(100 * time.Millisecond)
	if len(host.ofType(MsgOpen)) != 0 || s.proxy.Viewer(v.SID) != nil {
		t.Fatal("opened after the disconnect")
	}
}

func TestOpensRacingDisconnectsLeaveNoViewerOpenOnTheHost(t *testing.T) {
	s, host := withHost(t)
	waitFor(t, func() bool { return host.connectionCount() == 1 })
	token := s.accounts.tokens["viewer"]
	for i := range 100 {
		sid := fmt.Sprintf("race-%d", i)
		s.proxy.AddViewer(sid, "viewer", "viewer", token)
		var wg sync.WaitGroup
		start := make(chan struct{})
		wg.Add(2)
		go func() {
			defer wg.Done()
			<-start
			s.proxy.HandleInput(sid, map[string]any{"t": "o", "n": numberOf(0)})
		}()
		go func() {
			defer wg.Done()
			<-start
			time.Sleep(time.Duration(i%20) * 200 * time.Microsecond)
			s.proxy.RemoveViewer(sid)
		}()
		close(start)
		wg.Wait()
	}
	time.Sleep(200 * time.Millisecond)
	closed := map[uint32]bool{}
	for _, p := range host.ofType(MsgClose) {
		closed[binary.LittleEndian.Uint32(p)] = true
	}
	for _, p := range host.ofType(MsgOpen) {
		if id := decodeOpen(t, p).viewer; !closed[id] {
			t.Fatalf("viewer %d left open", id)
		}
	}
	if len(s.proxy.Viewers()) != 0 {
		t.Fatal("viewers left")
	}
}

func TestARegularFileAtTheSocketPathIsIgnored(t *testing.T) {
	s := newSite(t)
	install(t, s.dir, nil, nil, true)
	if err := os.WriteFile(s.sockPath, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	waitStatus(t, s.mustViewer(s.accounts.tokens["admin"]), StateStopped)
}

func numberOf(n int) json.Number { return json.Number(fmt.Sprint(n)) }

func TestShutdownStopsTheLoopsAndStartRunsThemAgain(t *testing.T) {
	p := NewProxy(t.TempDir(), socketPath(t), nil, slog.New(&logs{}), Timing{Retry: 10 * time.Millisecond}, func(string, any, string, func()) {}, func(string) {})
	p.Start()
	p.Shutdown()
	p.Start()
	p.Shutdown()
}
