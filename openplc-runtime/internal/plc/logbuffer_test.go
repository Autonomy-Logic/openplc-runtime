// SPDX-License-Identifier: GPL-3.0-only
// Copyright (c) 2026 Autonomy®

package plc

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

func field(t *testing.T, entry *Record, key string) any {
	t.Helper()
	value, ok := entry.Get(key)
	if !ok {
		t.Fatalf("entry %s has no %q", pyRepr(entry), key)
	}
	return value
}

func messagesOf(t *testing.T, entries []*Record) []string {
	out := make([]string, len(entries))
	for i, e := range entries {
		out[i] = pyStr(field(t, e, "message"))
	}
	return out
}

func levelsOf(t *testing.T, entries []*Record) []string {
	out := make([]string, len(entries))
	for i, e := range entries {
		out[i] = pyStr(field(t, e, "level"))
	}
	return out
}

func TestBufferStoresLogs(t *testing.T) {
	b := NewLogBuffer(false, nil)
	b.Logger().Info("Hello World")
	logs := b.Get(nil, nil)
	if len(logs) != 1 || !strings.Contains(pyStr(field(t, logs[0], "message")), "Hello World") {
		t.Fatalf("logs %v", logs)
	}
}

func TestBufferClearWorks(t *testing.T) {
	b := NewLogBuffer(false, nil)
	b.Log(LevelInfo, "A")
	b.Log(LevelInfo, "B")
	b.Clear()
	if len(b.Get(nil, nil)) != 0 {
		t.Fatal("clear must empty the buffer")
	}
	b.Log(LevelInfo, "C")
	if id := field(t, b.Get(nil, nil)[0], "id"); id != int64(1) {
		t.Fatalf("ids restart at 1, got %v", id)
	}
}

func TestMultipleLogsStoredInOrder(t *testing.T) {
	b := NewLogBuffer(false, nil)
	messages := []string{"First log", "Second log", "Third log"}
	for _, m := range messages {
		b.Log(LevelInfo, m)
	}
	if got := messagesOf(t, b.Get(nil, nil)); !slices.Equal(got, messages) {
		t.Fatalf("messages %v", got)
	}
}

func TestDebugIsFilteredUnlessPrintDebug(t *testing.T) {
	for _, printDebug := range []bool{false, true} {
		b := NewLogBuffer(printDebug, nil)
		logger := b.Logger()
		logger.Debug("Debug message")
		logger.Info("Info message")
		logger.Warn("Warning message")
		logger.Error("Error message")
		want := []string{"INFO", "WARNING", "ERROR"}
		if printDebug {
			want = append([]string{"DEBUG"}, want...)
		}
		if got := levelsOf(t, b.Get(nil, nil)); !slices.Equal(got, want) {
			t.Fatalf("print_debug=%v: %v", printDebug, got)
		}
	}
}

func TestBufferKeepsTheLastThousand(t *testing.T) {
	b := NewLogBuffer(false, nil)
	for i := range LogCapacity + 5 {
		b.Log(LevelInfo, fmt.Sprint("line ", i))
	}
	logs := b.Get(nil, nil)
	if len(logs) != LogCapacity || field(t, logs[0], "id") != int64(6) {
		t.Fatalf("len %d first id %v", len(logs), field(t, logs[0], "id"))
	}
}

func TestNormalizeNoMicroseconds(t *testing.T) {
	r := NewRecord()
	r.Set("timestamp", "2024-01-01T12:00:00.123456+00:00")
	out := NormalizeLogs([]*Record{r}, time.Now)
	if got := field(t, out[0], "timestamp"); got != "2024-01-01T12:00:00+0000" {
		t.Fatalf("timestamp %v", got)
	}
}

func TestNormalizeLogRecord(t *testing.T) {
	b := NewLogBuffer(false, nil)
	b.Log(LevelInfo, "Test log for normalization")
	for _, entry := range b.Logs(nil, nil) {
		ts, ok := entry.Get("timestamp")
		if !ok || !strings.HasSuffix(pyStr(ts), "+0000") || strings.Contains(pyStr(ts), ".") {
			t.Fatalf("timestamp %v", ts)
		}
	}
}

func TestFilterLogsByLevel(t *testing.T) {
	b := NewLogBuffer(false, nil)
	b.Log(LevelInfo, "Info log")
	b.Log(LevelError, "Error log")
	logs := b.Get(nil, ptr("ERROR"))
	if len(logs) != 1 || messagesOf(t, logs)[0] != "Error log" {
		t.Fatalf("logs %v", messagesOf(t, logs))
	}
}

func TestFilterLogsByMinIDIsInclusive(t *testing.T) {
	b := NewLogBuffer(false, nil)
	b.Log(LevelInfo, "Log 1")
	b.Log(LevelInfo, "Log 2")
	b.Log(LevelInfo, "Log 3")
	if got := messagesOf(t, b.Get(ptr(int64(2)), nil)); !slices.Equal(got, []string{"Log 2", "Log 3"}) {
		t.Fatalf("messages %v", got)
	}
}

