// SPDX-License-Identifier: GPL-3.0-only
// Copyright (c) 2026 Autonomy®

package discovery

import (
	"context"
	"database/sql"
	"fmt"
	"io"
	"log/slog"
	"path/filepath"
	"sync"
	"testing"

	_ "modernc.org/sqlite"

	"github.com/Autonomy-Logic/openplc-runtime/openplc-runtime/internal/auth"
)

func discardLogger() *slog.Logger { return slog.New(slog.NewTextHandler(io.Discard, nil)) }

// recordingHandler keeps the messages logged at warning level or above.
type recordingHandler struct {
	mu       sync.Mutex
	warnings []string
}

func (h *recordingHandler) Enabled(context.Context, slog.Level) bool { return true }
func (h *recordingHandler) Handle(_ context.Context, record slog.Record) error {
	if record.Level >= slog.LevelWarn {
		h.mu.Lock()
		h.warnings = append(h.warnings, record.Message)
		h.mu.Unlock()
	}
	return nil
}
func (h *recordingHandler) WithAttrs([]slog.Attr) slog.Handler { return h }
func (h *recordingHandler) WithGroup(string) slog.Handler      { return h }

type accounts struct {
	store  *auth.Store
	tokens map[string]string
}

// newAccounts creates one account per role and signs each in.
func newAccounts(t *testing.T, roles ...string) *accounts {
	t.Helper()
	a, err := newAccountsIn(t.TempDir(), roles...)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = a.store.DB.Close() })
	return a
}

func newAccountsIn(dir string, roles ...string) (*accounts, error) {
	secrets, err := auth.LoadOrCreateSecrets(filepath.Join(dir, ".env"), filepath.Join(dir, "restapi.db"))
	if err != nil {
		return nil, err
	}
	db, err := sql.Open("sqlite", "file:"+filepath.Join(dir, "restapi.db"))
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	store := &auth.Store{DB: db, Secrets: secrets, Logger: discardLogger()}
	ctx := context.Background()
	if err := store.EnsureSchema(ctx); err != nil {
		return nil, err
	}
	a := &accounts{store: store, tokens: map[string]string{}}
	for _, role := range roles {
		if _, err := store.CreateUser(ctx, role, role+"-pass", role); err != nil {
			return nil, err
		}
		token, user, err := store.Login(ctx, role, role+"-pass")
		if err != nil {
			return nil, err
		}
		if user == nil {
			return nil, fmt.Errorf("sign-in of %s failed", role)
		}
		a.tokens[role] = token
	}
	return a, nil
}
