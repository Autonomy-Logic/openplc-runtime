// SPDX-License-Identifier: GPL-3.0-only
// Copyright (c) 2026 Autonomy®

//go:build unix

package plc

import (
	"errors"
	"net"
	"syscall"
)

// drainNonBlocking reads what is already queued on conn without waiting for more.
func drainNonBlocking(conn *net.UnixConn) (int, error) {
	raw, err := conn.SyscallConn()
	if err != nil {
		return 0, err
	}
	buf := make([]byte, 4096)
	dropped := 0
	for {
		var n int
		var readErr error
		if err := raw.Read(func(fd uintptr) bool {
			n, readErr = syscall.Read(int(fd), buf)
			return true
		}); err != nil {
			return dropped, err
		}
		if readErr != nil {
			if errors.Is(readErr, syscall.EAGAIN) || errors.Is(readErr, syscall.EWOULDBLOCK) || errors.Is(readErr, syscall.EINTR) {
				return dropped, nil
			}
			return dropped, readErr
		}
		if n <= 0 {
			return dropped, nil
		}
		dropped += n
	}
}
