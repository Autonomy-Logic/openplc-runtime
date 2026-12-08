// SPDX-License-Identifier: GPL-3.0-only
// Copyright (c) 2026 Autonomy®

//go:build !unix

package hmi

import "os"

// ownerOnly refuses every socket where file ownership cannot be checked.
func ownerOnly(_, _ os.FileInfo) bool { return false }
