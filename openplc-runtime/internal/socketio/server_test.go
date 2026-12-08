// SPDX-License-Identifier: GPL-3.0-only
// Copyright (c) 2026 Autonomy®

package socketio_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Autonomy-Logic/openplc-runtime/openplc-runtime/internal/socketio"
	"github.com/Autonomy-Logic/openplc-runtime/openplc-runtime/internal/socketio/siotest"
)

type recorder struct {
	mu          sync.Mutex
	auths       []any
	events      [][]any
	disconnects []string
	sockets     []*socketio.Socket
	acked       chan []any
}

func newServer(t *testing.T, cfg socketio.Config) (*socketio.Server, *recorder, string) {
	t.Helper()
	rec := &recorder{acked: make(chan []any, 4)}
	srv := socketio.NewServer(cfg)
	srv.Handle("/api/test", &socketio.Namespace{
		Connect: func(s *socketio.Socket, auth any) error {
			rec.mu.Lock()
			rec.auths = append(rec.auths, auth)
			rec.sockets = append(rec.sockets, s)
			rec.mu.Unlock()
			m, _ := auth.(map[string]any)
			switch m["token"] {
			case "refuse":
				return socketio.Refuse("unauthorized")
			case "false":
				return socketio.ErrRejected
			}
			if token := s.Handshake().Query.Get("token"); token != "" {
				_ = s.Emit("query", token)
			}
			return s.Emit("connected", map[string]string{"status": "ok"})
		},
		Disconnect: func(_ *socketio.Socket, reason string) {
			rec.mu.Lock()
			rec.disconnects = append(rec.disconnects, reason)
			rec.mu.Unlock()
		},
		Events: map[string]socketio.EventHandler{
			"echo": func(s *socketio.Socket, args []any) bool {
				rec.mu.Lock()
				rec.events = append(rec.events, args)
				rec.mu.Unlock()
				_ = s.Emit("echoed", args...)
				return true
			},
			"push": func(s *socketio.Socket, _ []any) bool {
				_ = s.EmitWithCallback("blob", func(args []any) { rec.acked <- args }, []byte{1, 2, 3})
				return true
			},
			"leave": func(s *socketio.Socket, _ []any) bool {
				s.Disconnect()
				return true
			},
		},
	})
	httpSrv := httptest.NewServer(srv)
	t.Cleanup(func() {
		srv.Close()
		httpSrv.Close()
	})
	return srv, rec, httpSrv.URL
}

func ctx(t *testing.T) context.Context {
	t.Helper()
	c, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	t.Cleanup(cancel)
	return c
}

func get(t *testing.T, url string, header http.Header) (*http.Response, string) {
	t.Helper()
	req, err := http.NewRequest(http.MethodGet, url, nil)
	if err != nil {
		t.Fatal(err)
	}
	for k, v := range header {
		req.Header[k] = v
	}
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	body, err := io.ReadAll(res.Body)
	if err != nil {
		t.Fatal(err)
	}
	return res, string(body)
}

func TestHandshakeIsTheFlaskSocketIOOne(t *testing.T) {
	_, _, base := newServer(t, socketio.FlaskConfig())
	res, body := get(t, base+"/socket.io/?EIO=4&transport=polling", http.Header{"Origin": {"https://editor"}})
	if res.StatusCode != 200 || res.Header.Get("Content-Type") != "text/plain; charset=UTF-8" {
		t.Fatalf("status %d %q", res.StatusCode, res.Header.Get("Content-Type"))
	}
	if res.Header.Get("Access-Control-Allow-Origin") != "https://editor" || res.Header.Get("Access-Control-Allow-Credentials") != "true" {
		t.Fatalf("cors headers %v", res.Header)
	}
	var open map[string]any
	if err := json.Unmarshal([]byte(body[1:]), &open); err != nil || body[0] != '0' {
		t.Fatalf("open packet %q", body)
	}
	if open["pingInterval"] != 25000.0 || open["pingTimeout"] != 60000.0 || open["maxPayload"] != 1000000.0 {
		t.Fatalf("timings %v", open)
	}
	if ups, _ := open["upgrades"].([]any); len(ups) != 0 {
		t.Fatalf("upgrades advertised: %v", open["upgrades"])
	}
	if !strings.HasPrefix(body, `0{"sid":"`) {
		t.Fatalf("key order %q", body)
	}
}

