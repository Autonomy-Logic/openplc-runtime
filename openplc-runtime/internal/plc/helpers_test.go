// SPDX-License-Identifier: GPL-3.0-only
// Copyright (c) 2026 Autonomy®

package plc

import (
	"bufio"
	"context"
	"fmt"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

// TestMain lets the test binary stand in for plc_main when PLC_FAKE_SOCKET is set.
func TestMain(m *testing.M) {
	if socket := os.Getenv("PLC_FAKE_SOCKET"); socket != "" {
		os.Exit(fakePLCMain(socket))
	}
	os.Exit(m.Run())
}

// fakePLCMain records its arguments, serves "<CMD>:OK" lines and exits with PLC_FAKE_EXIT unless in safe mode.
func fakePLCMain(socket string) int {
	args := strings.Join(os.Args[1:], " ")
	if file := os.Getenv("PLC_FAKE_ARGS"); file != "" {
		f, err := os.OpenFile(file, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
		if err == nil {
			_, _ = fmt.Fprintln(f, args)
			_ = f.Close()
		}
	}
	if logSocket := os.Getenv("PLC_FAKE_LOG"); logSocket != "" {
		if conn, err := net.Dial("unix", logSocket); err == nil {
			_, _ = fmt.Fprintf(conn, "[WARN] fake plc_main started with %q\n", args)
			_ = conn.Close()
		}
	}
	_ = os.Remove(socket)
	listener, err := net.Listen("unix", socket)
	if err != nil {
		return 3
	}
	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			go func() {
				defer conn.Close()
				scanner := bufio.NewScanner(conn)
				for scanner.Scan() {
					_, _ = fmt.Fprintf(conn, "%s:OK\n", scanner.Text())
				}
			}()
		}
	}()
	if code, err := strconv.Atoi(os.Getenv("PLC_FAKE_EXIT")); err == nil && !strings.Contains(args, "--safe-mode") {
		time.Sleep(300 * time.Millisecond)
		_ = listener.Close()
		return code
	}
	time.Sleep(time.Minute)
	return 0
}

// shortDir returns a temporary folder with a path short enough for a unix socket.
func shortDir(t *testing.T) string {
	t.Helper()
	dir, err := os.MkdirTemp("/tmp", "plc")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	return dir
}

// captured records log lines for assertions.
type captured struct {
	mu      sync.Mutex
	records []capturedRecord
}

type capturedRecord struct {
	level   slog.Level
	message string
}

func (c *captured) Enabled(context.Context, slog.Level) bool { return true }
func (c *captured) Handle(_ context.Context, r slog.Record) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.records = append(c.records, capturedRecord{r.Level, r.Message})
	return nil
}
func (c *captured) WithAttrs([]slog.Attr) slog.Handler { return c }
func (c *captured) WithGroup(string) slog.Handler      { return c }

func (c *captured) messages(level slog.Level) []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	var out []string
	for _, r := range c.records {
		if r.level == level {
			out = append(out, r.message)
		}
	}
	return out
}

func (c *captured) contains(level slog.Level, part string) bool {
	for _, m := range c.messages(level) {
		if strings.Contains(m, part) {
			return true
		}
	}
	return false
}

func newCapture() (*captured, *slog.Logger) {
	c := &captured{}
	return c, slog.New(c)
}

func waitFor(t *testing.T, timeout time.Duration, predicate func() bool) bool {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if predicate() {
			return true
		}
		time.Sleep(50 * time.Millisecond)
	}
	return predicate()
}

func readLines(t *testing.T, path string) []string {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil
	}
	return strings.Split(strings.TrimRight(string(raw), "\n"), "\n")
}

func repoFile(parts ...string) string {
	return filepath.Join(append([]string{"..", "..", ".."}, parts...)...)
}
