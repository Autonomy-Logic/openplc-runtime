// SPDX-License-Identifier: GPL-3.0-only
// Copyright (c) 2026 Autonomy®

package auth

import (
	"context"
	"database/sql"
	"errors"
	"strings"
)

const userColumns = `id, username, COALESCE(role, ''), password_hash, COALESCE(sessions_valid_after_ms, 0)`

func scanUser(row interface{ Scan(...any) error }) (*User, error) {
	var u User
	err := row.Scan(&u.ID, &u.Username, &u.Role, &u.PasswordHash, &u.ValidAfterMilli)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &u, nil
}

// UserByID is db.session.get(User, id); nil when there is none.
func (s *Store) UserByID(ctx context.Context, id int64) (*User, error) {
	return scanUser(s.DB.QueryRowContext(ctx, `SELECT `+userColumns+` FROM users WHERE id = ?`, id))
}

// UserBySubject is restapi.user_lookup_callback: the account a token's sub claim names.
func (s *Store) UserBySubject(ctx context.Context, sub string) (*User, error) {
	return scanUser(s.DB.QueryRowContext(ctx, `SELECT `+userColumns+` FROM users WHERE id = ?`, sub))
}

// UserByUsername is User.query.filter_by(username=...).first().
func (s *Store) UserByUsername(ctx context.Context, username string) (*User, error) {
	return scanUser(s.DB.QueryRowContext(ctx, `SELECT `+userColumns+` FROM users WHERE username = ?`, username))
}

// ListUsers is User.query.all().
func (s *Store) ListUsers(ctx context.Context) ([]User, error) {
	return s.queryUsers(ctx, `SELECT `+userColumns+` FROM users`)
}

func (s *Store) queryUsers(ctx context.Context, query string) ([]User, error) {
	rows, err := s.DB.QueryContext(ctx, query)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var users []User
	for rows.Next() {
		u, err := scanUser(rows)
		if err != nil {
			return nil, err
		}
		users = append(users, *u)
	}
	return users, rows.Err()
}

// AnyUser is User.query.first() is not None.
func (s *Store) AnyUser(ctx context.Context) (bool, error) {
	var one int
	err := s.DB.QueryRowContext(ctx, `SELECT 1 FROM users LIMIT 1`).Scan(&one)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	return err == nil, err
}

// CountUsers counts every account.
func (s *Store) CountUsers(ctx context.Context) (int, error) {
	var n int
	err := s.DB.QueryRowContext(ctx, `SELECT COUNT(*) FROM users`).Scan(&n)
	return n, err
}

// AdminCount is restapi.admin_count.
func (s *Store) AdminCount(ctx context.Context) (int, error) {
	var n int
	err := s.DB.QueryRowContext(ctx, `SELECT COUNT(*) FROM users WHERE role = ?`, RoleAdmin).Scan(&n)
	return n, err
}

// CreateUser inserts an account with the password hashed as User.set_password does.
func (s *Store) CreateUser(ctx context.Context, username, password, role string) (int64, error) {
	hash, err := HashPassword(password, s.Secrets.Pepper)
	if err != nil {
		return 0, err
	}
	result, err := s.DB.ExecContext(ctx,
		`INSERT INTO users (username, password_hash, role, sessions_valid_after_ms) VALUES (?, ?, ?, 0)`,
		username, hash, role)
	if err != nil {
		return 0, err
	}
	return result.LastInsertId()
}

// LockBootstrap takes restapi._bootstrap_lock; call the returned function to release it.
func (s *Store) LockBootstrap() func() {
	s.bootstrap.Lock()
	return s.bootstrap.Unlock
}

// BootstrapOpen reports whether no account and no BootstrapMarker exist.
func (s *Store) BootstrapOpen(ctx context.Context) (bool, error) {
	var n int
	err := s.DB.QueryRowContext(ctx,
		`SELECT (SELECT COUNT(*) FROM (SELECT 1 FROM users LIMIT 1)) + (SELECT COUNT(*) FROM (SELECT 1 FROM bootstrap_marker LIMIT 1))`).Scan(&n)
	return n == 0, err
}

