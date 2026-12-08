// SPDX-License-Identifier: GPL-3.0-only
// Copyright (c) 2026 Autonomy®

package socketio

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"sync"
	"time"

	"github.com/coder/websocket"
)

// closeLinger is how long a closed polling session waits for the poll that collects its close packet.
const closeLinger = 10 * time.Second

// Handshake is what the client's first HTTP request carried, as Flask-SocketIO's request does.
type Handshake struct {
	Query      url.Values
	Header     http.Header
	RemoteAddr string
}

// outPacket is one Engine.IO packet to deliver: text, or a binary message.
type outPacket struct {
	data   []byte
	binary bool
}

func (p outPacket) size() int { return len(p.data) + 1 }

// session is one Engine.IO connection and the Socket.IO sockets of the namespaces it joined.
type session struct {
	srv       *Server
	id        string
	handshake *Handshake
	ctx       context.Context
	cancel    context.CancelFunc

	// wmu serializes websocket writes. Lock order: wmu before mu, never the reverse.
	wmu sync.Mutex

	mu           sync.Mutex
	closed       bool
	transport    string
	ws           *websocket.Conn
	upgrading    bool
	wsUpgraded   bool
	queue        []outPacket
	queueBytes   int
	pollActive   bool
	pollWake     chan struct{}
	closePacket  byte
	lingering    bool
	awaitingPong bool
	pingTimer    *time.Timer
	connectTimer *time.Timer
	sockets      map[string]*Socket
	everJoined   bool
	// binary is the BINARY_EVENT or BINARY_ACK waiting for its attachments.
	binary *partialPacket

	// dispatch serializes Socket.IO packet handling, so handlers run in arrival order.
	dispatch sync.Mutex
}

func newSession(srv *Server, id, transport string, handshake *Handshake) *session {
	ctx, cancel := context.WithCancel(context.Background())
	return &session{srv: srv, id: id, handshake: handshake, ctx: ctx, cancel: cancel, transport: transport,
		sockets: make(map[string]*Socket)}
}

func (s *session) attachWebsocket(conn *websocket.Conn) {
	s.mu.Lock()
	s.ws = conn
	s.mu.Unlock()
}

func (s *session) upgraded() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.wsUpgraded
}

// start arms the ping cycle and the namespace connect timeout.
func (s *session) start() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return
	}
	s.pingTimer = time.AfterFunc(s.srv.cfg.PingInterval, s.onPingTimer)
	s.connectTimer = time.AfterFunc(s.srv.cfg.ConnectTimeout, func() {
		s.mu.Lock()
		joined := s.everJoined
		s.mu.Unlock()
		if !joined {
			s.close(ReasonTransportClose, true)
		}
	})
}

func (s *session) onPingTimer() {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return
	}
	if s.awaitingPong {
		s.mu.Unlock()
		s.close(ReasonPingTimeout, true)
		return
	}
	s.awaitingPong = true
	s.pingTimer.Reset(s.srv.cfg.PingTimeout)
	s.mu.Unlock()
	_ = s.send(outPacket{data: []byte{'2'}})
}

func (s *session) onPong() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed || !s.awaitingPong {
		return
	}
	s.awaitingPong = false
	s.pingTimer.Reset(s.srv.cfg.PingInterval)
}

// wakePollLocked releases a pending long poll. Callers hold mu.
func (s *session) wakePollLocked() {
	if !s.pollActive {
		return
	}
	select {
	case s.pollWake <- struct{}{}:
	default:
	}
}

func (s *session) send(packet outPacket) error { return s.sendAll([]outPacket{packet}) }

// sendAll delivers packets back to back: written to the websocket, or queued for the next poll.
func (s *session) sendAll(packets []outPacket) error {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return ErrDisconnected
	}
	if s.transport == transportWebsocket {
		conn := s.ws
		s.mu.Unlock()
		s.wmu.Lock()
		var err error
		for _, packet := range packets {
			if err = s.writeWSLocked(conn, packet); err != nil {
				break
			}
		}
		s.wmu.Unlock()
		if err != nil {
			s.close(ReasonTransportError, false)
			return ErrDisconnected
		}
		return nil
	}
	size := 0
	for _, packet := range packets {
		size += packet.size()
	}
	if len(s.queue)+len(packets) > s.srv.cfg.MaxQueuedPackets || s.queueBytes+size > s.srv.cfg.MaxQueuedBytes {
		s.mu.Unlock()
		s.close(ReasonTransportError, true)
		return ErrQueueFull
	}
	s.queue = append(s.queue, packets...)
	s.queueBytes += size
	s.wakePollLocked()
	s.mu.Unlock()
	return nil
}

