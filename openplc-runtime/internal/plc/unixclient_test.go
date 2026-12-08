// SPDX-License-Identifier: GPL-3.0-only
// Copyright (c) 2026 Autonomy®

package plc

import (
	"bufio"
	"net"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// fakeRuntime replies "<CMD>:OK", late for SLOW and twice for DOUBLE.
type fakeRuntime struct {
	path        string
	listener    net.Listener
	mu          sync.Mutex
	received    []string
	connections atomic.Int32
}

func newFakeRuntime(t *testing.T) *fakeRuntime {
	t.Helper()
	path := filepath.Join(shortDir(t), "s")
	listener, err := net.Listen("unix", path)
	if err != nil {
		t.Fatal(err)
	}
	f := &fakeRuntime{path: path, listener: listener}
	t.Cleanup(func() { _ = listener.Close() })
	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			f.connections.Add(1)
			go f.serve(conn)
		}
	}()
	return f
}

func (f *fakeRuntime) serve(conn net.Conn) {
	defer conn.Close()
	scanner := bufio.NewScanner(conn)
	scanner.Buffer(make([]byte, 4096), 1<<20)
	for scanner.Scan() {
		cmd := strings.TrimSpace(scanner.Text())
		f.mu.Lock()
		f.received = append(f.received, cmd)
		f.mu.Unlock()
		var err error
		switch cmd {
		case "SLOW":
			time.Sleep(300 * time.Millisecond)
			_, err = conn.Write([]byte("SLOW:OK\n"))
		case "DOUBLE":
			_, err = conn.Write([]byte("DOUBLE:OK\nDOUBLE:EXTRA\n"))
		default:
			_, err = conn.Write([]byte(cmd + ":OK\n"))
		}
		if err != nil {
			return
		}
	}
}

func (f *fakeRuntime) commands() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.received...)
}

func connectedClient(t *testing.T, f *fakeRuntime) *Client {
	t.Helper()
	_, logger := newCapture()
	c := NewClient(f.path, logger)
	if err := c.Connect(); err != nil || !c.IsConnected() {
		t.Fatalf("connect: %v", err)
	}
	t.Cleanup(c.Close)
	return c
}

func mustReply(t *testing.T, c *Client, message, want string) {
	t.Helper()
	got, err := c.SendAndReceive(message, DefaultReplyTimeout)
	if err != nil || got != want {
		t.Fatalf("%q: got %q (%v), want %q", message, got, err, want)
	}
}

func TestReplyAfterTimeoutIsNotReadAsNextAnswer(t *testing.T) {
	f := newFakeRuntime(t)
	c := connectedClient(t, f)
	if got, err := c.SendAndReceive("SLOW\n", 100*time.Millisecond); err != nil || got != "" {
		t.Fatalf("late reply must be None, got %q %v", got, err)
	}
	time.Sleep(400 * time.Millisecond)
	mustReply(t, c, "PING\n", "PING:OK")
	mustReply(t, c, "STATUS\n", "STATUS:OK")
	if n := f.connections.Load(); n != 2 {
		t.Fatalf("connections %d", n)
	}
}

func TestExtraReplyReopensTheConnection(t *testing.T) {
	f := newFakeRuntime(t)
	c := connectedClient(t, f)
	mustReply(t, c, "DOUBLE\n", "DOUBLE:OK")
	mustReply(t, c, "PING\n", "PING:OK")
	if n := f.connections.Load(); n != 2 {
		t.Fatalf("connections %d", n)
	}
}

func TestOverLongCommandIsRefusedBeforeSending(t *testing.T) {
	f := newFakeRuntime(t)
	c := connectedClient(t, f)
	mustReply(t, c, "DEBUG:"+strings.Repeat("A", MaxCommandLength)+"\n", TooLongReply)
	mustReply(t, c, "PING\n", "PING:OK")
	if got := f.commands(); !slices.Equal(got, []string{"PING"}) {
		t.Fatalf("received %v", got)
	}
}

func TestCommandAtTheLimitIsSent(t *testing.T) {
	f := newFakeRuntime(t)
	c := connectedClient(t, f)
	cmd := strings.Repeat("D", MaxCommandLength)
	mustReply(t, c, cmd+"\n", cmd+":OK")
}

func TestReplyLeftBySendMessageIsDiscarded(t *testing.T) {
	f := newFakeRuntime(t)
	c := connectedClient(t, f)
	if err := c.SendMessage("STOP\n"); err != nil {
		t.Fatal(err)
	}
	time.Sleep(100 * time.Millisecond)
	mustReply(t, c, "PING\n", "PING:OK")
	if n := f.connections.Load(); n != 1 {
		t.Fatalf("connections %d", n)
	}
}

func TestUnconnectedClientRefuses(t *testing.T) {
	_, logger := newCapture()
	c := NewClient(filepath.Join(shortDir(t), "missing"), logger)
	if err := c.Connect(); err == nil || !strings.HasPrefix(err.Error(), "Socket not found: ") {
		t.Fatalf("connect to a missing socket: %v", err)
	}
	if _, err := c.SendAndReceive("PING\n", DefaultReplyTimeout); err != ErrNotConnected {
		t.Fatalf("send: %v", err)
	}
	if err := c.SendMessage("STOP\n"); err != ErrNotConnected {
		t.Fatalf("send_message: %v", err)
	}
}
