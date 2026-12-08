// SPDX-License-Identifier: GPL-3.0-only
// Copyright (c) 2026 Autonomy®

package plc

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"os"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"
)

// MaxLogLineBytes bounds one line read from the log socket or a child's output; the rest is dropped.
const MaxLogLineBytes = 256 * 1024

var logPattern = regexp.MustCompile(`^\[([\p{L}\p{N}_]+)\]\s*(.*)$`)

var levelMap = map[string]Level{
	"DEBUG": LevelDebug, "INFO": LevelInfo, "WARN": LevelWarning, "WARNING": LevelWarning,
	"ERROR": LevelError, "CRITICAL": LevelCritical,
}

func normalizeLevelName(name string) string {
	if name == "WARN" {
		return "WARNING"
	}
	return name
}

// ParseAndLog is LogParser.parse_and_log: one line from plc_main or EtherDOG into the buffer.
func (b *LogBuffer) ParseAndLog(line string) {
	sline := strings.TrimSpace(line)
	if sline == "" {
		return
	}
	timestamp := strconv.FormatInt(b.now().Unix(), 10)
	level := LevelInfo
	var entry *Record
	if decoded, err := decodeJSON([]byte(sline)); err == nil {
		if parsed, ok := decoded.(*Record); ok {
			if _, has := parsed.Get("message"); has {
				parsed.SetDefault("timestamp", timestamp)
				var name any = "INFO"
				if value, ok := parsed.Get("level"); ok {
					name = value
				}
				if s, isString := name.(string); isString {
					s = normalizeLevelName(s)
					name = s
					if mapped, known := levelMap[s]; known {
						level = mapped
					}
				}
				parsed.Set("level", name)
				entry = parsed
			}
		}
	}
	if entry == nil {
		levelName, message := "INFO", sline
		if match := logPattern.FindStringSubmatch(sline); match != nil {
			levelName = normalizeLevelName(match[1])
			if mapped, known := levelMap[levelName]; known {
				level = mapped
			}
			message = match[2]
		}
		entry = NewRecord()
		entry.Set("timestamp", timestamp)
		entry.Set("level", levelName)
		entry.Set("message", message)
	}
	if !b.Enabled(level) {
		return
	}
	text, err := pyDumps(entry)
	if err != nil {
		text = sline
	}
	b.handle(level, text, entry, true)
}

// lineReader splits like Python text mode (universal newlines) and bounds each line.
type lineReader struct {
	r *bufio.Reader
}

func newLineReader(r io.Reader) *lineReader { return &lineReader{r: bufio.NewReaderSize(r, 4096)} }

// next returns one line without its terminator; io.EOF once the stream ends with nothing pending.
func (l *lineReader) next() (string, error) {
	var buf []byte
	for {
		c, err := l.r.ReadByte()
		if err != nil {
			if len(buf) > 0 && errors.Is(err, io.EOF) {
				return validUTF8(buf), nil
			}
			return "", err
		}
		switch c {
		case '\n':
			return validUTF8(buf), nil
		case '\r':
			if peek, err := l.r.Peek(1); err == nil && peek[0] == '\n' {
				_, _ = l.r.ReadByte()
			}
			return validUTF8(buf), nil
		}
		if len(buf) < MaxLogLineBytes {
			buf = append(buf, c)
		}
	}
}

// validUTF8 decodes like bytes.decode("utf-8", errors="replace").
func validUTF8(raw []byte) string {
	if utf8.Valid(raw) {
		return string(raw)
	}
	var b strings.Builder
	for i := 0; i < len(raw); {
		r, size := utf8.DecodeRune(raw[i:])
		if r == utf8.RuneError && size == 1 {
			b.WriteRune(utf8.RuneError)
		} else {
			b.Write(raw[i : i+size])
		}
		i += size
	}
	return b.String()
}

// LogServer is UnixLogServer: plc_main and EtherDOG write their log lines to it.
type LogServer struct {
	path   string
	logs   *LogBuffer
	logger *slog.Logger

	mu       sync.Mutex
	listener net.Listener
	clients  map[net.Conn]struct{}
	running  bool
}

// NewLogServer listens on path once started.
func NewLogServer(path string, logs *LogBuffer, logger *slog.Logger) *LogServer {
	return &LogServer{path: path, logs: logs, logger: logger, clients: map[net.Conn]struct{}{}}
}

// Running tells whether the server accepts clients.
func (s *LogServer) Running() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.running
}

// Start binds the socket, replacing a stale one; failures are logged.
func (s *LogServer) Start() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.running {
		s.logger.Warn("Server already running")
		return
	}
	if err := os.Remove(s.path); err != nil && !errors.Is(err, os.ErrNotExist) {
		if _, statErr := os.Lstat(s.path); statErr == nil {
			s.logger.Error(fmt.Sprintf("Failed to start server: %s", err))
			return
		}
	}
	listener, err := net.Listen("unix", s.path)
	if err != nil {
		s.logger.Error(fmt.Sprintf("Failed to start server: %s", err))
		return
	}
	if unix, ok := listener.(*net.UnixListener); ok {
		unix.SetUnlinkOnClose(false)
	}
	s.listener = listener
	s.running = true
	go s.accept(listener)
	s.logger.Info(fmt.Sprintf("Log server started at %s", s.path))
}

func (s *LogServer) accept(listener net.Listener) {
	for {
		conn, err := listener.Accept()
		if err != nil {
			if errors.Is(err, net.ErrClosed) {
				return
			}
			s.logger.Error(fmt.Sprintf("Socket error: %s", err))
			time.Sleep(100 * time.Millisecond)
			continue
		}
		s.mu.Lock()
		if s.listener != listener {
			s.mu.Unlock()
			_ = conn.Close()
			return
		}
		s.clients[conn] = struct{}{}
		s.mu.Unlock()
		go s.serve(conn)
		s.logger.Info("Client connected")
	}
}

func (s *LogServer) serve(conn net.Conn) {
	reader := newLineReader(conn)
	for {
		line, err := reader.next()
		if err != nil {
			if !errors.Is(err, io.EOF) && !errors.Is(err, net.ErrClosed) {
				s.logger.Error(fmt.Sprintf("Socket error: %s", err))
			}
			break
		}
		s.logs.ParseAndLog(line)
	}
	s.mu.Lock()
	delete(s.clients, conn)
	s.mu.Unlock()
	_ = conn.Close()
	s.logger.Info("Client disconnected")
}

// Stop closes the socket and every client and removes the socket file.
func (s *LogServer) Stop() {
	s.mu.Lock()
	if !s.running {
		s.mu.Unlock()
		s.logger.Warn("Server not running")
		return
	}
	s.running = false
	if s.listener != nil {
		_ = s.listener.Close()
		s.listener = nil
	}
	for conn := range s.clients {
		_ = conn.Close()
	}
	clear(s.clients)
	s.mu.Unlock()
	if err := os.Remove(s.path); err != nil {
		if _, statErr := os.Lstat(s.path); statErr == nil {
			s.logger.Error("Failed to remove socket file")
		}
	}
	s.logger.Info("Log server stopped")
}