func (s *session) writeWS(conn *websocket.Conn, packet outPacket) error {
	s.wmu.Lock()
	defer s.wmu.Unlock()
	return s.writeWSLocked(conn, packet)
}

func (s *session) writeWSLocked(conn *websocket.Conn, packet outPacket) error {
	ctx, cancel := context.WithTimeout(s.ctx, s.srv.cfg.PingTimeout)
	defer cancel()
	kind := websocket.MessageText
	if packet.binary {
		kind = websocket.MessageBinary
	}
	return conn.Write(ctx, kind, packet.data)
}

// drainLocked joins the queued packets into one polling payload. Callers hold mu.
func (s *session) drainLocked() []byte {
	if len(s.queue) == 0 {
		return nil
	}
	body := make([]byte, 0, s.queueBytes+len(s.queue))
	for i, packet := range s.queue {
		if i > 0 {
			body = append(body, recordSeparator)
		}
		if packet.binary {
			body = append(body, 'b')
			body = base64.StdEncoding.AppendEncode(body, packet.data)
		} else {
			body = append(body, packet.data...)
		}
	}
	s.queue = nil
	s.queueBytes = 0
	return body
}

// closingBodyLocked is the next polling payload of a closed session: what is still queued, then the
// close packet. done reports that the session has nothing left to hand over.
func (s *session) closingBodyLocked() (body []byte, done bool) {
	if s.lingering {
		if body = s.drainLocked(); body != nil {
			return body, false
		}
		s.lingering = false
	}
	return []byte{s.closePacket}, true
}

func (s *session) servePoll(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	if s.closed {
		if !s.lingering {
			s.mu.Unlock()
			s.srv.write(w, r, badRequest("Invalid session "+s.id))
			return
		}
		body, done := s.closingBodyLocked()
		s.mu.Unlock()
		if done {
			s.srv.remove(s.id)
		}
		s.srv.write(w, r, payloadResponse(body))
		return
	}
	if s.pollActive {
		s.mu.Unlock()
		s.close(ReasonTransportError, false)
		s.srv.write(w, r, badRequest(""))
		return
	}
	if s.upgrading {
		s.mu.Unlock()
		s.srv.write(w, r, payloadResponse([]byte{'6'}))
		return
	}
	if body := s.drainLocked(); body != nil {
		s.mu.Unlock()
		s.srv.write(w, r, payloadResponse(body))
		return
	}
	wake := make(chan struct{}, 1)
	s.pollActive = true
	s.pollWake = wake
	s.mu.Unlock()

	aborted := false
	timeout := time.NewTimer(s.srv.cfg.PingInterval + s.srv.cfg.PingTimeout)
	defer timeout.Stop()
	select {
	case <-wake:
	case <-timeout.C:
	case <-r.Context().Done():
		aborted = true
	}

	s.mu.Lock()
	s.pollActive = false
	s.pollWake = nil
	var body []byte
	done := false
	if s.closed {
		body, done = s.closingBodyLocked()
	} else if body = s.drainLocked(); body == nil {
		body = []byte{'6'}
	}
	s.mu.Unlock()
	if done {
		s.srv.remove(s.id)
	}

	if aborted {
		s.close(ReasonTransportError, false)
		return
	}
	s.srv.write(w, r, payloadResponse(body))
}

func (s *session) servePost(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	usable := !s.closed && s.transport == transportPolling
	s.mu.Unlock()
	if !usable {
		s.srv.write(w, r, badRequest(""))
		return
	}
	if r.ContentLength > s.srv.cfg.MaxPayload {
		s.close(ReasonTransportError, true)
		s.srv.write(w, r, badRequest(""))
		return
	}
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, s.srv.cfg.MaxPayload))
	if err != nil {
		s.close(ReasonTransportError, true)
		s.srv.write(w, r, badRequest(""))
		return
	}
	if len(body) > 0 && bytes.Count(body, []byte{recordSeparator}) < maxDecodePackets {
		for len(body) > 0 {
			packet := body
			if i := bytes.IndexByte(body, recordSeparator); i >= 0 {
				packet, body = body[:i], body[i+1:]
			} else {
				body = nil
			}
			if len(packet) > 0 && packet[0] == 'b' {
				decoded, err := base64.StdEncoding.DecodeString(string(packet[1:]))
				if err == nil {
					s.onBinary(decoded)
				}
				continue
			}
			s.onPacket(packet)
		}
	}
	s.srv.write(w, r, okResponse())
}

