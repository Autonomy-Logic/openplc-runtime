// SPDX-License-Identifier: GPL-3.0-only
// Copyright (c) 2026 Autonomy®

package plc

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"os"
	"strings"
	"sync"
	"time"
)

const (
	// MaxCommandLength is the longest command line plc_main accepts (COMMAND_BUFFER_SIZE - 1).
	MaxCommandLength = 8191
	// MaxReplySize is the largest reply read (MAX_RESPONSE_SIZE plus margin).
	MaxReplySize = 65536 + 256
	// TooLongReply answers a command over MaxCommandLength without sending it.
	TooLongReply = "COMMAND:ERROR_TOO_LONG"
	// DefaultReplyTimeout is the send_and_receive default.
	DefaultReplyTimeout = 500 * time.Millisecond
	connectTimeout      = time.Second
)

// ErrNotConnected is the RuntimeError("Socket not connected") of SyncUnixClient.
var ErrNotConnected = errors.New("Socket not connected")

// Commander sends one command line to plc_main and returns its one-line reply.
type Commander interface {
	IsConnected() bool
	// SendAndReceive returns "" when no reply came (Python None) and ErrNotConnected without a connection.
	SendAndReceive(message string, timeout time.Duration) (string, error)
}

// Client is SyncUnixClient: the command connection to plc_main.
type Client struct {
	path   string
	logger *slog.Logger

	mu   sync.Mutex
	conn *net.UnixConn
}

var _ Commander = (*Client)(nil)

// NewClient talks to the socket at path once connected.
func NewClient(path string, logger *slog.Logger) *Client {
	return &Client{path: path, logger: logger}
}

// Path is the socket path.
func (c *Client) Path() string { return c.path }

// IsConnected tells whether a connection is open.
func (c *Client) IsConnected() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.conn != nil
}

func dialUnix(path string) (*net.UnixConn, error) {
	conn, err := net.DialTimeout("unix", path, connectTimeout)
	if err != nil {
		return nil, err
	}
	unix, ok := conn.(*net.UnixConn)
	if !ok {
		_ = conn.Close()
		return nil, errors.New("not a unix socket connection")
	}
	return unix, nil
}

// Connect replaces the connection; it fails only when the socket file is missing, and
// leaves the client unconnected on any other failure.
func (c *Client) Connect() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.closeLocked()
	if _, err := os.Stat(c.path); err != nil {
		return fmt.Errorf("Socket not found: %s", c.path)
	}
	c.logger.Debug(fmt.Sprintf("Connecting to socket %s", c.path))
	conn, err := dialUnix(c.path)
	if err != nil {
		c.logger.Debug(fmt.Sprintf("Failed to connect: %s", err))
		return nil
	}
	c.conn = conn
	c.logger.Debug(fmt.Sprintf("Connected to server socket %s", c.path))
	return nil
}

// SendMessage writes message without reading a reply; send_and_receive later discards the reply.
func (c *Client) SendMessage(message string) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.conn == nil {
		return ErrNotConnected
	}
	_ = c.conn.SetWriteDeadline(time.Time{})
	if _, err := c.conn.Write([]byte(message)); err != nil {
		c.logger.Error(fmt.Sprintf("Error sending message: %s", err))
	}
	return nil
}

// SendAndReceive sends message and reads its one-line reply. A missing, partial or doubled
// reply reopens the connection so a late reply is never read as the answer to a later request.
func (c *Client) SendAndReceive(message string, timeout time.Duration) (string, error) {
	data := []byte(message)
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.conn == nil {
		return "", ErrNotConnected
	}
	if len(bytes.TrimRight(data, "\n")) > MaxCommandLength {
		c.logger.Error(fmt.Sprintf("Command of %d bytes not sent: the runtime accepts at most %d", len(data), MaxCommandLength))
		return TooLongReply, nil
	}
	c.discardPendingLocked()
	if c.conn == nil {
		return "", ErrNotConnected
	}
	_ = c.conn.SetWriteDeadline(time.Time{})
	if _, err := c.conn.Write(data); err != nil {
		c.logger.Error(fmt.Sprintf("Error sending message: %s", err))
		c.reopenLocked()
		return "", nil
	}

	buf := make([]byte, 0, 4096)
	chunk := make([]byte, 4096)
	for !bytes.Contains(buf, []byte("\n")) && len(buf) < MaxReplySize {
		_ = c.conn.SetReadDeadline(time.Now().Add(timeout))
		n, err := c.conn.Read(chunk)
		buf = append(buf, chunk[:n]...)
		if err != nil {
			if errors.Is(err, io.EOF) {
				break
			}
			if errors.Is(err, os.ErrDeadlineExceeded) {
				c.logger.Warn(fmt.Sprintf("Timeout waiting for reply to %s", strings.TrimSpace(firstRunes(message, 40))))
			} else {
				c.logger.Error(fmt.Sprintf("Error receiving reply: %s", err))
			}
			c.reopenLocked()
			return "", nil
		}
		if n == 0 {
			break
		}
	}
	line, rest, found := bytes.Cut(buf, []byte("\n"))
	if !found || len(bytes.TrimSpace(rest)) > 0 {
		reason := "extra data after the reply"
		if !found {
			reason = "incomplete"
		}
		c.logger.Warn(fmt.Sprintf("Reply out of step with the request (%s); reopening the runtime socket", reason))
		c.reopenLocked()
		if !found {
			return "", nil
		}
	}
	reply := strings.TrimSpace(validUTF8(line))
	if len(reply) > 200 {
		c.logger.Debug(fmt.Sprintf("Received message: %s...", firstRunes(reply, 200)))
	} else {
		c.logger.Debug(fmt.Sprintf("Received message: %s", reply))
	}
	return reply, nil
}

func firstRunes(s string, n int) string {
	runes := []rune(s)
	if len(runes) <= n {
		return s
	}
	return string(runes[:n])
}

// discardPendingLocked drops bytes already waiting on the socket, such as a SendMessage reply.
func (c *Client) discardPendingLocked() {
	if c.conn == nil {
		return
	}
	dropped, err := drainNonBlocking(c.conn)
	if err != nil {
		c.logger.Debug(fmt.Sprintf("Error draining runtime socket: %s", err))
	}
	if dropped > 0 {
		c.logger.Warn(fmt.Sprintf("Discarded %d stale bytes from the runtime socket", dropped))
	}
}

func (c *Client) reopenLocked() {
	c.closeLocked()
	conn, err := dialUnix(c.path)
	if err != nil {
		c.logger.Warn(fmt.Sprintf("Could not reopen the runtime socket: %s", err))
		return
	}
	c.conn = conn
}

func (c *Client) closeLocked() {
	if c.conn != nil {
		c.logger.Debug("Closing connection")
		_ = c.conn.Close()
		c.conn = nil
	}
}

// Close drops the connection.
func (c *Client) Close() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.closeLocked()
}
