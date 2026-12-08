// SPDX-License-Identifier: GPL-3.0-only
// Copyright (c) 2026 Autonomy®

// Package socketio is the Engine.IO v4 and Socket.IO v5 server the runtime's Flask-SocketIO
// served: polling and websocket transports, namespaces with an auth payload on connect, JSON and
// binary events and acknowledgements in both directions, with python-engineio's HTTP replies.
package socketio

import (
	"bytes"
	"compress/gzip"
	"compress/zlib"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/coder/websocket"
)

// Disconnect reasons, spelled as python-engineio and python-socketio report them.
const (
	ReasonClientDisconnect        = "client disconnect"
	ReasonServerDisconnect        = "server disconnect"
	ReasonPingTimeout             = "ping timeout"
	ReasonTransportClose          = "transport close"
	ReasonTransportError          = "transport error"
	ReasonServerShuttingDown      = "server disconnect"
	engineProtocol                = "4"
	transportPolling              = "polling"
	transportWebsocket            = "websocket"
	recordSeparator          byte = 0x1e
	// maxDecodePackets is Payload.max_decode_packets: a POST with more packets is dropped.
	maxDecodePackets = 16
)

var (
	// ErrDisconnected is returned when the socket is closed before or while sending.
	ErrDisconnected = errors.New("socket.io: socket is disconnected")
	// ErrTooManyPending is returned when the pending acknowledgement table is full.
	ErrTooManyPending = errors.New("socket.io: too many pending acknowledgements")
	// ErrQueueFull is returned when the polling outbound queue is full.
	ErrQueueFull = errors.New("socket.io: outbound queue is full")
)

// Config holds the server options. Zero values take the defaults of FlaskConfig.
type Config struct {
	PingInterval time.Duration
	PingTimeout  time.Duration
	// ConnectTimeout closes an Engine.IO session that joins no namespace in time.
	ConnectTimeout time.Duration
	UpgradeTimeout time.Duration
	// MaxPayload is max_http_buffer_size: the largest POST body and websocket message accepted.
	MaxPayload int64
	// AllowUpgrades advertises the websocket upgrade in the polling handshake.
	AllowUpgrades bool
	// MaxSessions bounds concurrent Engine.IO sessions.
	MaxSessions int
	// MaxQueuedPackets and MaxQueuedBytes bound the outbound queue of a polling session.
	MaxQueuedPackets int
	MaxQueuedBytes   int
	// MaxPendingAcks bounds the acknowledgements awaited per socket.
	MaxPendingAcks int
	// MaxNamespaces bounds the namespaces one Engine.IO session joins.
	MaxNamespaces int
	// MaxAttachments bounds the binary attachments of one packet.
	MaxAttachments int
	// CompressionThreshold is the smallest polling response compressed; negative disables it.
	CompressionThreshold int
	Logger               *slog.Logger
}

// FlaskConfig is the SocketIO(...) of debug_websocket.init_debug_websocket: ping 25 s, ping
// timeout 60 s, no upgrade advertised, python-engineio's 1 MB buffer and compression threshold.
func FlaskConfig() Config {
	return Config{PingInterval: 25 * time.Second, PingTimeout: 60 * time.Second, AllowUpgrades: false}
}

func (c Config) withDefaults() Config {
	if c.PingInterval <= 0 {
		c.PingInterval = 25 * time.Second
	}
	if c.PingTimeout <= 0 {
		c.PingTimeout = 60 * time.Second
	}
	if c.ConnectTimeout <= 0 {
		c.ConnectTimeout = 45 * time.Second
	}
	if c.UpgradeTimeout <= 0 {
		c.UpgradeTimeout = 10 * time.Second
	}
	if c.MaxPayload <= 0 {
		c.MaxPayload = 1_000_000
	}
	if c.MaxSessions <= 0 {
		c.MaxSessions = 64
	}
	if c.MaxQueuedPackets <= 0 {
		c.MaxQueuedPackets = 1024
	}
	if c.MaxQueuedBytes <= 0 {
		c.MaxQueuedBytes = 16 << 20
	}
	if c.MaxPendingAcks <= 0 {
		c.MaxPendingAcks = 256
	}
	if c.MaxNamespaces <= 0 {
		c.MaxNamespaces = 8
	}
	if c.MaxAttachments <= 0 {
		c.MaxAttachments = 10
	}
	if c.CompressionThreshold == 0 {
		c.CompressionThreshold = 1024
	}
	if c.Logger == nil {
		c.Logger = slog.Default()
	}
	return c
}