func TestEngineErrorsAreThePythonOnes(t *testing.T) {
	_, _, base := newServer(t, socketio.Config{})
	cases := map[string]string{
		"/socket.io/?EIO=4&transport=carrier":       `"Invalid transport"`,
		"/socket.io/?EIO=3&transport=polling":       `"The client is using an unsupported version of the Socket.IO or Engine.IO protocols"`,
		"/socket.io/?EIO=4&transport=polling&sid=x": `"Invalid session x"`,
		"/socket.io/?EIO=4&transport=websocket":     `"Invalid websocket upgrade"`,
	}
	for path, want := range cases {
		res, body := get(t, base+path, nil)
		if res.StatusCode != 400 || body != want || res.Header.Get("Content-Type") != "text/plain" {
			t.Errorf("%s: %d %q", path, res.StatusCode, body)
		}
	}
	req, _ := http.NewRequest(http.MethodPut, base+"/socket.io/?EIO=4&transport=polling", nil)
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	if res.StatusCode != 405 {
		t.Fatalf("PUT: %d", res.StatusCode)
	}
}

func TestConnectWithAuthEmitsBeforeTheConnectReply(t *testing.T) {
	for _, transport := range []string{siotest.Websocket, siotest.Polling} {
		t.Run(transport, func(t *testing.T) {
			_, rec, base := newServer(t, socketio.Config{})
			c, err := siotest.Dial(ctx(t), base, siotest.Options{Transport: transport, Namespace: "/api/test",
				Auth: map[string]string{"token": "abc"}, Query: "token=q"})
			if err != nil {
				t.Fatal(err)
			}
			defer c.Disconnect()
			if ev, err := c.WaitEvent(ctx(t), "query"); err != nil || ev.Args[0] != "q" {
				t.Fatalf("query: %v %v", ev, err)
			}
			if ev, err := c.WaitEvent(ctx(t), "connected"); err != nil || as[map[string]any](t, ev.Args[0])["status"] != "ok" {
				t.Fatalf("connected: %v %v", ev, err)
			}
			rec.mu.Lock()
			auth := rec.auths[0]
			rec.mu.Unlock()
			if as[map[string]any](t, auth)["token"] != "abc" {
				t.Fatalf("auth %v", auth)
			}
		})
	}
}

func TestRefusalsCarryTheirReason(t *testing.T) {
	_, rec, base := newServer(t, socketio.Config{})
	cases := []struct {
		ns   string
		auth any
		want string
	}{
		{"/api/test", map[string]string{"token": "refuse"}, `{"message":"unauthorized"}`},
		{"/api/test", map[string]string{"token": "false"}, `{"message":"Connection rejected by server"}`},
		{"/api/unknown", nil, `"Unable to connect"`},
	}
	for _, tc := range cases {
		_, err := siotest.Dial(ctx(t), base, siotest.Options{Namespace: tc.ns, Auth: tc.auth})
		var refused *siotest.ConnectError
		if !errors.As(err, &refused) {
			t.Fatalf("%v: %v", tc, err)
		}
		got, _ := json.Marshal(refused.Data)
		if string(got) != tc.want {
			t.Errorf("%s: %s", tc.ns, got)
		}
	}
	time.Sleep(50 * time.Millisecond)
	rec.mu.Lock()
	defer rec.mu.Unlock()
	if len(rec.disconnects) != 0 {
		t.Fatalf("a refused socket ran the disconnect handler: %v", rec.disconnects)
	}
}

