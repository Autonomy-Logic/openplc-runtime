// SPDX-License-Identifier: GPL-3.0-only
// Copyright (c) 2026 Autonomy®

//go:build linux && (mips || mipsle || mips64 || mips64le)

package discovery

// soReusePort is SO_REUSEPORT on Linux MIPS.
const soReusePort = 0x200