// Server is the http.Handler of the Engine.IO endpoint; Mount puts it at /socket.io/.
type Server struct {
	cfg Config

	mu         sync.Mutex
	sessions   map[string]*session
	namespaces map[string]*Namespace
	closed     bool
}

// NewServer returns a server that accepts the default namespace, as Flask-SocketIO does.
func NewServer(cfg Config) *Server {
	return &Server{
		cfg:        cfg.withDefaults(),
		sessions:   make(map[string]*session),
		namespaces: map[string]*Namespace{"/": {}},
	}
}

// Handle registers the handlers of a namespace, replacing any earlier ones.
func (s *Server) Handle(name string, ns *Namespace) {
	s.mu.Lock()
	s.namespaces[name] = ns
	s.mu.Unlock()
}

func (s *Server) namespace(name string) *Namespace {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.namespaces[name]
}

// Mount serves the endpoint at /socket.io/ on mux.
func (s *Server) Mount(mux *http.ServeMux) { mux.Handle("/socket.io/", s) }

// SessionCount reports the live Engine.IO sessions.
func (s *Server) SessionCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.sessions)
}

// Close disconnects every session and refuses new ones.
func (s *Server) Close() {
	s.mu.Lock()
	s.closed = true
	open := make([]*session, 0, len(s.sessions))
	for _, sess := range s.sessions {
		open = append(open, sess)
	}
	s.mu.Unlock()
	for _, sess := range open {
		sess.close(ReasonServerShuttingDown, true)
	}
}

// response is the dict python-engineio's handlers build: status, headers and body.
type response struct {
	status      int
	contentType string
	body        []byte
}

func badRequest(message string) response {
	if message == "" {
		message = "Bad Request"
	}
	body, err := json.Marshal(message)
	if err != nil {
		body = []byte(`"Bad Request"`)
	}
	return response{http.StatusBadRequest, "text/plain", body}
}

func okResponse() response { return response{http.StatusOK, "text/plain", []byte("OK")} }

func payloadResponse(body []byte) response {
	return response{http.StatusOK, "text/plain; charset=UTF-8", body}
}

// write sends r with compression and the CORS headers of cors_allowed_origins="*".
func (s *Server) write(w http.ResponseWriter, r *http.Request, res response) {
	body := res.body
	header := w.Header()
	if s.cfg.CompressionThreshold > 0 && len(body) >= s.cfg.CompressionThreshold {
		for _, encoding := range strings.Split(r.Header.Get("Accept-Encoding"), ",") {
			name, _, _ := strings.Cut(encoding, ";")
			name = strings.TrimSpace(name)
			if compressed, ok := compress(name, body); ok {
				body = compressed
				header.Set("Content-Encoding", name)
				break
			}
		}
	}
	header.Set("Content-Type", res.contentType)
	if origin := r.Header.Get("Origin"); origin != "" {
		header.Set("Access-Control-Allow-Origin", origin)
	}
	if r.Method == http.MethodOptions {
		header.Set("Access-Control-Allow-Methods", "OPTIONS, GET, POST")
	}
	if requested := r.Header.Get("Access-Control-Request-Headers"); requested != "" {
		header.Set("Access-Control-Allow-Headers", requested)
	}
	header.Set("Access-Control-Allow-Credentials", "true")
	header.Set("Content-Length", strconv.Itoa(len(body)))
	w.WriteHeader(res.status)
	_, _ = w.Write(body)
}

func compress(encoding string, body []byte) ([]byte, bool) {
	var buf bytes.Buffer
	var writer io.WriteCloser
	switch encoding {
	case "gzip":
		writer = gzip.NewWriter(&buf)
	case "deflate":
		writer = zlib.NewWriter(&buf)
	default:
		return nil, false
	}
	if _, err := writer.Write(body); err != nil {
		return nil, false
	}
	if err := writer.Close(); err != nil {
		return nil, false
	}
	return buf.Bytes(), true
}

