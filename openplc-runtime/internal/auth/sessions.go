// SPDX-License-Identifier: GPL-3.0-only
// Copyright (c) 2026 Autonomy®

package auth

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/base64"
	"errors"
	"fmt"
	"hash/crc32"
	"math"
	"sync"
	"time"
)

// Constants of sessions.py.
const (
	RotationGrace      = 10 * time.Second
	ThrottleFirstDelay = 5.0
	ThrottleMaxDelay   = 300.0
	ThrottleForget     = 3600.0
	UnknownAddressKey  = "addr:unknown"
	IdleSessionPurge   = 86400.0
	throttleLockCount  = 64
)

// TokenRefusal is sessions.TokenRefusal: why a token is refused, and whether to log it.
type TokenRefusal struct {
	Reason string
	Log    bool
}

func lifetimeSeconds() float64 { return TokenLifetime.Seconds() }

// StartSession is sessions.start_session; it returns the session id for the sid claim.
func (s *Store) StartSession(ctx context.Context, userID int64) (string, error) {
	raw := make([]byte, 24)
	if _, err := rand.Read(raw); err != nil {
		return "", err
	}
	sid := base64.RawURLEncoding.EncodeToString(raw)
	now := s.NowSeconds()
	_, err := s.DB.ExecContext(ctx,
		`INSERT INTO auth_sessions (sid, user_id, created_at, expires_at) VALUES (?, ?, ?, ?)`,
		sid, userID, now, now+lifetimeSeconds())
	return sid, err
}

// CheckToken is sessions.check_token; nil when the token is in force. validAfter is the account cut-off.
func (s *Store) CheckToken(ctx context.Context, c *Claims, validAfter int64) (*TokenRefusal, error) {
	if !c.HasSession() {
		return &TokenRefusal{"token without a session", false}, nil
	}
	var revokedAt float64
	var reason string
	err := s.DB.QueryRowContext(ctx, `SELECT revoked_at, reason FROM revoked_tokens WHERE jti = ?`, c.JTI).
		Scan(&revokedAt, &reason)
	if err == nil {
		if reason == "rotated" && s.NowSeconds()-revokedAt > RotationGrace.Seconds() {
			if err := s.EndSession(ctx, c.SID, "a renewed token was used again"); err != nil {
				return nil, err
			}
		}
		return &TokenRefusal{"token " + reason, reason == "rotated"}, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return nil, err
	}
	var sessionRevoked sql.NullFloat64
	err = s.DB.QueryRowContext(ctx, `SELECT revoked_at FROM auth_sessions WHERE sid = ?`, c.SID).Scan(&sessionRevoked)
	if errors.Is(err, sql.ErrNoRows) || (err == nil && sessionRevoked.Valid) {
		return &TokenRefusal{"session ended", false}, nil
	}
	if err != nil {
		return nil, err
	}
	if !c.issuedInt || (validAfter > 0 && c.IssuedM <= validAfter) {
		return &TokenRefusal{"account sessions ended", false}, nil
	}
	return nil, nil
}