func TestEmptyAuthIsNone(t *testing.T) {
	_, rec, base := newServer(t, socketio.Config{})
	c, err := siotest.Dial(ctx(t), base, siotest.Options{Namespace: "/api/test", Auth: map[string]string{}})
	if err != nil {
		t.Fatal(err)
	}
	c.Disconnect()
	rec.mu.Lock()
	defer rec.mu.Unlock()
	if rec.auths[0] != nil {
		t.Fatalf("auth %v", rec.auths[0])
	}
}

func TestDefaultNamespaceIsAccepted(t *testing.T) {
	_, _, base := newServer(t, socketio.Config{})
	c, err := siotest.Dial(ctx(t), base, siotest.Options{})
	if err != nil {
		t.Fatal(err)
	}
	c.Disconnect()
}

func TestEventsAcknowledgeHandledOnes(t *testing.T) {
	_, rec, base := newServer(t, socketio.Config{})
	c, err := siotest.Dial(ctx(t), base, siotest.Options{Namespace: "/api/test"})
	if err != nil {
		t.Fatal(err)
	}
	defer c.Disconnect()
	args, err := c.EmitWithAck(ctx(t), "echo", map[string]any{"n": 1})
	if err != nil || len(args) != 0 {
		t.Fatalf("ack %v %v", args, err)
	}
	short, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	if _, err := c.EmitWithAck(short, "unknown", 1); err == nil {
		t.Fatal("an unhandled event was acknowledged")
	}
	rec.mu.Lock()
	defer rec.mu.Unlock()
	if n, _ := as[map[string]any](t, rec.events[0][0])["n"].(json.Number); n.String() != "1" {
		t.Fatalf("event %v", rec.events)
	}
}

func TestBinaryBothWays(t *testing.T) {
	for _, transport := range []string{siotest.Websocket, siotest.Polling} {
		t.Run(transport, func(t *testing.T) {
			_, rec, base := newServer(t, socketio.Config{})
			c, err := siotest.Dial(ctx(t), base, siotest.Options{Transport: transport, Namespace: "/api/test"})
			if err != nil {
				t.Fatal(err)
			}
			defer c.Disconnect()
			if err := c.Emit("echo", map[string]any{"t": "w", "v": []byte{7, 0}}); err != nil {
				t.Fatal(err)
			}
			ev, err := c.WaitEvent(ctx(t), "echoed")
			if err != nil {
				t.Fatal(err)
			}
			if v := as[map[string]any](t, ev.Args[0])["v"]; !bytes.Equal(as[[]byte](t, v), []byte{7, 0}) {
				t.Fatalf("echoed %v", ev.Args)
			}
			rec.mu.Lock()
			got := as[map[string]any](t, rec.events[0][0])["v"]
			rec.mu.Unlock()
			if b, ok := got.([]byte); !ok || !bytes.Equal(b, []byte{7, 0}) {
				t.Fatalf("server got %T %v", got, got)
			}

			if err := c.Emit("push"); err != nil {
				t.Fatal(err)
			}
			blob, err := c.WaitEvent(ctx(t), "blob")
			if err != nil || !bytes.Equal(as[[]byte](t, blob.Args[0]), []byte{1, 2, 3}) || blob.AckID == "" {
				t.Fatalf("blob %v %v", blob, err)
			}
			if err := c.Ack(blob.AckID, "thanks"); err != nil {
				t.Fatal(err)
			}
			select {
			case args := <-rec.acked:
				if len(args) != 1 || args[0] != "thanks" {
					t.Fatalf("ack args %v", args)
				}
			case <-time.After(3 * time.Second):
				t.Fatal("callback never ran")
			}
		})
	}
}