// CreateFirstAdmin writes the first admin and the BootstrapMarker in one transaction; ok is
// false when the marker already exists, as the IntegrityError of _bootstrap_first_admin.
func (s *Store) CreateFirstAdmin(ctx context.Context, username, password string) (id int64, ok bool, err error) {
	hash, err := HashPassword(password, s.Secrets.Pepper)
	if err != nil {
		return 0, false, err
	}
	tx, err := s.DB.BeginTx(ctx, nil)
	if err != nil {
		return 0, false, err
	}
	defer func() { _ = tx.Rollback() }()
	result, err := tx.ExecContext(ctx,
		`INSERT INTO users (username, password_hash, role, sessions_valid_after_ms) VALUES (?, ?, ?, 0)`,
		username, hash, RoleAdmin)
	if err != nil {
		if isConstraint(err) {
			return 0, false, nil
		}
		return 0, false, err
	}
	if id, err = result.LastInsertId(); err != nil {
		return 0, false, err
	}
	marker, err := tx.ExecContext(ctx, `INSERT OR IGNORE INTO bootstrap_marker (id) VALUES (1)`)
	if err != nil {
		return 0, false, err
	}
	if n, err := marker.RowsAffected(); err != nil || n == 0 {
		return 0, false, err
	}
	return id, true, tx.Commit()
}

func isConstraint(err error) bool {
	return err != nil && strings.Contains(err.Error(), "constraint failed")
}

// UserChanges are the columns update-user writes; nil fields stay as they are.
type UserChanges struct {
	Username *string
	Role     *string
	Password *string
}

// UpdateUser writes changes to the account id, hashing a new password.
func (s *Store) UpdateUser(ctx context.Context, id int64, changes UserChanges) error {
	sets, args := []string{}, []any{}
	if changes.Role != nil {
		sets, args = append(sets, "role = ?"), append(args, *changes.Role)
	}
	if changes.Username != nil {
		sets, args = append(sets, "username = ?"), append(args, *changes.Username)
	}
	if changes.Password != nil {
		hash, err := HashPassword(*changes.Password, s.Secrets.Pepper)
		if err != nil {
			return err
		}
		sets, args = append(sets, "password_hash = ?"), append(args, hash)
	}
	if len(sets) == 0 {
		return nil
	}
	_, err := s.DB.ExecContext(ctx, `UPDATE users SET `+strings.Join(sets, ", ")+` WHERE id = ?`, append(args, id)...)
	return err
}

// SetSessionsValidAfter stores the account cut-off end_account_sessions returned.
func (s *Store) SetSessionsValidAfter(ctx context.Context, id, cutoff int64) error {
	_, err := s.DB.ExecContext(ctx, `UPDATE users SET sessions_valid_after_ms = ? WHERE id = ?`, cutoff, id)
	return err
}

// DeleteUser removes the account id.
func (s *Store) DeleteUser(ctx context.Context, id int64) error {
	_, err := s.DB.ExecContext(ctx, `DELETE FROM users WHERE id = ?`, id)
	return err
}

// Authenticate is the credential check of the login route: nil when the username or the
// password is wrong.
func (s *Store) Authenticate(ctx context.Context, username, password string) (*User, error) {
	u, err := s.UserByUsername(ctx, username)
	if err != nil || u == nil {
		return nil, err
	}
	if !CheckPassword(u.PasswordHash, password, s.Secrets.Pepper) {
		return nil, nil
	}
	return u, nil
}

// Login checks the credentials, purges, starts a session and issues its token, without the
// throttling of the login route; nil user means wrong credentials.
func (s *Store) Login(ctx context.Context, username, password string) (string, *User, error) {
	issued := s.NowMilli()
	u, err := s.Authenticate(ctx, username, password)
	if err != nil || u == nil {
		return "", nil, err
	}
	if err := s.Purge(ctx, s.NowSeconds()); err != nil {
		return "", nil, err
	}
	sid, err := s.StartSession(ctx, u.ID)
	if err != nil {
		return "", nil, err
	}
	token, err := s.IssueToken(u.ID, sid, issued)
	return token, u, err
}
