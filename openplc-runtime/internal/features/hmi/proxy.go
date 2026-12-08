// SPDX-License-Identifier: GPL-3.0-only
// Copyright (c) 2026 Autonomy®

package hmi

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"os"
	"sync"
	"time"

	"github.com/Autonomy-Logic/openplc-runtime/openplc-runtime/internal/auth"
	"github.com/Autonomy-Logic/openplc-runtime/openplc-runtime/internal/httpx"
)

// Viewer-facing states of the hmi_status event.
const (
	StateLive        = "live"
	StateStopped     = "stopped"
	StateOutOfDate   = "out_of_date"
	StateBusy        = "busy"
	StateUnavailable = "unavailable"
)

// PolicyKey is the access.py key of the HMI.
const PolicyKey = "hmi"

// Timing holds the intervals of hmi_proxy.py; zero fields take its values.
type Timing struct {
	Reverify    time.Duration // REVERIFY_INTERVAL_S
	Retry       time.Duration // RETRY_INTERVAL_S
	HostSend    time.Duration // HOST_SEND_TIMEOUT_S
	AckTimeout  time.Duration // ACK_TIMEOUT_S
	MinEmitWait time.Duration
}

func (t Timing) withDefaults() Timing {
	if t.Reverify <= 0 {
		t.Reverify = 5 * time.Second
	}
	if t.Retry <= 0 {
		t.Retry = time.Second
	}
	if t.HostSend <= 0 {
		t.HostSend = 2 * time.Second
	}
	if t.AckTimeout <= 0 {
		t.AckTimeout = time.Second
	}
	if t.MinEmitWait <= 0 {
		t.MinEmitWait = 10 * time.Millisecond
	}
	return t
}

// Tokens is what the HMI needs from the account store; *auth.Store implements it.
type Tokens interface {
	Verify(ctx context.Context, token string) (*auth.User, *auth.Claims, error)
	DecodeToken(token string, allowExpired bool) (*auth.Claims, error)
	TokenRevoked(ctx context.Context, c *auth.Claims) (bool, error)
	UserBySubject(ctx context.Context, sub string) (*auth.User, error)
	OnRotation(listener auth.RotationListener)
}

// Emitter sends event to the socket sid; callback, when not nil, runs on the client's acknowledgement.
type Emitter func(event string, data any, sid string, callback func())

// Disconnecter is server.disconnect(sid, namespace="/api/hmi").
type Disconnecter func(sid string)

// Viewer is one browser socket on /api/hmi.
type Viewer struct {
	SID      string
	ID       uint32
	Username string
	Role     string

	// token is guarded by Proxy.mu.
	token string

	// mu is the viewer's lock: open state, ordering. Lock order: Viewer.mu, Proxy.sendMu, Proxy.mu.
	mu           sync.Mutex
	wantsOpen    bool
	openEpoch    int64
	hasOpenEpoch bool
	closed       bool
	opened       bool
	nextN        int64
	pending      map[int64]Event

	// Guarded by Proxy.mu.
	status      string
	batch       *ValuesBatch
	batchSeq    int
	inFlight    int
	hasInFlight bool
	sentAt      time.Time
}

func newViewer(sid string, id uint32, username, role, token string) *Viewer {
	return &Viewer{SID: sid, ID: id, Username: username, Role: role, token: token, pending: map[int64]Event{}}
}

// order is Viewer.order: the events ready to forward, in n order; call with v.mu held.
func (v *Viewer) order(n int64, event Event, logger *slog.Logger) []Event {
	if _, held := v.pending[n]; n < v.nextN || held {
		return nil
	}
	v.pending[n] = event
	if len(v.pending) > MaxPending {
		skippedTo := n
		for pending := range v.pending {
			skippedTo = min(skippedTo, pending)
		}
		logger.Warn(fmt.Sprintf("HMI viewer %s: events %d-%d never arrived, skipped", v.Username, v.nextN, skippedTo-1))
		v.nextN = skippedTo
	}
	var ready []Event
	for {
		item, held := v.pending[v.nextN]
		if !held {
			return ready
		}
		delete(v.pending, v.nextN)
		v.nextN++
		if item != nil {
			ready = append(ready, item)
		}
	}
}

// offerValues merges a batch into the values not yet delivered; another screen replaces them.
func (v *Viewer) offerValues(batch *ValuesBatch) {
	if v.batch == nil || v.batch.Page != batch.Page {
		v.batch = batch
	} else {
		for tag, value := range batch.Values {
			v.batch.Values[tag] = value
		}
		v.batch.Writes = batch.Writes
	}
	v.batchSeq++
}

