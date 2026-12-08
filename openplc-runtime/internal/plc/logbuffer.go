// SPDX-License-Identifier: GPL-3.0-only
// Copyright (c) 2026 Autonomy®

package plc

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Level is a Python logging level number.
type Level int

// Python logging levels.
const (
	LevelDebug    Level = 10
	LevelInfo     Level = 20
	LevelWarning  Level = 30
	LevelError    Level = 40
	LevelCritical Level = 50
)

// Name is logging.getLevelName.
func (l Level) Name() string {
	switch l {
	case LevelDebug:
		return "DEBUG"
	case LevelInfo:
		return "INFO"
	case LevelWarning:
		return "WARNING"
	case LevelError:
		return "ERROR"
	case LevelCritical:
		return "CRITICAL"
	}
	return "Level " + strconv.Itoa(int(l))
}

// LogCapacity is the BufferHandler capacity.
const LogCapacity = 1000

// LogBuffer is the shared BufferHandler of webserver/logger plus its stdout StreamHandler.
type LogBuffer struct {
	mu        sync.Mutex
	entries   []*Record
	lastID    int64
	capacity  int
	threshold Level

	outMu sync.Mutex
	out   io.Writer
	now   func() time.Time
}

// NewLogBuffer keeps the last LogCapacity entries; DEBUG passes only with printDebug. out may be nil.
func NewLogBuffer(printDebug bool, out io.Writer) *LogBuffer {
	threshold := LevelInfo
	if printDebug {
		threshold = LevelDebug
	}
	return &LogBuffer{capacity: LogCapacity, threshold: threshold, out: out, now: time.Now}
}

// Enabled tells whether level reaches the handlers.
func (b *LogBuffer) Enabled(level Level) bool { return level >= b.threshold }

// Log is logger.log(level, message) on a logger that has both handlers.
func (b *LogBuffer) Log(level Level, message string) {
	if !b.Enabled(level) {
		return
	}
	decoded, err := decodeJSON([]byte(message))
	b.handle(level, message, decoded, err == nil)
}

func (b *LogBuffer) handle(level Level, message string, decoded any, isJSON bool) {
	b.writeHuman(level, message, decoded, isJSON)
	b.store(level, message, decoded, isJSON)
}

// store is BufferHandler.emit with the JsonFormatter.
func (b *LogBuffer) store(level Level, message string, decoded any, isJSON bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.lastID++
	var entry *Record
	if isJSON {
		record, ok := decoded.(*Record)
		if !ok {
			return
		}
		entry = record.clone()
		entry.Set("id", b.lastID)
		entry.SetDefault("timestamp", pyISO(b.now().UTC()))
	} else {
		entry = NewRecord()
		entry.Set("id", b.lastID)
		entry.Set("timestamp", pyISO(b.now().UTC()))
		entry.Set("level", level.Name())
		entry.Set("message", message)
	}
	b.entries = append(b.entries, entry)
	if len(b.entries) > b.capacity {
		b.entries = append([]*Record(nil), b.entries[len(b.entries)-b.capacity:]...)
	}
}

// writeHuman is the HumanReadableFormatter on stdout.
func (b *LogBuffer) writeHuman(level Level, message string, decoded any, isJSON bool) {
	if b.out == nil {
		return
	}
	stamp := b.now().UTC().Format("2006-01-02 15:04:05")
	levelText, text := level.Name(), message
	if isJSON {
		entry, ok := decoded.(*Record)
		if !ok {
			return
		}
		if value, ok := entry.Get("level"); ok {
			levelText = pyStr(value)
		}
		if value, ok := entry.Get("message"); ok {
			text = pyStr(value)
		}
		if value, ok := entry.Get("timestamp"); ok && pyTruthy(value) {
			raw := pyStr(value)
			if isDigitString(raw) {
				if seconds, err := strconv.ParseInt(raw, 10, 64); err == nil {
					stamp = time.Unix(seconds, 0).UTC().Format("2006-01-02 15:04:05")
				}
			} else if s, isString := value.(string); isString {
				if parsed, err := fromISOFormat(strings.ReplaceAll(s, "Z", "+00:00")); err == nil {
					stamp = parsed.t.Format("2006-01-02 15:04:05")
				}
			} else {
				return
			}
		}
	}
	b.outMu.Lock()
	defer b.outMu.Unlock()
	_, _ = fmt.Fprintf(b.out, "[%s] [%s] %s\n", stamp, levelText, text)
}

// Get is BufferHandler.get_logs: copies of the entries of level (if set) with an id of at least minID (if set).
func (b *LogBuffer) Get(minID *int64, level *string) []*Record {
	b.mu.Lock()
	defer b.mu.Unlock()
	out := []*Record{}
	for _, entry := range b.entries {
		if level != nil {
			value, _ := entry.Get("level")
			if s, ok := value.(string); !ok || s != *level {
				continue
			}
		}
		if minID != nil && entryID(entry) < *minID {
			continue
		}
		out = append(out, entry.clone())
	}
	return out
}

