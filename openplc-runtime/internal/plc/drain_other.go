// SPDX-License-Identifier: GPL-3.0-only
// Copyright (c) 2026 Autonomy®

//go:build !unix

package plc

import (
	"net"
	"os"
	"time"
)

// drainNonBlocking reads what is already queued on conn, waiting at most a millisecond.
func drainNonBlocking(conn *net.UnixConn) (int, error) {
	buf := make([]byte, 4096)
	dropped := 0
	defer func() { _ = conn.SetReadDeadline(time.Time{}) }()
	for {
		_ = conn.SetReadDeadline(time.Now().Add(time.Millisecond))
		n, err := conn.Read(buf)
		dropped += n
		if err != nil {
			if os.IsTimeout(err) {
				return dropped, nil
			}
			return dropped, err
		}
		if n == 0 {
			return dropped, nil
		}
	}
}
