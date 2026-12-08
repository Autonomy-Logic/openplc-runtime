// SPDX-License-Identifier: GPL-3.0-only
// Copyright (c) 2026 Autonomy®

package discovery

import (
	"encoding/json"
	"errors"
	"net"
	"os"
	"strings"
	"testing"
	"time"
)

func ephemeralPort(t *testing.T) int {
	t.Helper()
	conn, err := net.ListenPacket("udp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := conn.LocalAddr().(*net.UDPAddr).Port
	_ = conn.Close()
	return port
}

type project struct{ name, timestamp string }

func (p *project) AdvertisedFields() map[string]string {
	return map[string]string{"project_timestamp": p.timestamp, "project_name": p.name}
}

func runningResponder(t *testing.T, advertiser ProjectAdvertiser) int {
	t.Helper()
	port := ephemeralPort(t)
	r := NewResponder("v4.1.3", advertiser, discardLogger())
	r.Port = port
	if !r.Start() {
		t.Fatal("start failed")
	}
	t.Cleanup(r.Stop)
	return port
}

func probe(t *testing.T, port int, payload []byte, timeout time.Duration) []byte {
	t.Helper()
	conn, err := net.ListenPacket("udp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if _, err := conn.WriteTo(payload, &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: port}); err != nil {
		t.Fatal(err)
	}
	if err := conn.SetReadDeadline(time.Now().Add(timeout)); err != nil {
		t.Fatal(err)
	}
	buf := make([]byte, 4096)
	n, _, err := conn.ReadFrom(buf)
	var netErr net.Error
	if errors.As(err, &netErr) && netErr.Timeout() {
		return nil
	}
	if err != nil {
		t.Fatal(err)
	}
	return buf[:n]
}

func TestValidMagicReturnsTheRecord(t *testing.T) {
	port := runningResponder(t, nil)
	reply := probe(t, port, []byte(DiscoveryMagic), 500*time.Millisecond)
	hostname, _ := os.Hostname()
	if string(reply) != `{"service":"openplc-runtime","protocol_version":1,"runtime_version":"v4.1.3","hostname":"`+hostname+`","api_port":8443}` {
		t.Fatalf("reply %s", reply)
	}
}

func TestReplyAdvertisesTheStoredProject(t *testing.T) {
	port := runningResponder(t, &project{name: "Línea 1", timestamp: "2026-01-01T00:00:00Z"})
	reply := probe(t, port, []byte(DiscoveryMagic), 500*time.Millisecond)
	if !strings.HasSuffix(string(reply), `"api_port":8443,"project_name":"L\u00ednea 1","project_timestamp":"2026-01-01T00:00:00Z"}`) {
		t.Fatalf("reply %s", reply)
	}
	var decoded map[string]any
	if err := json.Unmarshal(reply, &decoded); err != nil || decoded["project_name"] != "Línea 1" {
		t.Fatalf("decoded %v %v", decoded, err)
	}
}

func TestGarbageAndOversizedPacketsAreDropped(t *testing.T) {
	port := runningResponder(t, nil)
	if probe(t, port, []byte("hello world"), 300*time.Millisecond) != nil {
		t.Fatal("garbage must be dropped")
	}
	oversized := []byte(DiscoveryMagic + strings.Repeat("X", MaxRequestBytes+32))
	if probe(t, port, oversized, 300*time.Millisecond) != nil {
		t.Fatal("an oversized packet must be dropped")
	}
	if probe(t, port, []byte(DiscoveryMagic+"\n"), 500*time.Millisecond) == nil {
		t.Fatal("trailing whitespace is accepted")
	}
}

func TestRateLimitDropsRapidRepeats(t *testing.T) {
	port := runningResponder(t, nil)
	if probe(t, port, []byte(DiscoveryMagic), 500*time.Millisecond) == nil {
		t.Fatal("first probe unanswered")
	}
	if probe(t, port, []byte(DiscoveryMagic), 50*time.Millisecond) != nil {
		t.Fatal("a repeat inside the window must be dropped")
	}
	time.Sleep(PerIPRateLimit + 50*time.Millisecond)
	if probe(t, port, []byte(DiscoveryMagic), 500*time.Millisecond) == nil {
		t.Fatal("a probe after the window must be answered")
	}
}

func TestBindFailureIsGraceful(t *testing.T) {
	port := ephemeralPort(t)
	primary := NewResponder("v1", nil, discardLogger())
	primary.Port = port
	if !primary.Start() {
		t.Fatal("start failed")
	}
	defer primary.Stop()
	secondary := NewResponder("v1", nil, discardLogger())
	secondary.Port = port
	_ = secondary.Start()
	secondary.Stop()
	secondary.Stop()
}
