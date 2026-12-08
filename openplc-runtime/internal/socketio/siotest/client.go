// SPDX-License-Identifier: GPL-3.0-only
// Copyright (c) 2026 Autonomy®

// Package siotest is a minimal Engine.IO v4 and Socket.IO v5 client for in-process tests: one
// namespace, an auth payload, JSON and binary events and acknowledgements.
package siotest

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/coder/websocket"
)

// Transport modes of the test client.
const (
	Websocket = "websocket"
	Polling   = "polling"
)

// Options configure Dial.
type Options struct {
	Transport string
	Namespace string
	// Auth is the CONNECT payload; nil sends none.
	Auth any
	// Query is appended to the Engine.IO URL, e.g. "token=x".
	Query string
	// AutoAck acknowledges, with no arguments, every server event that asks for it.
	AutoAck bool
}

// Event is one server event received.
type Event struct {
	Name  string
	Args  []any
	AckID string
}

// ConnectError is a refused namespace connect.
type ConnectError struct{ Data any }

func (e *ConnectError) Error() string { return fmt.Sprintf("siotest: connect refused: %v", e.Data) }

// Client is one Engine.IO connection joined to one namespace.
type Client struct {
	base string
	opts Options
	http *http.Client

	mu           sync.Mutex
	ws           *websocket.Conn
	sid          string
	connected    bool
	disconnected bool
	events       []Event
	acks         map[uint64]chan []any
	nextAck      uint64
	partial      *partial
	changed      chan struct{}
	sendMu       sync.Mutex

	ctx      context.Context
	cancel   context.CancelFunc
	done     chan struct{}
	doneOnce sync.Once
	result   chan error
	// SocketID is the sid of the CONNECT reply.
	SocketID string
	// Handshake is the decoded Engine.IO open packet.
	Handshake struct {
		SID          string   `json:"sid"`
		Upgrades     []string `json:"upgrades"`
		PingInterval int64    `json:"pingInterval"`
		PingTimeout  int64    `json:"pingTimeout"`
		MaxPayload   int64    `json:"maxPayload"`
	}
}

type partial struct {
	kind  byte
	id    string
	data  []byte
	count int
	bins  [][]byte
}

// Dial connects to baseURL (http://host:port) and joins opts.Namespace.
func Dial(ctx context.Context, baseURL string, opts Options) (*Client, error) {
	if opts.Transport == "" {
		opts.Transport = Websocket
	}
	if opts.Namespace == "" {
		opts.Namespace = "/"
	}
	clientCtx, cancel := context.WithCancel(context.Background())
	c := &Client{
		base: strings.TrimRight(baseURL, "/"), opts: opts, http: &http.Client{},
		acks: map[uint64]chan []any{}, changed: make(chan struct{}, 1),
		ctx: clientCtx, cancel: cancel, done: make(chan struct{}), result: make(chan error, 1),
	}
	var err error
	if opts.Transport == Websocket {
		err = c.dialWebsocket(ctx)
	} else {
		err = c.dialPolling(ctx)
	}
	if err != nil {
		c.finish()
		return nil, err
	}
	connect := "0"
	if opts.Namespace != "/" {
		connect += opts.Namespace + ","
	}
	if opts.Auth != nil {
		body, err := json.Marshal(opts.Auth)
		if err != nil {
			c.Drop()
			return nil, err
		}
		connect += string(body)
	}
	if err := c.send(connect, nil); err != nil {
		c.Drop()
		return nil, err
	}
	select {
	case err := <-c.result:
		if err != nil {
			c.Drop()
			return nil, err
		}
		return c, nil
	case <-c.done:
		return nil, errors.New("siotest: connection closed before the namespace was joined")
	case <-ctx.Done():
		c.Drop()
		return nil, ctx.Err()
	}
}

func (c *Client) url(scheme, transport string, withSID bool) string {
	u := scheme + strings.TrimPrefix(c.base, "http") + "/socket.io/?EIO=4&transport=" + transport
	if withSID {
		u += "&sid=" + c.sid
	}
	if c.opts.Query != "" {
		u += "&" + c.opts.Query
	}
	return u
}

