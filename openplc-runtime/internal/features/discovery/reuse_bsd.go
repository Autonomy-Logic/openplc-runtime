// SPDX-License-Identifier: GPL-3.0-only
// Copyright (c) 2026 Autonomy®

//go:build darwin || freebsd || netbsd || openbsd || dragonfly

package discovery

import "syscall"

const soReusePort = syscall.SO_REUSEPORT