func entryID(entry *Record) int64 {
	value, ok := entry.Get("id")
	if !ok {
		return 0
	}
	switch v := value.(type) {
	case int64:
		return v
	case json.Number:
		n, err := v.Int64()
		if err == nil {
			return n
		}
	}
	return 0
}

// Len is the number of buffered entries.
func (b *LogBuffer) Len() int {
	b.mu.Lock()
	defer b.mu.Unlock()
	return len(b.entries)
}

// Clear empties the buffer and restarts the ids at 1.
func (b *LogBuffer) Clear() {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.entries = nil
	b.lastID = 0
}

// Logs is RuntimeManager.get_logs: the filtered entries in the normalize_logs format.
func (b *LogBuffer) Logs(minID *int64, level *string) []*Record {
	return NormalizeLogs(b.Get(minID, level), b.now)
}

func isDigitString(s string) bool {
	if s == "" {
		return false
	}
	for _, c := range s {
		if c < '0' || c > '9' {
			return false
		}
	}
	return true
}

// NormalizeLogs is BufferHandler.normalize_logs; it changes the records it is given.
func NormalizeLogs(entries []*Record, now func() time.Time) []*Record {
	out := make([]*Record, 0, len(entries))
	for _, data := range entries {
		if err := normalizeEntry(data); err != nil {
			malformed := NewRecord()
			malformed.Set("id", nil)
			malformed.Set("timestamp", pyISO(now().UTC()))
			malformed.Set("level", "ERROR")
			malformed.Set("message", fmt.Sprintf("Malformed log: %s (%s)", pyRepr(data), err))
			out = append(out, malformed)
			continue
		}
		out = append(out, data)
	}
	return out
}

func normalizeEntry(data *Record) error {
	if ts, ok := data.Get("timestamp"); ok && pyTruthy(ts) && isDigitString(pyStr(ts)) {
		seconds, err := strconv.ParseInt(pyStr(ts), 10, 64)
		if err != nil {
			return fmt.Errorf("timestamp out of range for platform time_t")
		}
		t := time.Unix(seconds, 0).UTC()
		if t.Year() > 9999 {
			return fmt.Errorf("year %d is out of range", t.Year())
		}
		data.Set("timestamp", pyISO(t))
	}
	if ts, ok := data.Get("timestamp"); ok {
		s, isString := ts.(string)
		if !isString {
			return fmt.Errorf("fromisoformat: argument must be str")
		}
		parsed, err := fromISOFormat(s)
		if err != nil {
			return err
		}
		text := parsed.t.Format("2006-01-02T15:04:05")
		if parsed.aware {
			_, offset := parsed.t.Zone()
			text += formatOffset(offset, false)
		}
		data.Set("timestamp", text)
	}
	data.SetDefault("level", "INFO")
	data.SetDefault("message", "")
	return nil
}

// Handler returns a slog.Handler that logs into the buffer and stdout like get_logger(use_buffer=True).
func (b *LogBuffer) Handler() slog.Handler { return &bufferHandler{buffer: b} }

// Logger is slog.New(b.Handler()).
func (b *LogBuffer) Logger() *slog.Logger { return slog.New(b.Handler()) }

type bufferHandler struct {
	buffer *LogBuffer
	attrs  []slog.Attr
	group  string
}

func slogLevel(level slog.Level) Level {
	switch {
	case level < slog.LevelInfo:
		return LevelDebug
	case level < slog.LevelWarn:
		return LevelInfo
	case level < slog.LevelError:
		return LevelWarning
	case level == slog.LevelError:
		return LevelError
	}
	return LevelCritical
}

func (h *bufferHandler) Enabled(_ context.Context, level slog.Level) bool {
	return h.buffer.Enabled(slogLevel(level))
}

func (h *bufferHandler) Handle(_ context.Context, record slog.Record) error {
	var b strings.Builder
	b.WriteString(record.Message)
	write := func(a slog.Attr) {
		if a.Equal(slog.Attr{}) {
			return
		}
		key := a.Key
		if h.group != "" {
			key = h.group + "." + key
		}
		fmt.Fprintf(&b, " %s=%v", key, a.Value.Resolve().Any())
	}
	for _, a := range h.attrs {
		write(a)
	}
	record.Attrs(func(a slog.Attr) bool {
		write(a)
		return true
	})
	h.buffer.Log(slogLevel(record.Level), b.String())
	return nil
}

func (h *bufferHandler) WithAttrs(attrs []slog.Attr) slog.Handler {
	return &bufferHandler{buffer: h.buffer, attrs: append(append([]slog.Attr(nil), h.attrs...), attrs...), group: h.group}
}

func (h *bufferHandler) WithGroup(name string) slog.Handler {
	group := name
	if h.group != "" {
		group = h.group + "." + name
	}
	return &bufferHandler{buffer: h.buffer, attrs: h.attrs, group: group}
}