// takeValues returns the values to deliver when none are in flight or the last ones timed out.
func (v *Viewer) takeValues(now time.Time, ackTimeout time.Duration) (int, []byte, bool) {
	if v.batch == nil {
		return 0, nil, false
	}
	if v.hasInFlight && now.Sub(v.sentAt) < ackTimeout {
		return 0, nil, false
	}
	batch := v.batch
	v.batch = nil
	v.inFlight, v.hasInFlight = v.batchSeq, true
	v.sentAt = now
	return v.batchSeq, batch.Pack(), true
}

// acknowledge clears the batch in flight when seq is it; true when another may go.
func (v *Viewer) acknowledge(seq int) bool {
	if !v.hasInFlight || v.inFlight != seq {
		return false
	}
	v.hasInFlight = false
	return v.batch != nil
}

// Proxy is HmiProxy: the viewers, the host connection and the values emitter of /api/hmi.
type Proxy struct {
	dir        string
	socketPath string
	timing     Timing
	tokens     Tokens
	logger     *slog.Logger
	emit       Emitter
	disconnect Disconnecter
	// handleStatus is hostStatus, replaceable in tests.
	handleStatus func(code byte)

	mu      sync.Mutex
	sendMu  sync.Mutex
	wake    chan struct{}
	viewers map[string]*Viewer
	byID    map[uint32]*Viewer
	order   []string
	nextID  uint32
	host    net.Conn
	epoch   int64
	build   string
	// hostState is "" (None) until the host connects or is found gone.
	hostState string
	running   bool
	stop      chan struct{}
	wg        sync.WaitGroup
}

// NewProxy returns a proxy serving the HMI built in dir through the host socket at socketPath.
func NewProxy(dir, socketPath string, tokens Tokens, logger *slog.Logger, timing Timing, emit Emitter, disconnect Disconnecter) *Proxy {
	if logger == nil {
		logger = slog.Default()
	}
	p := &Proxy{
		dir: dir, socketPath: socketPath, timing: timing.withDefaults(), tokens: tokens, logger: logger,
		emit: emit, disconnect: disconnect, wake: make(chan struct{}, 1),
		viewers: map[string]*Viewer{}, byID: map[uint32]*Viewer{}, nextID: 1,
	}
	p.handleStatus = p.hostStatus
	return p
}

// Start runs the host connection, emitter and re-verification loops.
func (p *Proxy) Start() {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.running {
		return
	}
	p.running = true
	p.stop = make(chan struct{})
	for _, loop := range []func(stop <-chan struct{}){p.hostLoop, p.emitLoop, p.verifyLoop} {
		p.wg.Add(1)
		go func() {
			defer p.wg.Done()
			loop(p.stop)
		}()
	}
}

// Shutdown stops the loops and closes the host connection.
func (p *Proxy) Shutdown() {
	p.mu.Lock()
	if !p.running {
		p.mu.Unlock()
		return
	}
	p.running = false
	close(p.stop)
	p.mu.Unlock()
	p.notify()
	p.closeHost()
	done := make(chan struct{})
	go func() {
		p.wg.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
	}
}

func (p *Proxy) notify() {
	select {
	case p.wake <- struct{}{}:
	default:
	}
}

// Viewer returns the viewer of socket sid, nil when none.
func (p *Proxy) Viewer(sid string) *Viewer {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.viewers[sid]
}

// Viewers returns every connected viewer, in connection order.
func (p *Proxy) Viewers() []*Viewer {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.viewersLocked()
}

func (p *Proxy) viewersLocked() []*Viewer {
	out := make([]*Viewer, 0, len(p.viewers))
	for _, sid := range p.order {
		if v := p.viewers[sid]; v != nil {
			out = append(out, v)
		}
	}
	return out
}

// Token returns the token a viewer holds.
func (p *Proxy) Token(v *Viewer) string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return v.token
}

// AddViewer is add_viewer: it registers a viewer and sends it the current state.
func (p *Proxy) AddViewer(sid, username, role, token string) *Viewer {
	p.mu.Lock()
	for {
		if _, taken := p.byID[p.nextID]; !taken && p.nextID != 0 {
			break
		}
		p.nextID++
	}
	v := newViewer(sid, p.nextID, username, role, token)
	p.nextID++
	p.viewers[sid] = v
	p.byID[v.ID] = v
	p.order = append(p.order, sid)
	count := len(p.viewers)
	connected := p.host != nil
	hostState := p.hostState
	p.mu.Unlock()
	p.logger.Info(fmt.Sprintf("HMI viewer connected: %s (%s), %d viewers", username, role, count))
	if !connected {
		p.setStatus(v, p.offlineState(), false)
	} else if hostState == StateOutOfDate {
		p.setStatus(v, StateOutOfDate, false)
	}
	return v
}

