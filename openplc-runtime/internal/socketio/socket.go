// SPDX-License-Identifier: GPL-3.0-only
// Copyright (c) 2026 Autonomy®

package socketio

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strconv"
	"sync"
	"unicode/utf8"
)

// Socket.IO packet types.
const (
	packetConnect      = '0'
	packetDisconnect   = '1'
	packetEvent        = '2'
	packetAck          = '3'
	packetConnectError = '4'
	packetBinaryEvent  = '5'
	packetBinaryAck    = '6'
)

// EventHandler answers one client event. args are the event's arguments, decoded as
// encoding/json does with UseNumber, binary attachments as []byte. A true result means the event
// was handled: an acknowledgement the client asked for is then sent, with no arguments.
type EventHandler func(s *Socket, args []any) bool

// Namespace holds the handlers of one namespace, like the @socketio.on handlers of Flask-SocketIO.
type Namespace struct {
	// Connect authorises a client; auth is the CONNECT payload, nil when absent or empty. A nil
	// error accepts; a *Refusal refuses with its data; any other error refuses with the default.
	Connect func(s *Socket, auth any) error
	// Disconnect runs once when an accepted socket leaves, whatever the reason.
	Disconnect func(s *Socket, reason string)
	Events     map[string]EventHandler
}

// Refusal is flask_socketio.ConnectionRefusedError: the data of the CONNECT_ERROR packet.
type Refusal struct{ Data any }

func (r *Refusal) Error() string { return fmt.Sprint(r.Data) }

// Refuse is ConnectionRefusedError(message).
func Refuse(message string) *Refusal { return &Refusal{Data: map[string]string{"message": message}} }

// errRejected is what a connect handler returning False sends.
var errRejected = Refuse("Connection rejected by server")

// ErrRejected refuses a connection the way a connect handler that returns False does.
var ErrRejected error = errRejected

// Socket is a client joined to one namespace.
type Socket struct {
	// ID is the Socket.IO sid sent to the client in the CONNECT reply.
	ID        string
	Namespace string
	sess      *session
	ns        *Namespace

	mu        sync.Mutex
	callbacks map[uint64]func(args []any)
	nextAck   uint64
	joined    bool
	isClosed  bool
}

// Handshake is the client's first HTTP request.
func (s *Socket) Handshake() *Handshake { return s.sess.handshake }

// Connected reports whether the socket is still joined.
func (s *Socket) Connected() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return !s.isClosed
}

// PendingCallbacks reports the acknowledgements awaited.
func (s *Socket) PendingCallbacks() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.callbacks)
}

// Emit sends an event; a []byte argument travels as a binary attachment.
func (s *Socket) Emit(event string, args ...any) error {
	packets, err := s.encodeEvent(event, args, 0, false)
	if err != nil {
		return err
	}
	return s.sess.sendAll(packets)
}

// EmitWithCallback sends an event that asks for an acknowledgement; callback receives its
// arguments. When MaxPendingAcks callbacks wait, the oldest is dropped.
func (s *Socket) EmitWithCallback(event string, callback func(args []any), args ...any) error {
	s.mu.Lock()
	if s.isClosed {
		s.mu.Unlock()
		return ErrDisconnected
	}
	s.nextAck++
	id := s.nextAck
	if len(s.callbacks) >= s.sess.srv.cfg.MaxPendingAcks {
		oldest := id
		for pending := range s.callbacks {
			oldest = min(oldest, pending)
		}
		delete(s.callbacks, oldest)
	}
	s.callbacks[id] = callback
	s.mu.Unlock()

	packets, err := s.encodeEvent(event, args, id, true)
	if err == nil {
		err = s.sess.sendAll(packets)
	}
	if err != nil {
		s.mu.Lock()
		delete(s.callbacks, id)
		s.mu.Unlock()
	}
	return err
}

// Disconnect is server.disconnect(sid, namespace): the DISCONNECT packet, then the disconnect
// handler. The Engine.IO connection stays open.
func (s *Socket) Disconnect() {
	s.sess.mu.Lock()
	if s.sess.sockets[s.Namespace] == s {
		delete(s.sess.sockets, s.Namespace)
	}
	s.sess.mu.Unlock()
	s.mu.Lock()
	joined := s.joined && !s.isClosed
	s.mu.Unlock()
	if !joined {
		return
	}
	_ = s.sess.send(outPacket{data: s.header(packetDisconnect, 0, 0, false)})
	s.handleClose(ReasonServerDisconnect)
}

