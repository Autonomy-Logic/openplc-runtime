// SPDX-License-Identifier: GPL-3.0-only
// Copyright (c) 2026 Autonomy®

package auth

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
)

// The DDL SQLAlchemy's create_all emits for the models of restapi.py and sessions.py.
const usersTable = `CREATE TABLE users (
	id INTEGER NOT NULL PRIMARY KEY AUTOINCREMENT,
	username TEXT NOT NULL,
	password_hash TEXT NOT NULL,
	role TEXT DEFAULT 'admin' NOT NULL,
	sessions_valid_after_ms INTEGER DEFAULT '0' NOT NULL,
	UNIQUE (username)
)`

var otherTables = []string{
	`CREATE TABLE IF NOT EXISTS bootstrap_marker (
	id INTEGER NOT NULL,
	PRIMARY KEY (id)
)`,
	`CREATE TABLE IF NOT EXISTS auth_sessions (
	sid TEXT NOT NULL,
	user_id INTEGER NOT NULL,
	created_at FLOAT NOT NULL,
	expires_at FLOAT NOT NULL,
	revoked_at FLOAT,
	revoked_reason TEXT,
	PRIMARY KEY (sid)
)`,
	`CREATE INDEX IF NOT EXISTS ix_auth_sessions_user_id ON auth_sessions (user_id)`,
	`CREATE TABLE IF NOT EXISTS revoked_tokens (
	jti TEXT NOT NULL,
	sid TEXT NOT NULL,
	revoked_at FLOAT NOT NULL,
	expires_at FLOAT NOT NULL,
	reason TEXT NOT NULL,
	PRIMARY KEY (jti)
)`,
	`CREATE TABLE IF NOT EXISTS login_throttle (
	"key" TEXT NOT NULL,
	failures INTEGER NOT NULL,
	last_failure_at FLOAT NOT NULL,
	next_allowed_at FLOAT NOT NULL,
	PRIMARY KEY ("key")
)`,
}

// CreateAll is db.create_all: it creates the tables that are missing and leaves the others alone.
func (s *Store) CreateAll(ctx context.Context) error {
	if _, err := s.DB.ExecContext(ctx, strings.Replace(usersTable, "CREATE TABLE", "CREATE TABLE IF NOT EXISTS", 1)); err != nil {
		return err
	}
	for _, ddl := range otherTables {
		if _, err := s.DB.ExecContext(ctx, ddl); err != nil {
			return err
		}
	}
	return nil
}

// Boot is the database part of app.run_https: create_all, apply_user_schema_migrations and
// repair_missing_admin, stopping at the first error (which the Python server ignores).
func (s *Store) Boot(ctx context.Context) error {
	if err := s.CreateAll(ctx); err != nil {
		return err
	}
	if err := s.ApplyUserSchemaMigrations(ctx); err != nil {
		return err
	}
	_, err := s.RepairMissingAdmin(ctx)
	return err
}

// EnsureSchema is Boot, kept for existing callers.
func (s *Store) EnsureSchema(ctx context.Context) error { return s.Boot(ctx) }

func (s *Store) tableSQL(ctx context.Context, q interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}) (string, bool, error) {
	var ddl sql.NullString
	err := q.QueryRowContext(ctx, `SELECT sql FROM sqlite_master WHERE type = 'table' AND name = 'users'`).Scan(&ddl)
	if errors.Is(err, sql.ErrNoRows) {
		return "", false, nil
	}
	return ddl.String, err == nil, err
}

func (s *Store) userColumnNames(ctx context.Context) (map[string]bool, error) {
	rows, err := s.DB.QueryContext(ctx, `SELECT name FROM pragma_table_info('users')`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	names := map[string]bool{}
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			return nil, err
		}
		names[name] = true
	}
	return names, rows.Err()
}

// ApplyUserSchemaMigrations is restapi.apply_user_schema_migrations: the role and cut-off
// columns added in place, legacy roles moved to engineer, and ids made never reused.
func (s *Store) ApplyUserSchemaMigrations(ctx context.Context) error {
	if _, exists, err := s.tableSQL(ctx, s.DB); err != nil || !exists {
		return err
	}
	columns, err := s.userColumnNames(ctx)
	if err != nil {
		return err
	}
	tx, err := s.DB.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if !columns["role"] {
		if _, err := tx.ExecContext(ctx, `ALTER TABLE users ADD COLUMN role TEXT NOT NULL DEFAULT '`+RoleAdmin+`'`); err != nil {
			return err
		}
	}
	if !columns["sessions_valid_after_ms"] {
		if _, err := tx.ExecContext(ctx, `ALTER TABLE users ADD COLUMN sessions_valid_after_ms INTEGER NOT NULL DEFAULT 0`); err != nil {
			return err
		}
	}
	result, err := tx.ExecContext(ctx, `UPDATE users SET role = ? WHERE role IS NULL OR role = '' OR role = ?`,
		RoleEngineer, RoleLegacyUser)
	if err != nil {
		return err
	}
	migrated, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	if migrated > 0 {
		s.logger().Warn(fmt.Sprintf("Migrated %d account(s) from the role 'user' to 'engineer'", migrated))
	}
	return s.neverReuseUserIDs(ctx)
}

// neverReuseUserIDs is restapi._never_reuse_user_ids.
func (s *Store) neverReuseUserIDs(ctx context.Context) error {
	tx, err := s.DB.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	ddl, exists, err := s.tableSQL(ctx, tx)
	if err != nil || !exists || ddl == "" || strings.Contains(strings.ToUpper(ddl), "AUTOINCREMENT") {
		return err
	}
	for _, stmt := range []string{
		`ALTER TABLE users RENAME TO users_before_autoincrement`,
		usersTable,
		`INSERT INTO users (id, username, password_hash, role, sessions_valid_after_ms) ` +
			`SELECT id, username, password_hash, role, sessions_valid_after_ms FROM users_before_autoincrement`,
		`DROP TABLE users_before_autoincrement`,
	} {
		if _, err := tx.ExecContext(ctx, stmt); err != nil {
			return err
		}
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	s.logger().Warn("Rebuilt the accounts table so account ids are never reused")
	return nil
}

// RepairMissingAdmin is restapi.repair_missing_admin: the only account of a device with no
// admin is promoted; with several, none is, and it is logged. True when one was promoted.
func (s *Store) RepairMissingAdmin(ctx context.Context) (bool, error) {
	admins, err := s.AdminCount(ctx)
	if err != nil || admins > 0 {
		return false, err
	}
	users, err := s.queryUsers(ctx, `SELECT `+userColumns+` FROM users ORDER BY id`)
	if err != nil || len(users) == 0 {
		return false, err
	}
	if len(users) > 1 {
		names := make([]string, len(users))
		for i, u := range users {
			names[i] = u.Username
		}
		s.logger().Error(fmt.Sprintf("No administrator account exists and there are %d accounts (%s). "+
			"The runtime will not choose one. Admin-only operations stay "+
			"unavailable until an administrator is restored directly in the "+
			"user database.", len(users), strings.Join(names, ", ")))
		return false, nil
	}
	user := users[0]
	if _, err := s.DB.ExecContext(ctx, `UPDATE users SET role = ? WHERE id = ?`, RoleAdmin, user.ID); err != nil {
		s.logger().Error(fmt.Sprintf("Could not promote '%s' to administrator: %s", user.Username, err))
		return false, nil
	}
	s.logger().Warn(fmt.Sprintf("Account '%s' was the only account on this device and held no "+
		"administrator role, which leaves admin-only operations permanently "+
		"unreachable. Promoted it to administrator.", user.Username))
	return true, nil
}