func TestParserNormalizesRuntimeLines(t *testing.T) {
	b := NewLogBuffer(false, nil)
	b.now = func() time.Time { return time.Unix(1759843183, 0) }
	b.ParseAndLog(`{"timestamp":"1759843100","level":"WARN","message":"from core"}` + "\n")
	b.ParseAndLog("[ERROR] bracketed\n")
	b.ParseAndLog("[DEBUG] hidden\n")
	b.ParseAndLog("plain text\n")
	b.ParseAndLog("   \n")
	b.ParseAndLog(`{"no":"message"}`)
	logs := b.Logs(nil, nil)
	got := make([]string, len(logs))
	for i, entry := range logs {
		raw, err := json.Marshal(entry)
		if err != nil {
			t.Fatal(err)
		}
		got[i] = string(raw)
	}
	want := []string{
		`{"id":1,"level":"WARNING","message":"from core","timestamp":"2025-10-07T13:18:20+0000"}`,
		`{"id":2,"level":"ERROR","message":"bracketed","timestamp":"2025-10-07T13:19:43+0000"}`,
		`{"id":3,"level":"INFO","message":"plain text","timestamp":"2025-10-07T13:19:43+0000"}`,
		`{"id":4,"level":"INFO","message":"{\"no\":\"message\"}","timestamp":"2025-10-07T13:19:43+0000"}`,
	}
	if !slices.Equal(got, want) {
		t.Fatalf("got\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
}

func TestMalformedTimestampIsReportedLikePython(t *testing.T) {
	b := NewLogBuffer(false, nil)
	b.ParseAndLog(`{"timestamp":"yesterday","level":"INFO","message":"x"}`)
	logs := b.Logs(nil, nil)
	want := `Malformed log: {'timestamp': 'yesterday', 'level': 'INFO', 'message': 'x', 'id': 1} (Invalid isoformat string: 'yesterday')`
	if got := field(t, logs[0], "message"); got != want || field(t, logs[0], "id") != nil {
		t.Fatalf("message %v", got)
	}
}

func TestHumanReadableStdout(t *testing.T) {
	var out bytes.Buffer
	b := NewLogBuffer(false, &out)
	b.now = func() time.Time { return time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC) }
	b.Log(LevelWarning, "careful")
	b.ParseAndLog(`{"timestamp":"1759843100","level":"ERROR","message":"core"}`)
	want := "[2026-01-02 03:04:05] [WARNING] careful\n[2025-10-07 13:18:20] [ERROR] core\n"
	if out.String() != want {
		t.Fatalf("stdout %q", out.String())
	}
}

func TestFromISOFormat(t *testing.T) {
	cases := map[string]string{
		"2024-01-01T12:00:00.123456+00:00": "2024-01-01T12:00:00+0000",
		"2024-01-01T12:00:00Z":             "2024-01-01T12:00:00+0000",
		"2024-01-01 12:00:00+05:30":        "2024-01-01T12:00:00+0530",
		"2024-01-01T12:00":                 "2024-01-01T12:00:00",
		"2024-01-01":                       "2024-01-01T00:00:00",
	}
	for in, want := range cases {
		r := NewRecord()
		r.Set("timestamp", in)
		if err := normalizeEntry(r); err != nil || field(t, r, "timestamp") != want {
			t.Errorf("%s: %v %v", in, field(t, r, "timestamp"), err)
		}
	}
	for _, bad := range []string{"", "2024-13-01", "noon", "2024-01-01T25:00"} {
		if _, err := fromISOFormat(bad); err == nil {
			t.Errorf("%q must be refused", bad)
		}
	}
}

func TestPyFormatting(t *testing.T) {
	if got := pyFloat(1e16); got != "1e+16" {
		t.Errorf("1e16: %s", got)
	}
	if got := pyFloat(0.0001); got != "0.0001" {
		t.Errorf("0.0001: %s", got)
	}
	if got := pyFloat(1.5); got != "1.5" {
		t.Errorf("1.5: %s", got)
	}
	if got := pyFloat(100); got != "100.0" {
		t.Errorf("100: %s", got)
	}
	if got := pyQuote("it's"); got != `"it's"` {
		t.Errorf("quote: %s", got)
	}
	r := NewRecord()
	r.Set("control", "unix:/run/é")
	r.Set("n", json.Number("1"))
	if got, _ := pyDumps(r); got != "{\"control\": \"unix:/run/\\u00e9\", \"n\": 1}" {
		t.Errorf("dumps: %s", got)
	}
}

func TestLogServerFeedsTheBuffer(t *testing.T) {
	dir := shortDir(t)
	path := filepath.Join(dir, "log.sock")
	b := NewLogBuffer(false, nil)
	server := NewLogServer(path, b, b.Logger())
	server.Start()
	if !server.Running() {
		t.Fatal("server must run")
	}
	conn, err := net.Dial("unix", path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := conn.Write([]byte("[INFO] one\r[WARN] two\n")); err != nil {
		t.Fatal(err)
	}
	_ = conn.Close()
	if !waitFor(t, 3*time.Second, func() bool { return len(b.Get(nil, ptr("WARNING"))) == 1 }) {
		t.Fatalf("logs %v", messagesOf(t, b.Get(nil, nil)))
	}
	server.Stop()
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatal("stop must remove the socket")
	}
	got := messagesOf(t, b.Get(nil, nil))
	for _, want := range []string{"Log server started at " + path, "Client connected", "one", "two", "Log server stopped"} {
		if !slices.Contains(got, want) {
			t.Errorf("missing %q in %v", want, got)
		}
	}
}