// Rotate is sessions.rotate: it revokes the token as rotated and returns its successor's session;
// ok is false when the token was already rotated.
func (s *Store) Rotate(ctx context.Context, c *Claims) (sid string, issuedMilli int64, ok bool, err error) {
	now := s.NowSeconds()
	tx, err := s.DB.BeginTx(ctx, nil)
	if err != nil {
		return "", 0, false, err
	}
	defer func() { _ = tx.Rollback() }()
	result, err := tx.ExecContext(ctx,
		`INSERT OR IGNORE INTO revoked_tokens (jti, sid, revoked_at, expires_at, reason) VALUES (?, ?, ?, ?, 'rotated')`,
		c.JTI, c.SID, now, expiry(c, now))
	if err != nil {
		return "", 0, false, err
	}
	if n, err := result.RowsAffected(); err != nil || n == 0 {
		return "", 0, false, err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE auth_sessions SET expires_at = ? WHERE sid = ?`, now+lifetimeSeconds(), c.SID); err != nil {
		return "", 0, false, err
	}
	if err := tx.Commit(); err != nil {
		return "", 0, false, err
	}
	return c.SID, s.NowMilli(), true, nil
}

// OnRotation is sessions.on_rotation: listener(oldJTI, newToken) runs after each renewal.
func (s *Store) OnRotation(listener RotationListener) {
	s.listenersMu.Lock()
	defer s.listenersMu.Unlock()
	s.listeners = append(s.listeners, listener)
}

// NotifyRotated is sessions.notify_rotated.
func (s *Store) NotifyRotated(oldJTI, newToken string) {
	s.listenersMu.Lock()
	listeners := append([]RotationListener(nil), s.listeners...)
	s.listenersMu.Unlock()
	for _, listener := range listeners {
		listener(oldJTI, newToken)
	}
}

// SignOut is sessions.sign_out: it revokes the token and ends its session.
func (s *Store) SignOut(ctx context.Context, c *Claims) error {
	now := s.NowSeconds()
	if _, err := s.DB.ExecContext(ctx,
		`INSERT OR REPLACE INTO revoked_tokens (jti, sid, revoked_at, expires_at, reason) VALUES (?, ?, ?, ?, 'signed-out')`,
		c.JTI, c.SID, now, expiry(c, now)); err != nil {
		return err
	}
	return s.EndSession(ctx, c.SID, "signed out")
}

// EndSession is sessions.end_session.
func (s *Store) EndSession(ctx context.Context, sid, reason string) error {
	var userID int64
	var revokedAt sql.NullFloat64
	err := s.DB.QueryRowContext(ctx, `SELECT user_id, revoked_at FROM auth_sessions WHERE sid = ?`, sid).Scan(&userID, &revokedAt)
	if errors.Is(err, sql.ErrNoRows) || (err == nil && revokedAt.Valid) {
		return nil
	}
	if err != nil {
		return err
	}
	if _, err := s.DB.ExecContext(ctx, `UPDATE auth_sessions SET revoked_at = ?, revoked_reason = ? WHERE sid = ?`,
		s.NowSeconds(), reason, sid); err != nil {
		return err
	}
	s.logger().Warn(fmt.Sprintf("Session of account %d ended: %s", userID, reason))
	return nil
}

// EndAccountSessions is sessions.end_account_sessions; it returns the cut-off to store on the account.
func (s *Store) EndAccountSessions(ctx context.Context, userID int64, reason string) (int64, error) {
	cutoff := s.NowMilli()
	if _, err := s.DB.ExecContext(ctx,
		`UPDATE auth_sessions SET revoked_at = ?, revoked_reason = ? WHERE user_id = ? AND revoked_at IS NULL`,
		s.NowSeconds(), reason, userID); err != nil {
		return 0, err
	}
	s.logger().Warn(fmt.Sprintf("Every session of account %d ended: %s", userID, reason))
	return cutoff, nil
}

// Purge is sessions.purge at the time at (seconds since the epoch).
func (s *Store) Purge(ctx context.Context, at float64) error {
	tx, err := s.DB.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	for _, stmt := range []struct {
		sql  string
		args []any
	}{
		{`DELETE FROM revoked_tokens WHERE expires_at < ?`, []any{at}},
		{`DELETE FROM auth_sessions WHERE (revoked_at IS NOT NULL AND expires_at < ?) OR expires_at < ?`, []any{at, at - IdleSessionPurge}},
		{`DELETE FROM login_throttle WHERE last_failure_at < ?`, []any{at - ThrottleForget}},
	} {
		if _, err := tx.ExecContext(ctx, stmt.sql, stmt.args...); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// expiry is sessions._expiry.
func expiry(c *Claims, now float64) float64 {
	if c.hasExp {
		return c.exp
	}
	return now + lifetimeSeconds()
}

// ThrottleLock is sessions.throttle_lock: the lock serializing password checks on key.
func (s *Store) ThrottleLock(key string) *sync.Mutex {
	return &s.throttleLocks[crc32.ChecksumIEEE([]byte(key))%throttleLockCount]
}

// ThrottleKey is sessions.throttle_key.
func ThrottleKey(address string) string {
	if address == "" {
		return UnknownAddressKey
	}
	return "addr:" + address
}

// ThrottleWait is sessions.throttle_wait: whole seconds before the next attempt on key, 0 when it may go ahead.
func (s *Store) ThrottleWait(ctx context.Context, key string, at float64) (int, error) {
	var next float64
	err := s.DB.QueryRowContext(ctx, `SELECT next_allowed_at FROM login_throttle WHERE "key" = ?`, key).Scan(&next)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, nil
	}
	if err != nil || next <= at {
		return 0, err
	}
	return int(math.Ceil(next - at)), nil
}

// RecordFailure is sessions.record_failure.
func (s *Store) RecordFailure(ctx context.Context, key string, at float64) error {
	var failures int64
	var last float64
	err := s.DB.QueryRowContext(ctx, `SELECT failures, last_failure_at FROM login_throttle WHERE "key" = ?`, key).Scan(&failures, &last)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		failures = 0
	case err != nil:
		return err
	case at-last > ThrottleForget:
		failures = 0
	}
	failures++
	_, err = s.DB.ExecContext(ctx,
		`INSERT OR REPLACE INTO login_throttle ("key", failures, last_failure_at, next_allowed_at) VALUES (?, ?, ?, ?)`,
		key, failures, at, at+ThrottleDelay(failures))
	return err
}

// ThrottleDelay is sessions.throttle_delay.
func ThrottleDelay(failures int64) float64 {
	if failures <= 0 {
		return 0
	}
	return math.Min(ThrottleFirstDelay*math.Pow(2, float64(min(failures-1, 16))), ThrottleMaxDelay)
}