// handleClose runs the disconnect handler once and drops the pending callbacks.
func (s *Socket) handleClose(reason string) {
	s.mu.Lock()
	if s.isClosed {
		s.mu.Unlock()
		return
	}
	s.isClosed = true
	joined := s.joined
	s.callbacks = nil
	s.mu.Unlock()
	if joined && s.ns != nil && s.ns.Disconnect != nil {
		s.ns.Disconnect(s, reason)
	}
}

// header is the start of a packet: type, attachment count, namespace and ack id.
func (s *Socket) header(kind byte, attachments int, id uint64, withID bool) []byte {
	out := []byte{'4', kind}
	if kind == packetBinaryEvent || kind == packetBinaryAck {
		out = strconv.AppendInt(out, int64(attachments), 10)
		out = append(out, '-')
	}
	if s.Namespace != "/" {
		out = append(out, s.Namespace...)
		out = append(out, ',')
	}
	if withID {
		out = appendUint(out, id)
	}
	return out
}

func (s *Socket) encodeEvent(event string, args []any, id uint64, withID bool) ([]outPacket, error) {
	data := make([]any, 0, len(args)+1)
	data = append(data, event)
	var attachments [][]byte
	for _, arg := range args {
		data = append(data, deconstruct(arg, &attachments))
	}
	body, err := pyJSON(data)
	if err != nil {
		return nil, err
	}
	kind := byte(packetEvent)
	if len(attachments) > 0 {
		kind = packetBinaryEvent
	}
	packets := []outPacket{{data: append(s.header(kind, len(attachments), id, withID), body...)}}
	for _, attachment := range attachments {
		packets = append(packets, outPacket{data: attachment, binary: true})
	}
	return packets, nil
}

type placeholder struct {
	Placeholder bool `json:"_placeholder"`
	Num         int  `json:"num"`
}

// deconstruct replaces []byte values by placeholders, as Packet.deconstruct_binary does.
func deconstruct(value any, attachments *[][]byte) any {
	switch v := value.(type) {
	case []byte:
		*attachments = append(*attachments, v)
		return placeholder{true, len(*attachments) - 1}
	case []any:
		out := make([]any, len(v))
		for i, item := range v {
			out[i] = deconstruct(item, attachments)
		}
		return out
	case map[string]any:
		out := make(map[string]any, len(v))
		for key, item := range v {
			out[key] = deconstruct(item, attachments)
		}
		return out
	default:
		return value
	}
}

// pyJSON is json.dumps(value, separators=(",", ":")): no HTML escaping, non-ASCII as \u escapes.
func pyJSON(value any) ([]byte, error) {
	var buf bytes.Buffer
	encoder := json.NewEncoder(&buf)
	encoder.SetEscapeHTML(false)
	if err := encoder.Encode(value); err != nil {
		return nil, err
	}
	raw := bytes.TrimSuffix(buf.Bytes(), []byte{'\n'})
	ascii := true
	for _, b := range raw {
		if b >= utf8.RuneSelf {
			ascii = false
			break
		}
	}
	if ascii {
		return raw, nil
	}
	out := make([]byte, 0, len(raw)+16)
	for len(raw) > 0 {
		r, size := utf8.DecodeRune(raw)
		raw = raw[size:]
		switch {
		case r < utf8.RuneSelf:
			out = append(out, byte(r))
		case r > 0xFFFF:
			r -= 0x10000
			out = fmt.Appendf(out, `\u%04x\u%04x`, 0xD800+(r>>10), 0xDC00+(r&0x3FF))
		default:
			out = fmt.Appendf(out, `\u%04x`, r)
		}
	}
	return out, nil
}

// decodeJSON is json.loads with integers kept exact as json.Number.
func decodeJSON(raw []byte) (any, error) {
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.UseNumber()
	var value any
	if err := decoder.Decode(&value); err != nil {
		return nil, err
	}
	if _, err := decoder.Token(); !errors.Is(err, io.EOF) {
		return nil, errors.New("extra data")
	}
	return value, nil
}

// partialPacket is a binary packet waiting for its attachments.
type partialPacket struct {
	kind        byte
	namespace   string
	id          uint64
	hasID       bool
	data        any
	count       int
	attachments [][]byte
}

// parsed is one decoded Socket.IO packet.
type parsed struct {
	kind        byte
	attachments int
	namespace   string
	id          uint64
	hasID       bool
	data        any
	hasData     bool
}