// RemoveViewer is remove_viewer: it drops the viewer of sid and closes it on the host.
func (p *Proxy) RemoveViewer(sid string) {
	p.mu.Lock()
	v := p.viewers[sid]
	if v == nil {
		p.mu.Unlock()
		return
	}
	delete(p.viewers, sid)
	delete(p.byID, v.ID)
	for i, held := range p.order {
		if held == sid {
			p.order = append(p.order[:i], p.order[i+1:]...)
			break
		}
	}
	count := len(p.viewers)
	p.mu.Unlock()
	v.mu.Lock()
	v.closed = true
	if p.openOnHost(v) {
		p.sendHost(encodeClose(v.ID))
	}
	v.hasOpenEpoch = false
	v.opened = false
	v.mu.Unlock()
	p.logger.Info(fmt.Sprintf("HMI viewer left: %s, %d viewers", v.Username, count))
}

// FollowRotation is follow_rotation: viewers holding the renewed token take its successor.
func (p *Proxy) FollowRotation(oldJTI, newToken string) {
	for _, v := range p.Viewers() {
		claims, err := p.tokens.DecodeToken(p.Token(v), true)
		if err != nil {
			continue
		}
		if claims.JTI == oldJTI {
			p.mu.Lock()
			v.token = newToken
			p.mu.Unlock()
			p.logger.Info(fmt.Sprintf("HMI viewer %s: token followed a renewal", v.Username))
		}
	}
}

// TokenInForce is token_in_force: signature, revocation, session, account and role, not expiry.
func (p *Proxy) TokenInForce(v *Viewer) bool {
	claims, err := p.tokens.DecodeToken(p.Token(v), true)
	if err != nil {
		p.logger.Warn(fmt.Sprintf("HMI viewer %s: token did not verify: %s", v.Username, err))
		return false
	}
	ctx := context.Background()
	revoked := claims.Type != "access"
	if !revoked {
		revoked, err = p.tokens.TokenRevoked(ctx, claims)
		if err != nil {
			p.logger.Warn(fmt.Sprintf("HMI viewer %s: token could not be checked: %s", v.Username, err))
			return false
		}
	}
	if revoked {
		p.logger.Info(fmt.Sprintf("HMI viewer %s: token no longer in force", v.Username))
		return false
	}
	user, err := p.tokens.UserBySubject(ctx, claims.Sub)
	if err != nil {
		p.logger.Warn(fmt.Sprintf("HMI viewer %s: token could not be checked: %s", v.Username, err))
		return false
	}
	if user == nil || !httpx.May(user.Role, PolicyKey) {
		p.logger.Info(fmt.Sprintf("HMI viewer %s: account gone or role refused", v.Username))
		return false
	}
	if user.Role != v.Role {
		p.logger.Info(fmt.Sprintf("HMI viewer %s: role changed, closing the viewer", v.Username))
		return false
	}
	return true
}

// ReverifyAll is reverify_all: every viewer whose token is refused is disconnected.
func (p *Proxy) ReverifyAll() {
	var refused []string
	for _, v := range p.Viewers() {
		if !p.TokenInForce(v) {
			refused = append(refused, v.SID)
		}
	}
	for _, sid := range refused {
		p.disconnect(sid)
	}
}

// HandleInput is handle_input: it validates, orders and forwards one client event of sid.
func (p *Proxy) HandleInput(sid string, data any) {
	v := p.Viewer(sid)
	if v == nil {
		return
	}
	if !p.TokenInForce(v) {
		p.disconnect(sid)
		return
	}
	n, ok := SequenceOf(data)
	if !ok {
		p.logger.Warn(fmt.Sprintf("HMI viewer %s: event without a valid sequence dropped", v.Username))
		return
	}
	event := ParseEvent(data)
	switch e := event.(type) {
	case nil:
		p.logger.Warn(fmt.Sprintf("HMI viewer %s: invalid event %d dropped", v.Username, n))
	case ShowEvent:
		if e.Page == NoID {
			p.logger.Warn(fmt.Sprintf("HMI viewer %s: invalid event %d forwarded as a request to refuse", v.Username, n))
		}
	case WriteEvent:
		if e.Tag == NoID {
			p.logger.Warn(fmt.Sprintf("HMI viewer %s: invalid event %d forwarded as a request to refuse", v.Username, n))
		}
	}
	v.mu.Lock()
	defer v.mu.Unlock()
	for _, ready := range v.order(n, event, p.logger) {
		p.forward(v, ready)
	}
}

