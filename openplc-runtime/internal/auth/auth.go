// SPDX-License-Identifier: GPL-3.0-only
// Copyright (c) 2026 Autonomy®

// Package auth mirrors webserver/config.py, the account model of restapi.py and sessions.py:
// .env secrets, accounts, sessions, rotation, revocation, throttling and flask_jwt_extended tokens.
package auth

import (
	"database/sql"
	"log/slog"
	"sync"
	"time"
)

// Secrets are JWT_SECRET_KEY and PEPPER from the runtime .env.
type Secrets struct {
	JWTSecret string
	Pepper    string
}

// User is a row of users.
type User struct {
	ID              int64
	Username        string
	Role            string
	PasswordHash    string
	ValidAfterMilli int64
}

// IsAdmin is User.is_admin.
func (u *User) IsAdmin() bool { return u.Role == RoleAdmin }

// Roles of access.py.
const (
	RoleAdmin      = "admin"
	RoleEngineer   = "engineer"
	RoleOperator   = "operator"
	RoleViewer     = "viewer"
	RoleLegacyUser = "user"
)

// Roles lists every role, in access.py order.
var Roles = []string{RoleAdmin, RoleEngineer, RoleOperator, RoleViewer}

// RotationListener receives the jti of a renewed token and the token that replaced it.
type RotationListener func(oldJTI, newToken string)

// Store reads and writes accounts and sessions in restapi.db. Use it by pointer; the zero value
// of every field but DB and Secrets is usable.
type Store struct {
	DB      *sql.DB
	Secrets Secrets
	// Logger receives the security log lines of restapi.py and sessions.py; nil means slog.Default.
	Logger *slog.Logger
	// Clock replaces time.Now, for tests.
	Clock func() time.Time

	bootstrap     sync.Mutex
	throttleLocks [throttleLockCount]sync.Mutex
	listenersMu   sync.Mutex
	listeners     []RotationListener
}

func (s *Store) logger() *slog.Logger {
	if s.Logger != nil {
		return s.Logger
	}
	return slog.Default()
}

func (s *Store) now() time.Time {
	if s.Clock != nil {
		return s.Clock()
	}
	return time.Now()
}

// NowSeconds is time.time(): seconds since the epoch as a float.
func (s *Store) NowSeconds() float64 { return float64(s.now().UnixNano()) / 1e9 }

// NowMilli is sessions.now_ms.
func (s *Store) NowMilli() int64 { return int64(s.NowSeconds() * 1000) }