func (c *Client) dialWebsocket(ctx context.Context) error {
	conn, _, err := websocket.Dial(ctx, c.url("ws", "websocket", false), nil)
	if err != nil {
		return err
	}
	conn.SetReadLimit(-1)
	_, open, err := conn.Read(ctx)
	if err != nil {
		return err
	}
	if len(open) == 0 || open[0] != '0' {
		return fmt.Errorf("siotest: unexpected open packet %q", open)
	}
	if err := json.Unmarshal(open[1:], &c.Handshake); err != nil {
		return err
	}
	c.mu.Lock()
	c.ws = conn
	c.sid = c.Handshake.SID
	c.mu.Unlock()
	go c.readWebsocket(conn)
	return nil
}

func (c *Client) dialPolling(ctx context.Context) error {
	body, status, err := c.request(ctx, http.MethodGet, c.url("http", "polling", false), nil)
	if err != nil {
		return err
	}
	if status != http.StatusOK || len(body) == 0 || body[0] != '0' {
		return fmt.Errorf("siotest: handshake failed (%d): %s", status, body)
	}
	if err := json.Unmarshal(body[1:], &c.Handshake); err != nil {
		return err
	}
	c.mu.Lock()
	c.sid = c.Handshake.SID
	c.mu.Unlock()
	go c.pollLoop()
	return nil
}

func (c *Client) request(ctx context.Context, method, url string, body []byte) ([]byte, int, error) {
	req, err := http.NewRequestWithContext(ctx, method, url, bytes.NewReader(body))
	if err != nil {
		return nil, 0, err
	}
	res, err := c.http.Do(req)
	if err != nil {
		return nil, 0, err
	}
	defer func() { _ = res.Body.Close() }()
	data, err := io.ReadAll(res.Body)
	return data, res.StatusCode, err
}

func (c *Client) pollLoop() {
	defer c.finish()
	for {
		body, status, err := c.request(c.ctx, http.MethodGet, c.url("http", "polling", true), nil)
		if err != nil || status != http.StatusOK {
			return
		}
		for _, packet := range bytes.Split(body, []byte{0x1e}) {
			if len(packet) > 0 && packet[0] == 'b' {
				decoded, err := base64.StdEncoding.DecodeString(string(packet[1:]))
				if err == nil {
					c.onBinary(decoded)
				}
				continue
			}
			if c.onPacket(packet) {
				return
			}
		}
	}
}

func (c *Client) readWebsocket(conn *websocket.Conn) {
	defer c.finish()
	for {
		kind, data, err := conn.Read(c.ctx)
		if err != nil {
			return
		}
		if kind == websocket.MessageBinary {
			c.onBinary(data)
			continue
		}
		if c.onPacket(data) {
			return
		}
	}
}

// send writes one text packet and its binary attachments.
func (c *Client) send(text string, attachments [][]byte) error {
	c.sendMu.Lock()
	defer c.sendMu.Unlock()
	c.mu.Lock()
	conn := c.ws
	c.mu.Unlock()
	if conn != nil {
		if err := conn.Write(c.ctx, websocket.MessageText, []byte("4"+text)); err != nil {
			return err
		}
		for _, attachment := range attachments {
			if err := conn.Write(c.ctx, websocket.MessageBinary, attachment); err != nil {
				return err
			}
		}
		return nil
	}
	payload := []byte("4" + text)
	for _, attachment := range attachments {
		payload = append(payload, 0x1e, 'b')
		payload = base64.StdEncoding.AppendEncode(payload, attachment)
	}
	return c.post(payload)
}

func (c *Client) post(payload []byte) error {
	body, status, err := c.request(c.ctx, http.MethodPost, c.url("http", "polling", true), payload)
	if err != nil {
		return err
	}
	if status != http.StatusOK {
		return fmt.Errorf("siotest: post failed (%d): %s", status, body)
	}
	return nil
}

// sendRaw writes one Engine.IO packet as it is.
func (c *Client) sendRaw(packet string) error {
	c.sendMu.Lock()
	defer c.sendMu.Unlock()
	c.mu.Lock()
	conn := c.ws
	c.mu.Unlock()
	if conn != nil {
		return conn.Write(c.ctx, websocket.MessageText, []byte(packet))
	}
	return c.post([]byte(packet))
}

// onPacket handles one Engine.IO packet; true when the connection ended.
func (c *Client) onPacket(packet []byte) bool {
	if len(packet) == 0 {
		return false
	}
	switch packet[0] {
	case '1':
		return true
	case '2':
		go func() { _ = c.sendRaw("3") }()
	case '4':
		c.onMessage(packet[1:])
	}
	return false
}