// parsePacket is Packet.decode; ok is false for a packet python-socketio would raise on.
func parsePacket(payload []byte, maxAttachments int) (p parsed, ok bool) {
	if len(payload) == 0 || payload[0] < '0' || payload[0] > '6' {
		return p, false
	}
	p.kind = payload[0]
	rest := payload[1:]
	if dash := bytes.IndexByte(rest, '-'); dash > 0 && allDigits(rest[:dash]) {
		if dash > 10 {
			return p, false
		}
		count, err := strconv.Atoi(string(rest[:dash]))
		if err != nil || count > maxAttachments {
			return p, false
		}
		p.attachments = count
		rest = rest[dash+1:]
	}
	p.namespace = "/"
	if len(rest) > 0 && rest[0] == '/' {
		name := rest
		if comma := bytes.IndexByte(rest, ','); comma >= 0 {
			name, rest = rest[:comma], rest[comma+1:]
		} else {
			rest = nil
		}
		if q := bytes.IndexByte(name, '?'); q >= 0 {
			name = name[:q]
		}
		p.namespace = string(name)
	}
	if len(rest) > 0 && rest[0] >= '0' && rest[0] <= '9' {
		i := 1
		for i < len(rest) && i < 100 && rest[i] >= '0' && rest[i] <= '9' {
			i++
		}
		if i < len(rest) && rest[i] >= '0' && rest[i] <= '9' {
			return p, false
		}
		id, err := strconv.ParseUint(string(rest[:i]), 10, 64)
		if err != nil {
			return p, false
		}
		p.id, p.hasID = id, true
		rest = rest[i:]
	}
	if len(rest) > 0 {
		data, err := decodeJSON(rest)
		if err != nil {
			return p, false
		}
		p.data, p.hasData = data, true
	}
	return p, true
}

func allDigits(b []byte) bool {
	for _, c := range b {
		if c < '0' || c > '9' {
			return false
		}
	}
	return len(b) > 0
}

// onMessage handles one Engine.IO message: a Socket.IO packet.
func (s *session) onMessage(payload []byte) {
	s.dispatch.Lock()
	defer s.dispatch.Unlock()
	s.mu.Lock()
	pending := s.binary
	s.mu.Unlock()
	if pending != nil {
		// A text message where an attachment was due: python-socketio fails it and drops the packet.
		s.mu.Lock()
		s.binary = nil
		s.mu.Unlock()
		return
	}
	p, ok := parsePacket(payload, s.srv.cfg.MaxAttachments)
	if !ok {
		s.srv.cfg.Logger.Debug("socket.io: malformed packet dropped")
		return
	}
	switch p.kind {
	case packetConnect:
		s.onConnect(p.namespace, p.data)
	case packetDisconnect:
		if sock := s.socket(p.namespace); sock != nil {
			s.mu.Lock()
			delete(s.sockets, p.namespace)
			s.mu.Unlock()
			sock.handleClose(ReasonClientDisconnect)
		}
	case packetEvent:
		s.onEvent(p.namespace, p.id, p.hasID, p.data)
	case packetAck:
		s.onAck(p.namespace, p.id, p.hasID, p.data)
	case packetBinaryEvent, packetBinaryAck:
		if s.socket(p.namespace) == nil {
			return
		}
		partial := &partialPacket{kind: p.kind, namespace: p.namespace, id: p.id, hasID: p.hasID, data: p.data, count: p.attachments}
		if partial.count == 0 {
			s.completeBinary(partial)
			return
		}
		s.mu.Lock()
		s.binary = partial
		s.mu.Unlock()
	}
}

// onBinary takes one attachment of the binary packet being assembled.
func (s *session) onBinary(data []byte) {
	s.dispatch.Lock()
	defer s.dispatch.Unlock()
	s.mu.Lock()
	partial := s.binary
	if partial == nil {
		s.mu.Unlock()
		return
	}
	partial.attachments = append(partial.attachments, data)
	done := len(partial.attachments) == partial.count
	if done {
		s.binary = nil
	}
	s.mu.Unlock()
	if done {
		s.completeBinary(partial)
	}
}

func (s *session) completeBinary(p *partialPacket) {
	data, ok := reconstruct(p.data, p.attachments)
	if !ok {
		return
	}
	if p.kind == packetBinaryEvent {
		s.onEvent(p.namespace, p.id, p.hasID, data)
	} else {
		s.onAck(p.namespace, p.id, p.hasID, data)
	}
}

// reconstruct is Packet.reconstruct_binary; ok is false where Python would raise.
func reconstruct(value any, attachments [][]byte) (any, bool) {
	switch v := value.(type) {
	case []any:
		out := make([]any, len(v))
		for i, item := range v {
			rebuilt, ok := reconstruct(item, attachments)
			if !ok {
				return nil, false
			}
			out[i] = rebuilt
		}
		return out, true
	case map[string]any:
		if num, has := v["num"]; has && truthy(v["_placeholder"]) {
			index, isNumber := num.(json.Number)
			if !isNumber {
				return nil, false
			}
			i, err := strconv.Atoi(index.String())
			if err != nil {
				return nil, false
			}
			if i < 0 {
				i += len(attachments)
			}
			if i < 0 || i >= len(attachments) {
				return nil, false
			}
			return attachments[i], true
		}
		out := make(map[string]any, len(v))
		for key, item := range v {
			rebuilt, ok := reconstruct(item, attachments)
			if !ok {
				return nil, false
			}
			out[key] = rebuilt
		}
		return out, true
	default:
		return value, true
	}
}