// ServeHTTP is engineio.Server.handle_request.
func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	query := r.URL.Query()
	transport := query.Get("transport")
	if _, present := query["transport"]; !present {
		transport = transportPolling
	}
	if transport != transportPolling && transport != transportWebsocket {
		s.write(w, r, badRequest("Invalid transport"))
		return
	}
	sid, hasSID := query["sid"]
	if !hasSID && (len(query["EIO"]) != 1 || query.Get("EIO") != engineProtocol) {
		s.write(w, r, badRequest("The client is using an unsupported version of the Socket.IO or Engine.IO protocols"))
		return
	}
	if _, jsonp := query["j"]; jsonp {
		s.write(w, r, badRequest("Invalid JSONP index number"))
		return
	}
	upgrade := strings.ToLower(r.Header.Get("Upgrade"))

	switch r.Method {
	case http.MethodGet:
		if !hasSID {
			if transport == transportPolling || upgrade == transportWebsocket {
				s.handshake(w, r, transport, query)
				return
			}
			s.write(w, r, badRequest("Invalid websocket upgrade"))
			return
		}
		sess := s.session(sid[0])
		if sess == nil {
			s.write(w, r, badRequest("Invalid session "+sid[0]))
			return
		}
		if sess.upgraded() {
			s.write(w, r, badRequest("Unexpected HTTP request"))
			return
		}
		if transport != transportPolling && transport != upgrade {
			s.write(w, r, badRequest("Invalid transport"))
			return
		}
		if upgrade == transportWebsocket && headerHasToken(r.Header, "Connection", "upgrade") {
			sess.serveUpgrade(w, r)
			return
		}
		sess.servePoll(w, r)
	case http.MethodPost:
		var sess *session
		if hasSID {
			sess = s.session(sid[0])
		}
		if sess == nil {
			name := "None"
			if hasSID {
				name = sid[0]
			}
			s.write(w, r, badRequest("Invalid session "+name))
			return
		}
		if sess.upgraded() {
			s.write(w, r, badRequest("Unexpected HTTP request"))
			return
		}
		sess.servePost(w, r)
	case http.MethodOptions:
		s.write(w, r, okResponse())
	default:
		s.write(w, r, response{http.StatusMethodNotAllowed, "text/plain", []byte("Method Not Found")})
	}
}

func headerHasToken(h http.Header, name, token string) bool {
	for _, value := range h.Values(name) {
		for _, part := range strings.Split(value, ",") {
			if strings.EqualFold(strings.TrimSpace(part), token) {
				return true
			}
		}
	}
	return false
}

func (s *Server) session(id string) *session {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.sessions[id]
}

type openPacket struct {
	SID          string   `json:"sid"`
	Upgrades     []string `json:"upgrades"`
	PingTimeout  int64    `json:"pingTimeout"`
	PingInterval int64    `json:"pingInterval"`
	MaxPayload   int64    `json:"maxPayload"`
}

func (s *Server) handshake(w http.ResponseWriter, r *http.Request, transport string, query url.Values) {
	id, err := newID()
	if err != nil {
		s.write(w, r, badRequest(""))
		return
	}
	sess := newSession(s, id, transport, &Handshake{Query: query, Header: r.Header.Clone(), RemoteAddr: r.RemoteAddr})

	s.mu.Lock()
	if s.closed || len(s.sessions) >= s.cfg.MaxSessions {
		s.mu.Unlock()
		s.write(w, r, badRequest(""))
		return
	}
	s.sessions[id] = sess
	s.mu.Unlock()

	open := openPacket{
		SID:          id,
		Upgrades:     []string{},
		PingTimeout:  s.cfg.PingTimeout.Milliseconds(),
		PingInterval: s.cfg.PingInterval.Milliseconds(),
		MaxPayload:   s.cfg.MaxPayload,
	}
	if transport == transportPolling && s.cfg.AllowUpgrades {
		open.Upgrades = []string{transportWebsocket}
	}
	body, err := json.Marshal(open)
	if err != nil {
		sess.close(ReasonTransportError, false)
		s.write(w, r, badRequest(""))
		return
	}
	packet := append([]byte{'0'}, body...)

	if transport == transportPolling {
		sess.start()
		s.write(w, r, payloadResponse(packet))
		return
	}

	conn, err := websocket.Accept(w, r, &websocket.AcceptOptions{InsecureSkipVerify: true})
	if err != nil {
		sess.close(ReasonTransportError, false)
		return
	}
	conn.SetReadLimit(s.cfg.MaxPayload)
	sess.attachWebsocket(conn)
	if err := sess.writeWS(conn, outPacket{data: packet}); err != nil {
		sess.close(ReasonTransportError, false)
		return
	}
	sess.start()
	sess.readLoop(conn)
}

func (s *Server) remove(id string) {
	s.mu.Lock()
	delete(s.sessions, id)
	s.mu.Unlock()
}

// newID is a 20 character URL-safe random id, the length python-engineio generates.
func newID() (string, error) {
	var raw [15]byte
	if _, err := io.ReadFull(rand.Reader, raw[:]); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(raw[:]), nil
}