func (c *Client) prefixLen() int {
	if c.opts.Namespace == "/" {
		return 0
	}
	return len(c.opts.Namespace) + 1
}

func (c *Client) onMessage(payload []byte) {
	if len(payload) == 0 {
		return
	}
	kind, rest := payload[0], payload[1:]
	count := 0
	if kind == '5' || kind == '6' {
		dash := bytes.IndexByte(rest, '-')
		if dash < 0 {
			return
		}
		count, _ = strconv.Atoi(string(rest[:dash]))
		rest = rest[dash+1:]
	}
	if c.opts.Namespace != "/" {
		if !bytes.HasPrefix(rest, []byte(c.opts.Namespace)) {
			return
		}
		rest = rest[c.prefixLen():]
	}
	digits := 0
	for digits < len(rest) && rest[digits] >= '0' && rest[digits] <= '9' {
		digits++
	}
	id, data := string(rest[:digits]), rest[digits:]
	switch kind {
	case '0':
		var reply struct {
			SID string `json:"sid"`
		}
		_ = json.Unmarshal(data, &reply)
		c.mu.Lock()
		c.SocketID = reply.SID
		c.connected = true
		c.mu.Unlock()
		c.report(nil)
	case '4':
		var reason any
		_ = json.Unmarshal(rest, &reason)
		c.report(&ConnectError{Data: reason})
	case '1':
		c.mu.Lock()
		c.connected = false
		c.disconnected = true
		c.mu.Unlock()
		c.notify()
	case '2', '3':
		c.deliver(kind, id, data, nil)
	case '5', '6':
		if count == 0 {
			c.deliver(kind, id, data, nil)
			return
		}
		c.mu.Lock()
		c.partial = &partial{kind: kind, id: id, data: append([]byte(nil), data...), count: count}
		c.mu.Unlock()
	}
}

func (c *Client) report(err error) {
	select {
	case c.result <- err:
	default:
	}
}

func (c *Client) onBinary(data []byte) {
	c.mu.Lock()
	p := c.partial
	if p == nil {
		c.mu.Unlock()
		return
	}
	p.bins = append(p.bins, data)
	done := len(p.bins) == p.count
	if done {
		c.partial = nil
	}
	c.mu.Unlock()
	if done {
		c.deliver(p.kind, p.id, p.data, p.bins)
	}
}

func (c *Client) deliver(kind byte, id string, data []byte, bins [][]byte) {
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.UseNumber()
	var args []any
	if err := decoder.Decode(&args); err != nil {
		return
	}
	for i := range args {
		args[i] = rebuild(args[i], bins)
	}
	if kind == '3' || kind == '6' {
		n, err := strconv.ParseUint(id, 10, 64)
		if err != nil {
			return
		}
		c.mu.Lock()
		reply := c.acks[n]
		delete(c.acks, n)
		c.mu.Unlock()
		if reply != nil {
			reply <- args
		}
		return
	}
	if len(args) == 0 {
		return
	}
	name, ok := args[0].(string)
	if !ok {
		return
	}
	c.mu.Lock()
	c.events = append(c.events, Event{Name: name, Args: args[1:], AckID: id})
	c.mu.Unlock()
	c.notify()
	if c.opts.AutoAck && id != "" {
		go func() { _ = c.Ack(id) }()
	}
}

func rebuild(value any, bins [][]byte) any {
	switch v := value.(type) {
	case []any:
		for i := range v {
			v[i] = rebuild(v[i], bins)
		}
		return v
	case map[string]any:
		if flag, ok := v["_placeholder"].(bool); ok && flag {
			if num, ok := v["num"].(json.Number); ok {
				if i, err := strconv.Atoi(num.String()); err == nil && i >= 0 && i < len(bins) {
					return bins[i]
				}
			}
		}
		for key, item := range v {
			v[key] = rebuild(item, bins)
		}
		return v
	default:
		return value
	}
}

func (c *Client) notify() {
	select {
	case c.changed <- struct{}{}:
	default:
	}
}

func encodeArgs(event string, args []any) (string, [][]byte, error) {
	var bins [][]byte
	data := []any{event}
	for _, arg := range args {
		data = append(data, extract(arg, &bins))
	}
	body, err := json.Marshal(data)
	return string(body), bins, err
}