// truthy is Python's bool() of a decoded JSON value.
func truthy(value any) bool {
	switch v := value.(type) {
	case nil:
		return false
	case bool:
		return v
	case json.Number:
		f, err := v.Float64()
		return err != nil || f != 0
	case string:
		return v != ""
	case []any:
		return len(v) > 0
	case map[string]any:
		return len(v) > 0
	case []byte:
		return len(v) > 0
	default:
		return true
	}
}

func (s *session) socket(namespace string) *Socket {
	s.mu.Lock()
	defer s.mu.Unlock()
	sock := s.sockets[namespace]
	if sock == nil {
		return nil
	}
	sock.mu.Lock()
	defer sock.mu.Unlock()
	if !sock.joined || sock.isClosed {
		return nil
	}
	return sock
}

func (s *session) connectError(namespace string, data any) {
	sock := &Socket{Namespace: namespace, sess: s}
	body, err := pyJSON(data)
	if err != nil {
		return
	}
	_ = s.send(outPacket{data: append(sock.header(packetConnectError, 0, 0, false), body...)})
}

// onConnect is server._handle_connect.
func (s *session) onConnect(namespace string, data any) {
	ns := s.srv.namespace(namespace)
	s.mu.Lock()
	_, duplicate := s.sockets[namespace]
	full := len(s.sockets) >= s.srv.cfg.MaxNamespaces
	s.mu.Unlock()
	if ns == nil || duplicate || full {
		s.connectError(namespace, "Unable to connect")
		return
	}
	id, err := newID()
	if err != nil {
		s.connectError(namespace, "Unable to connect")
		return
	}
	sock := &Socket{ID: id, Namespace: namespace, sess: s, ns: ns, callbacks: map[uint64]func([]any){}}
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return
	}
	s.sockets[namespace] = sock
	s.mu.Unlock()

	var auth any
	if truthy(data) {
		auth = data
	}
	var refusal error
	if ns.Connect != nil {
		refusal = ns.Connect(sock, auth)
	}
	if refusal != nil {
		var refused *Refusal
		if !errors.As(refusal, &refused) {
			refused = errRejected
		}
		s.mu.Lock()
		if s.sockets[namespace] == sock {
			delete(s.sockets, namespace)
		}
		s.mu.Unlock()
		sock.mu.Lock()
		sock.isClosed = true
		sock.mu.Unlock()
		s.connectError(namespace, refused.Data)
		return
	}
	sock.mu.Lock()
	closedMeanwhile := sock.isClosed
	sock.joined = true
	sock.mu.Unlock()
	if closedMeanwhile {
		if ns.Disconnect != nil {
			ns.Disconnect(sock, ReasonTransportClose)
		}
		return
	}
	s.mu.Lock()
	s.everJoined = true
	if s.connectTimer != nil {
		s.connectTimer.Stop()
	}
	s.mu.Unlock()
	body, err := pyJSON(map[string]string{"sid": id})
	if err != nil {
		return
	}
	_ = s.send(outPacket{data: append(sock.header(packetConnect, 0, 0, false), body...)})
}

// onEvent is server._handle_event: the handler runs, then the acknowledgement when asked for.
func (s *session) onEvent(namespace string, id uint64, hasID bool, data any) {
	sock := s.socket(namespace)
	if sock == nil {
		return
	}
	list, ok := data.([]any)
	if !ok || len(list) == 0 {
		return
	}
	event, ok := list[0].(string)
	if !ok {
		return
	}
	handler := sock.ns.Events[event]
	if handler == nil {
		return
	}
	if !handler(sock, list[1:]) || !hasID {
		return
	}
	_ = s.send(outPacket{data: append(sock.header(packetAck, 0, id, true), '[', ']')})
}

// onAck delivers a client acknowledgement to the callback of its event.
func (s *session) onAck(namespace string, id uint64, hasID bool, data any) {
	sock := s.socket(namespace)
	if sock == nil || !hasID {
		return
	}
	sock.mu.Lock()
	callback := sock.callbacks[id]
	delete(sock.callbacks, id)
	sock.mu.Unlock()
	if callback == nil {
		return
	}
	args, _ := data.([]any)
	callback(args)
}