// openOnHost tells whether the viewer's OPEN went out on the current host connection.
func (p *Proxy) openOnHost(v *Viewer) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return v.hasOpenEpoch && v.openEpoch == p.epoch
}

func shortBuild(build string) string {
	if build == "" {
		build = "none"
	}
	return build[:min(12, len(build))]
}

// forward sends one ordered event to the host; call with v.mu held.
func (p *Proxy) forward(v *Viewer, event Event) {
	if v.closed {
		return
	}
	if _, isOpen := event.(OpenEvent); isOpen {
		v.wantsOpen = true
		if p.openOnHost(v) {
			p.sendHost(encodeClose(v.ID))
			v.hasOpenEpoch = false
			v.opened = false
		}
		p.open(v)
		return
	}
	p.mu.Lock()
	epoch, build := p.epoch, p.build
	p.mu.Unlock()
	if !v.hasOpenEpoch || v.openEpoch != epoch {
		return
	}
	if named := buildOfEvent(event); build == "" || named != build {
		kind := "write"
		if _, isShow := event.(ShowEvent); isShow {
			kind = "show"
		}
		p.logger.Warn(fmt.Sprintf("HMI viewer %s: %s of HMI build %s dropped, the host serves %s",
			v.Username, kind, shortBuild(named), shortBuild(build)))
		return
	}
	p.sendHostOn(EncodeEvent(v.ID, event), epoch, true)
}

// open sends OPEN; call with v.mu held.
func (p *Proxy) open(v *Viewer) {
	if v.closed || !v.wantsOpen {
		return
	}
	p.mu.Lock()
	v.batch = nil
	p.mu.Unlock()
	epoch, sent := p.sendHostOn(EncodeOpen(v.ID, RoleCodes[v.Role], v.Username), 0, false)
	v.openEpoch, v.hasOpenEpoch = epoch, sent
}

func (p *Proxy) offlineState() string {
	if Installed(p.dir) {
		return StateStopped
	}
	return StateUnavailable
}

type statusPayload struct {
	State string `json:"state"`
}

type livePayload struct {
	State string  `json:"state"`
	Role  int     `json:"role"`
	Build *string `json:"build"`
}

type refusedPayload struct {
	What string `json:"what"`
	ID   uint16 `json:"id"`
}

func (p *Proxy) setStatus(v *Viewer, state string, force bool) {
	p.mu.Lock()
	if v.status == state && !force {
		p.mu.Unlock()
		return
	}
	v.status = state
	build := p.build
	p.mu.Unlock()
	var payload any = statusPayload{state}
	if state == StateLive {
		live := livePayload{State: state, Role: RoleCodes[v.Role]}
		if build != "" {
			live.Build = &build
		}
		payload = live
	}
	p.emit("hmi_status", payload, v.SID, nil)
}

type outgoing struct {
	viewer  *Viewer
	seq     int
	payload []byte
}

func (p *Proxy) emitLoop(stop <-chan struct{}) {
	for {
		select {
		case <-stop:
			return
		default:
		}
		var batch []outgoing
		p.mu.Lock()
		now := time.Now()
		wait := p.timing.AckTimeout
		for _, v := range p.viewersLocked() {
			if seq, payload, taken := v.takeValues(now, p.timing.AckTimeout); taken {
				batch = append(batch, outgoing{v, seq, payload})
			} else if v.batch != nil {
				wait = min(wait, max(p.timing.MinEmitWait, p.timing.AckTimeout-now.Sub(v.sentAt)))
			}
		}
		p.mu.Unlock()
		if len(batch) == 0 {
			timer := time.NewTimer(wait)
			select {
			case <-p.wake:
			case <-timer.C:
			case <-stop:
			}
			timer.Stop()
			continue
		}
		for _, out := range batch {
			p.emit("hmi_values", out.payload, out.viewer.SID, p.ackCallback(out.viewer, out.seq))
		}
	}
}

func (p *Proxy) ackCallback(v *Viewer, seq int) func() {
	return func() {
		p.mu.Lock()
		more := v.acknowledge(seq)
		p.mu.Unlock()
		if more {
			p.notify()
		}
	}
}