func TestServerAndClientDisconnects(t *testing.T) {
	_, rec, base := newServer(t, socketio.Config{})
	c, err := siotest.Dial(ctx(t), base, siotest.Options{Namespace: "/api/test"})
	if err != nil {
		t.Fatal(err)
	}
	if err := c.Emit("leave"); err != nil {
		t.Fatal(err)
	}
	if !c.WaitDisconnected(ctx(t)) {
		t.Fatal("still connected")
	}
	c.Drop()

	c2, err := siotest.Dial(ctx(t), base, siotest.Options{Namespace: "/api/test", Transport: siotest.Polling})
	if err != nil {
		t.Fatal(err)
	}
	if err := c2.LeaveNamespace(); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		rec.mu.Lock()
		n := len(rec.disconnects)
		rec.mu.Unlock()
		if n == 2 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	c2.Drop()
	rec.mu.Lock()
	defer rec.mu.Unlock()
	if len(rec.disconnects) != 2 || rec.disconnects[0] != "server disconnect" || rec.disconnects[1] != "client disconnect" {
		t.Fatalf("reasons %v", rec.disconnects)
	}
}

func TestTransportCloseRunsTheDisconnectHandler(t *testing.T) {
	srv, rec, base := newServer(t, socketio.Config{})
	c, err := siotest.Dial(ctx(t), base, siotest.Options{Namespace: "/api/test"})
	if err != nil {
		t.Fatal(err)
	}
	c.Drop()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) && srv.SessionCount() > 0 {
		time.Sleep(10 * time.Millisecond)
	}
	rec.mu.Lock()
	defer rec.mu.Unlock()
	if len(rec.disconnects) != 1 || rec.disconnects[0] != "transport close" {
		t.Fatalf("reasons %v", rec.disconnects)
	}
}

func TestPingTimeoutDropsTheSession(t *testing.T) {
	_, _, base := newServer(t, socketio.Config{PingInterval: 50 * time.Millisecond, PingTimeout: 50 * time.Millisecond})
	res, body := get(t, base+"/socket.io/?EIO=4&transport=polling", nil)
	if res.StatusCode != 200 || body[0] != '0' {
		t.Fatal(body)
	}
	var open struct {
		SID string `json:"sid"`
	}
	_ = json.Unmarshal([]byte(body[1:]), &open)
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		_, polled := get(t, base+"/socket.io/?EIO=4&transport=polling&sid="+open.SID, nil)
		for _, packet := range strings.Split(polled, "\x1e") {
			if packet == "1" {
				return
			}
		}
	}
	t.Fatal("session kept without pongs")
}

func TestNonASCIIIsEscapedLikeJSONDumps(t *testing.T) {
	srv := socketio.NewServer(socketio.Config{})
	srv.Handle("/x", &socketio.Namespace{Connect: func(s *socketio.Socket, _ any) error {
		return s.Emit("e", "olá <b>")
	}})
	httpSrv := httptest.NewServer(srv)
	defer httpSrv.Close()
	_, body := get(t, httpSrv.URL+"/socket.io/?EIO=4&transport=polling", nil)
	var open struct {
		SID string `json:"sid"`
	}
	_ = json.Unmarshal([]byte(body[1:]), &open)
	post, err := http.Post(httpSrv.URL+"/socket.io/?EIO=4&transport=polling&sid="+open.SID, "text/plain", strings.NewReader("40/x,"))
	if err != nil {
		t.Fatal(err)
	}
	post.Body.Close()
	_, polled := get(t, httpSrv.URL+"/socket.io/?EIO=4&transport=polling&sid="+open.SID, nil)
	want := "42/x,[\"e\",\"ol" + "\\" + "u00e1 <b>\"]\x1e40/x,{\"sid\":"
	if !strings.HasPrefix(polled, want) {
		t.Fatalf("payload %q", polled)
	}
}

// as is a checked type assertion for tests.
func as[T any](t *testing.T, value any) T {
	t.Helper()
	out, ok := value.(T)
	if !ok {
		t.Fatalf("%T is not %T", value, out)
	}
	return out
}
