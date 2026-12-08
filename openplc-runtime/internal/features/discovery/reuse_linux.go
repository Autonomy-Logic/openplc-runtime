// SPDX-License-Identifier: GPL-3.0-only
// Copyright (c) 2026 Autonomy®

//go:build linux && !(mips || mipsle || mips64 || mips64le)

package discovery

// soReusePort is SO_REUSEPORT on Linux; the syscall package lacks it on some architectures.
const soReusePort = 0xf