// sendHost sends one message to the host; false when it is not connected or the send failed.
func (p *Proxy) sendHost(message []byte) bool {
	_, sent := p.sendHostOn(message, 0, false)
	return sent
}

// sendHostOn sends one message and returns the epoch of the connection it went out on; with
// onlyEpoch it sends only while that connection is the current one.
func (p *Proxy) sendHostOn(message []byte, onlyEpoch int64, restrict bool) (int64, bool) {
	p.sendMu.Lock()
	p.mu.Lock()
	host, epoch := p.host, p.epoch
	p.mu.Unlock()
	if host == nil || (restrict && onlyEpoch != epoch) {
		p.sendMu.Unlock()
		return 0, false
	}
	_ = host.SetWriteDeadline(time.Now().Add(p.timing.HostSend))
	_, err := host.Write(message)
	if err == nil {
		p.sendMu.Unlock()
		return epoch, true
	}
	p.logger.Warn(fmt.Sprintf("HMI host send failed: %s", err))
	p.sendMu.Unlock()
	p.closeHost()
	return 0, false
}

func (p *Proxy) closeHost() {
	p.mu.Lock()
	host := p.host
	p.host = nil
	p.mu.Unlock()
	if host != nil {
		_ = host.Close()
	}
}

func (p *Proxy) connectHost() net.Conn {
	info, err := os.Lstat(p.socketPath)
	if err != nil {
		return nil
	}
	folder, err := os.Lstat(parentDir(p.socketPath))
	if err != nil {
		return nil
	}
	if info.Mode()&os.ModeSocket == 0 {
		return nil
	}
	if !ownerOnly(info, folder) {
		p.logger.Warn(fmt.Sprintf("HMI host socket %s is not owner-only, not used", p.socketPath))
		return nil
	}
	conn, err := net.DialTimeout("unix", p.socketPath, p.timing.HostSend)
	if err != nil {
		return nil
	}
	return conn
}

func waitOrStop(stop <-chan struct{}, d time.Duration) bool {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-stop:
		return true
	case <-timer.C:
		return false
	}
}

func (p *Proxy) hostLoop(stop <-chan struct{}) {
	for {
		select {
		case <-stop:
			return
		default:
		}
		conn := p.connectHost()
		if conn == nil {
			p.hostGone()
			if waitOrStop(stop, p.timing.Retry) {
				return
			}
			continue
		}
		p.logger.Info("HMI host connected")
		p.hostUp(conn)
		err := p.readHost(conn, stop)
		var protocolErr *ProtocolError
		var handlerErr *handlerFailure
		switch {
		case err == nil:
		case errors.As(err, &protocolErr):
			p.logger.Warn(fmt.Sprintf("HMI host sent a malformed message (%s), reconnecting", protocolErr))
		case errors.As(err, &handlerErr):
			p.logger.Error("HMI host message could not be handled, reconnecting", "err", handlerErr.cause)
		default:
			p.logger.Info(fmt.Sprintf("HMI host connection lost: %s", err))
		}
		p.closeHost()
		_ = conn.Close()
		p.hostGone()
		if waitOrStop(stop, p.timing.Retry) {
			return
		}
	}
}

func (p *Proxy) hostUp(conn net.Conn) {
	build := HMIBuildID(p.dir, p.logger)
	p.sendMu.Lock()
	p.mu.Lock()
	p.host = conn
	p.epoch++
	p.build = build
	p.hostState = ""
	viewers := p.viewersLocked()
	p.mu.Unlock()
	p.sendMu.Unlock()
	for _, v := range viewers {
		v.mu.Lock()
		if !p.openOnHost(v) {
			v.opened = false
			p.open(v)
		}
		v.mu.Unlock()
	}
}

func (p *Proxy) hostGone() {
	state := p.offlineState()
	p.mu.Lock()
	if p.hostState == state {
		p.mu.Unlock()
		return
	}
	p.hostState = state
	viewers := p.viewersLocked()
	p.mu.Unlock()
	for _, v := range viewers {
		v.mu.Lock()
		v.hasOpenEpoch = false
		v.opened = false
		v.mu.Unlock()
		p.mu.Lock()
		v.batch = nil
		p.mu.Unlock()
		p.setStatus(v, state, false)
	}
}

// handlerFailure is a host message whose handling failed for a reason other than its format.
type handlerFailure struct{ cause any }

func (h *handlerFailure) Error() string { return fmt.Sprint(h.cause) }