// serveUpgrade runs the polling to websocket upgrade: probe, noop to the pending poll, switch, flush.
func (s *session) serveUpgrade(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	if s.closed || s.transport != transportPolling || s.upgrading {
		s.mu.Unlock()
		s.srv.write(w, r, badRequest(""))
		return
	}
	s.upgrading = true
	s.mu.Unlock()

	abort := func(conn *websocket.Conn) {
		s.mu.Lock()
		s.upgrading = false
		s.mu.Unlock()
		if conn != nil {
			_ = conn.CloseNow()
		}
	}

	conn, err := websocket.Accept(w, r, &websocket.AcceptOptions{InsecureSkipVerify: true})
	if err != nil {
		abort(nil)
		return
	}
	conn.SetReadLimit(s.srv.cfg.MaxPayload)

	probeCtx, cancelProbe := context.WithTimeout(s.ctx, s.srv.cfg.UpgradeTimeout)
	for {
		kind, data, err := conn.Read(probeCtx)
		if err != nil {
			cancelProbe()
			abort(conn)
			return
		}
		if kind != websocket.MessageText {
			continue
		}
		if string(data) == "2probe" {
			if err := s.writeWS(conn, outPacket{data: []byte("3probe")}); err != nil {
				cancelProbe()
				abort(conn)
				return
			}
			s.mu.Lock()
			s.wakePollLocked()
			s.mu.Unlock()
			continue
		}
		if string(data) == "5" {
			break
		}
	}
	cancelProbe()

	s.wmu.Lock()
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		s.wmu.Unlock()
		_ = conn.CloseNow()
		return
	}
	s.transport = transportWebsocket
	s.ws = conn
	s.upgrading = false
	s.wsUpgraded = true
	queued := s.queue
	s.queue = nil
	s.queueBytes = 0
	s.wakePollLocked()
	s.mu.Unlock()
	var writeErr error
	for _, packet := range queued {
		if writeErr = s.writeWSLocked(conn, packet); writeErr != nil {
			break
		}
	}
	s.wmu.Unlock()
	if writeErr != nil {
		s.close(ReasonTransportError, false)
		return
	}
	s.readLoop(conn)
}

func (s *session) readLoop(conn *websocket.Conn) {
	for {
		kind, data, err := conn.Read(s.ctx)
		if err != nil {
			reason := ReasonTransportClose
			if errors.Is(err, websocket.ErrMessageTooBig) {
				reason = ReasonTransportError
			}
			s.close(reason, false)
			return
		}
		if kind == websocket.MessageBinary {
			s.onBinary(data)
			continue
		}
		s.onPacket(data)
	}
}

func (s *session) onPacket(packet []byte) {
	if len(packet) == 0 {
		return
	}
	switch packet[0] {
	case '1':
		s.close(ReasonClientDisconnect, false)
	case '2':
		_ = s.send(outPacket{data: append([]byte{'3'}, packet[1:]...)})
	case '3':
		s.onPong()
	case '4':
		s.onMessage(packet[1:])
	case '5':
		_ = s.send(outPacket{data: []byte{'6'}})
	}
}

// close ends the session once. serverInitiated selects a close frame or packet over an abrupt drop.
func (s *session) close(reason string, serverInitiated bool) {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return
	}
	s.closed = true
	if s.pingTimer != nil {
		s.pingTimer.Stop()
	}
	if s.connectTimer != nil {
		s.connectTimer.Stop()
	}
	conn := s.ws
	sockets := make([]*Socket, 0, len(s.sockets))
	for _, sock := range s.sockets {
		sockets = append(sockets, sock)
	}
	s.sockets = map[string]*Socket{}
	s.binary = nil
	s.closePacket = '6'
	if serverInitiated {
		s.closePacket = '1'
	}
	polling := s.transport == transportPolling
	if !polling || !serverInitiated {
		s.queue = nil
		s.queueBytes = 0
	}
	s.lingering = polling && serverInitiated && !(s.pollActive && len(s.queue) == 0)
	lingering := s.lingering
	s.wakePollLocked()
	s.mu.Unlock()

	if lingering {
		time.AfterFunc(closeLinger, func() {
			s.mu.Lock()
			s.lingering = false
			s.queue = nil
			s.queueBytes = 0
			s.mu.Unlock()
			s.srv.remove(s.id)
		})
	} else {
		s.srv.remove(s.id)
	}

	switch {
	case conn == nil:
		s.cancel()
	case serverInitiated:
		go func() {
			_ = conn.Close(websocket.StatusNormalClosure, "")
			s.cancel()
		}()
	default:
		_ = conn.CloseNow()
		s.cancel()
	}

	for _, sock := range sockets {
		sock.handleClose(reason)
	}
}

func appendUint(dst []byte, v uint64) []byte { return strconv.AppendUint(dst, v, 10) }
