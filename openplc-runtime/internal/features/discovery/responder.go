// SPDX-License-Identifier: GPL-3.0-only
// Copyright (c) 2026 Autonomy®

package discovery

import (
	"context"
	"fmt"
	"log/slog"
	"net"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf16"
)

// Protocol constants of network_discovery.py.
const (
	DiscoveryPort         = 33333
	DiscoveryMagic        = "OPENPLC_DISCOVER_V1"
	ProtocolVersion       = 1
	APIPort               = 8443
	MaxRequestBytes       = 64
	PerIPRateLimit        = 100 * time.Millisecond
	rateLimitCacheEntries = 1024
	rateLimitCacheMaxAge  = 60 * time.Second
)

// ProjectAdvertiser is project_snapshot.advertised_fields: project_name and project_timestamp,
// empty when no project is stored.
type ProjectAdvertiser interface {
	AdvertisedFields() map[string]string
}

// Responder answers OPENPLC_DISCOVER_V1 probes on UDP so the editor finds this runtime on the LAN.
type Responder struct {
	Port           int
	RuntimeVersion string
	Project        ProjectAdvertiser // nil advertises no project
	Logger         *slog.Logger

	mu       sync.Mutex
	conn     net.PacketConn
	done     chan struct{}
	lastSeen map[string]time.Time
	now      func() time.Time
}

// NewResponder listens on DiscoveryPort once started.
func NewResponder(runtimeVersion string, project ProjectAdvertiser, logger *slog.Logger) *Responder {
	return &Responder{Port: DiscoveryPort, RuntimeVersion: runtimeVersion, Project: project, Logger: logger}
}

// Start binds UDP 0.0.0.0:Port and serves probes until Stop; a bind failure is logged and returns false.
func (s *Responder) Start() bool {
	config := net.ListenConfig{Control: reuseAddress}
	conn, err := config.ListenPacket(context.Background(), "udp4", "0.0.0.0:"+strconv.Itoa(s.Port))
	if err != nil {
		s.Logger.Warn(fmt.Sprintf("Discovery responder could not bind UDP %d: %v. Editor LAN search will not find this runtime.", s.Port, err))
		return false
	}
	s.mu.Lock()
	s.conn = conn
	s.done = make(chan struct{})
	s.lastSeen = map[string]time.Time{}
	if s.now == nil {
		s.now = time.Now
	}
	done := s.done
	s.mu.Unlock()
	go s.run(conn, done)
	s.Logger.Info(fmt.Sprintf("Discovery responder listening on UDP %d", s.Port))
	return true
}

// Stop closes the socket and waits for the serving goroutine.
func (s *Responder) Stop() {
	s.mu.Lock()
	conn, done := s.conn, s.done
	s.conn, s.done = nil, nil
	s.mu.Unlock()
	if conn == nil {
		return
	}
	_ = conn.Close()
	<-done
}

func (s *Responder) run(conn net.PacketConn, done chan struct{}) {
	defer close(done)
	buf := make([]byte, MaxRequestBytes+1)
	for {
		n, addr, err := conn.ReadFrom(buf)
		if err != nil {
			return
		}
		s.handle(conn, buf[:n], addr)
	}
}

func trimASCIISpace(b []byte) string {
	return strings.Trim(string(b), " \t\n\r\x0b\x0c")
}

func (s *Responder) handle(conn net.PacketConn, data []byte, addr net.Addr) {
	if len(data) > MaxRequestBytes || trimASCIISpace(data) != DiscoveryMagic {
		return
	}
	udp, ok := addr.(*net.UDPAddr)
	if !ok {
		return
	}
	source := udp.IP.String()
	now := s.now()
	if last, seen := s.lastSeen[source]; seen && now.Sub(last) < PerIPRateLimit {
		return
	}
	s.lastSeen[source] = now
	if len(s.lastSeen) > rateLimitCacheEntries {
		for ip, seen := range s.lastSeen {
			if now.Sub(seen) > rateLimitCacheMaxAge {
				delete(s.lastSeen, ip)
			}
		}
	}
	if _, err := conn.WriteTo(s.payload(), addr); err != nil {
		s.Logger.Debug("Discovery reply to "+source+" failed", "err", err)
	}
}

// payload is the reply json.dumps writes: insertion order, compact separators, ASCII only.
func (s *Responder) payload() []byte {
	hostname, err := os.Hostname()
	if err != nil {
		hostname = ""
	}
	var b strings.Builder
	b.WriteString(`{"service":"openplc-runtime","protocol_version":` + strconv.Itoa(ProtocolVersion) + `,"runtime_version":`)
	asciiJSON(&b, s.RuntimeVersion)
	b.WriteString(`,"hostname":`)
	asciiJSON(&b, hostname)
	b.WriteString(`,"api_port":` + strconv.Itoa(APIPort))
	if s.Project != nil {
		fields := s.Project.AdvertisedFields()
		for _, key := range []string{"project_name", "project_timestamp"} {
			if value, ok := fields[key]; ok {
				b.WriteString(`,"` + key + `":`)
				asciiJSON(&b, value)
			}
		}
	}
	b.WriteByte('}')
	return []byte(b.String())
}

// asciiJSON writes s the way json.dumps does with ensure_ascii=True.
func asciiJSON(b *strings.Builder, s string) {
	b.WriteByte('"')
	for _, r := range s {
		switch r {
		case '"':
			b.WriteString(`\"`)
		case '\\':
			b.WriteString(`\\`)
		case '\n':
			b.WriteString(`\n`)
		case '\r':
			b.WriteString(`\r`)
		case '\t':
			b.WriteString(`\t`)
		case '\b':
			b.WriteString(`\b`)
		case '\f':
			b.WriteString(`\f`)
		default:
			switch {
			case r >= 0x20 && r <= 0x7e:
				b.WriteRune(r)
			case r > 0xffff:
				hi, lo := utf16.EncodeRune(r)
				fmt.Fprintf(b, `\u%04x\u%04x`, hi, lo)
			default:
				fmt.Fprintf(b, `\u%04x`, r)
			}
		}
	}
	b.WriteByte('"')
}