// readHost reads messages until the host closes, stop is closed or a message is malformed.
func (p *Proxy) readHost(conn net.Conn, stop <-chan struct{}) error {
	head := make([]byte, 5)
	for {
		select {
		case <-stop:
			return nil
		default:
		}
		if _, err := io.ReadFull(conn, head); err != nil {
			return p.readEnd(err, stop)
		}
		length := binary.LittleEndian.Uint32(head)
		if length < 1 || length > MaxMessage {
			return &ProtocolError{fmt.Sprintf("message length %d", length)}
		}
		payload := make([]byte, length-1)
		if _, err := io.ReadFull(conn, payload); err != nil {
			return p.readEnd(err, stop)
		}
		if err := p.dispatchSafely(head[4], payload); err != nil {
			return err
		}
	}
}

func (p *Proxy) readEnd(err error, stop <-chan struct{}) error {
	select {
	case <-stop:
		return nil
	default:
	}
	if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
		p.logger.Info("HMI host closed the connection")
		return nil
	}
	return err
}

func (p *Proxy) dispatchSafely(msgType byte, payload []byte) (err error) {
	defer func() {
		if cause := recover(); cause != nil {
			err = &handlerFailure{cause}
		}
	}()
	return p.dispatch(msgType, payload)
}

func (p *Proxy) viewerByID(payload []byte) *Viewer {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.byID[binary.LittleEndian.Uint32(payload)]
}

func (p *Proxy) dispatch(msgType byte, payload []byte) error {
	switch msgType {
	case MsgValues:
		viewerID, batch, err := ParseValues(payload)
		if err != nil {
			return err
		}
		p.mu.Lock()
		v := p.byID[viewerID]
		if v != nil {
			v.offerValues(batch)
		}
		p.mu.Unlock()
		if v != nil {
			p.notify()
		}
	case MsgStatus:
		if len(payload) != 1 || (payload[0] != HostStatusLive && payload[0] != HostStatusOutOfDate) {
			return &ProtocolError{"bad STATUS"}
		}
		p.mu.Lock()
		handle := p.handleStatus
		p.mu.Unlock()
		handle(payload[0])
	case MsgRefused:
		what, known := byte(0), false
		if len(payload) == 7 {
			what = payload[4]
			_, known = refusedWhat[what]
		}
		if !known {
			return &ProtocolError{"bad REFUSED"}
		}
		if v := p.viewerByID(payload); v != nil {
			which := binary.LittleEndian.Uint16(payload[5:])
			p.logger.Warn(fmt.Sprintf("HMI viewer %s: the host refused %s %d", v.Username, refusedWhat[what], which))
			p.emit("hmi_refused", refusedPayload{refusedWhat[what], which}, v.SID, nil)
		}
	case MsgOpened, MsgBusy:
		if len(payload) != 4 {
			return &ProtocolError{"bad OPENED/BUSY"}
		}
		v := p.viewerByID(payload)
		if v == nil {
			return nil
		}
		v.mu.Lock()
		v.opened = msgType == MsgOpened
		if msgType != MsgOpened {
			v.hasOpenEpoch = false
			v.wantsOpen = false
		}
		v.mu.Unlock()
		if msgType == MsgOpened {
			p.setStatus(v, StateLive, true)
		} else {
			p.logger.Warn(fmt.Sprintf("HMI host busy, viewer %s not served", v.Username))
			p.mu.Lock()
			v.batch = nil
			p.mu.Unlock()
			p.setStatus(v, StateBusy, true)
		}
	default:
		return unknownType(msgType)
	}
	return nil
}

func (p *Proxy) hostStatus(code byte) {
	state := StateLive
	if code != HostStatusLive {
		state = StateOutOfDate
	}
	p.mu.Lock()
	changed := p.hostState != state
	p.hostState = state
	viewers := p.viewersLocked()
	p.mu.Unlock()
	if changed && state == StateOutOfDate {
		p.logger.Warn("HMI is out of date: its program MD5 does not match the PLC program")
	}
	for _, v := range viewers {
		if state == StateOutOfDate {
			v.mu.Lock()
			v.opened = false
			v.mu.Unlock()
			p.setStatus(v, state, false)
			continue
		}
		v.mu.Lock()
		opened := v.opened
		v.mu.Unlock()
		if opened {
			p.setStatus(v, state, false)
		}
	}
}

func (p *Proxy) verifyLoop(stop <-chan struct{}) {
	for !waitOrStop(stop, p.timing.Reverify) {
		p.ReverifyAll()
	}
}