func extract(value any, bins *[][]byte) any {
	switch v := value.(type) {
	case []byte:
		*bins = append(*bins, v)
		return map[string]any{"_placeholder": true, "num": len(*bins) - 1}
	case map[string]any:
		out := map[string]any{}
		for key, item := range v {
			out[key] = extract(item, bins)
		}
		return out
	default:
		return value
	}
}

func (c *Client) packet(kind byte, attachments int, id string, body string) string {
	out := string(kind)
	if kind == '5' || kind == '6' {
		out += strconv.Itoa(attachments) + "-"
	}
	if c.opts.Namespace != "/" {
		out += c.opts.Namespace + ","
	}
	return out + id + body
}

// Emit sends an event; []byte values (top level or in a map) travel as attachments.
func (c *Client) Emit(event string, args ...any) error {
	body, bins, err := encodeArgs(event, args)
	if err != nil {
		return err
	}
	kind := byte('2')
	if len(bins) > 0 {
		kind = '5'
	}
	return c.send(c.packet(kind, len(bins), "", body), bins)
}

// EmitWithAck sends an event asking for an acknowledgement and waits for its arguments.
func (c *Client) EmitWithAck(ctx context.Context, event string, args ...any) ([]any, error) {
	body, bins, err := encodeArgs(event, args)
	if err != nil {
		return nil, err
	}
	reply := make(chan []any, 1)
	c.mu.Lock()
	c.nextAck++
	id := c.nextAck
	c.acks[id] = reply
	c.mu.Unlock()
	kind := byte('2')
	if len(bins) > 0 {
		kind = '5'
	}
	if err := c.send(c.packet(kind, len(bins), strconv.FormatUint(id, 10), body), bins); err != nil {
		return nil, err
	}
	select {
	case args := <-reply:
		return args, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// Ack answers a server event that asked for an acknowledgement.
func (c *Client) Ack(id string, args ...any) error {
	data, err := json.Marshal(append([]any{}, args...))
	if err != nil {
		return err
	}
	return c.send(c.packet('3', 0, id, string(data)), nil)
}

// SendRaw sends one Socket.IO packet text as it is (without the Engine.IO "4").
func (c *Client) SendRaw(packet string) error { return c.send(packet, nil) }

// Events returns and clears the events received so far.
func (c *Client) Events() []Event {
	c.mu.Lock()
	defer c.mu.Unlock()
	out := c.events
	c.events = nil
	return out
}

// WaitEvent waits for the next event named name, consuming the events before it.
func (c *Client) WaitEvent(ctx context.Context, name string) (Event, error) {
	for {
		c.mu.Lock()
		for i, event := range c.events {
			if event.Name == name {
				c.events = c.events[i+1:]
				c.mu.Unlock()
				return event, nil
			}
		}
		c.mu.Unlock()
		select {
		case <-c.changed:
		case <-c.done:
			return Event{}, errors.New("siotest: connection closed")
		case <-ctx.Done():
			return Event{}, ctx.Err()
		case <-time.After(20 * time.Millisecond):
		}
	}
}

// Connected reports whether the namespace is joined and the transport is open.
func (c *Client) Connected() bool {
	select {
	case <-c.done:
		return false
	default:
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.connected
}

// WaitDisconnected waits until the server left the namespace or the connection ended.
func (c *Client) WaitDisconnected(ctx context.Context) bool {
	for {
		if !c.Connected() {
			return true
		}
		select {
		case <-c.changed:
		case <-c.done:
			return true
		case <-ctx.Done():
			return false
		case <-time.After(20 * time.Millisecond):
		}
	}
}

// Done is closed when the connection ends.
func (c *Client) Done() <-chan struct{} { return c.done }

// Disconnect leaves the namespace and closes the transport.
func (c *Client) Disconnect() {
	_ = c.send(c.packet('1', 0, "", ""), nil)
	_ = c.sendRaw("1")
	c.Drop()
}

// LeaveNamespace sends the namespace DISCONNECT and keeps the transport open.
func (c *Client) LeaveNamespace() error { return c.send(c.packet('1', 0, "", ""), nil) }

// Drop closes the transport without any goodbye.
func (c *Client) Drop() {
	c.mu.Lock()
	conn := c.ws
	c.mu.Unlock()
	if conn != nil {
		_ = conn.CloseNow()
	}
	c.finish()
}

func (c *Client) finish() {
	c.doneOnce.Do(func() {
		c.cancel()
		c.mu.Lock()
		c.connected = false
		c.mu.Unlock()
		close(c.done)
	})
}
