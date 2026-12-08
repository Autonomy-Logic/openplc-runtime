// SPDX-License-Identifier: GPL-3.0-only
// Copyright (c) 2026 Autonomy®

//go:build unix

package hmi

import (
	"os"
	"syscall"
)

// ownerOnly is the _connect_host check: socket and folder belong to this user, the folder is a
// directory no one else may enter.
func ownerOnly(socket, folder os.FileInfo) bool {
	socketStat, ok := socket.Sys().(*syscall.Stat_t)
	if !ok {
		return false
	}
	folderStat, ok := folder.Sys().(*syscall.Stat_t)
	if !ok {
		return false
	}
	euid := uint32(os.Geteuid())
	return socketStat.Uid == euid && folder.IsDir() && folderStat.Uid == euid && folder.Mode().Perm()&0o077 == 0
}
