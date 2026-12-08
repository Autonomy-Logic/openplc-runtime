// SPDX-License-Identifier: GPL-3.0-only
// Copyright (c) 2026 Autonomy®

// Package httpx holds what every route shares: JSON replies, the signed-in account and the role
// policy of webserver/access.py, with the replies flask_jwt_extended gives.
package httpx

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"

	"github.com/Autonomy-Logic/openplc-runtime/openplc-runtime/internal/auth"
)

// Roles of access.py.
const (
	RoleAdmin    = "admin"
	RoleEngineer = "engineer"
	RoleOperator = "operator"
	RoleViewer   = "viewer"
)

// Roles lists every role, in access.py order.
var Roles = []string{RoleAdmin, RoleEngineer, RoleOperator, RoleViewer}

var (
	adminOnly   = []string{RoleAdmin}
	engineering = []string{RoleAdmin, RoleEngineer}
	everyRole   = Roles
)

// Policy is access.POLICY: which roles reach each endpoint key.
var Policy = map[string][]string{
	"whoami": everyRole, "logout": everyRole, "renew": everyRole, "plc-status": everyRole,
	"get-user-info": engineering, "get-users-info": engineering, "update-user": everyRole,
	"rename-account": engineering, "create-user": adminOnly, "delete-user": adminOnly,
	"project-snapshot": adminOnly, "plc-command": engineering, "plc-upload": engineering,
	"discovery": engineering, "debugger": engineering, "hmi": everyRole, "hardware-id": everyRole,
	"runtime-license": engineering,
}

// May is access.may.
func May(role, key string) bool {
	for _, allowed := range Policy[key] {
		if allowed == role {
			return true
		}
	}
	return false
}

// CommandKey is access.command_key for the /api/<command> dispatcher.
func CommandKey(method, command string) string {
	if method == http.MethodGet && (command == "status" || command == "ping") {
		return "plc-status"
	}
	if method == http.MethodPost {
		return "plc-upload"
	}
	return "plc-command"
}

// JSON writes value with status, the way flask.jsonify does (no HTML escaping).
func JSON(w http.ResponseWriter, status int, value any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	encoder := json.NewEncoder(w)
	encoder.SetEscapeHTML(false)
	_ = encoder.Encode(value)
}

// Msg writes {"msg": message}.
func Msg(w http.ResponseWriter, status int, message string) {
	JSON(w, status, map[string]string{"msg": message})
}

// Refuse is access.refuse: a 403 for a role the policy does not let through.
func Refuse(w http.ResponseWriter, logger *slog.Logger, role, what string) {
	if role == "" {
		role = "none"
	}
	logger.Warn("Refused " + what + " for role " + role)
	Msg(w, http.StatusForbidden, "This account's role may not use this endpoint")
}

type ctxKey struct{}

// Account is the signed-in account of the request.
type Account struct {
	User  *auth.User
	Token *auth.Claims
	Raw   string
}

// AccountOf returns the account Authenticate stored, nil when none.
func AccountOf(r *http.Request) *Account {
	account, _ := r.Context().Value(ctxKey{}).(*Account)
	return account
}

// BearerToken reads "Authorization: Bearer <JWT>"; ok is false with the flask_jwt_extended reply to send.
func BearerToken(r *http.Request) (token string, status int, message string, ok bool) {
	token, _, refusal := auth.ParseAuthorization(r.Header.Get("Authorization"))
	if refusal != nil {
		return "", refusal.Status, refusal.Message, false
	}
	return token, 0, "", true
}

// Authenticate is verify_jwt_in_request: it answers like flask_jwt_extended when the token is not in force.
func Authenticate(store *auth.Store, r *http.Request, w http.ResponseWriter) (*Account, bool) {
	token, status, message, ok := BearerToken(r)
	if !ok {
		Msg(w, status, message)
		return nil, false
	}
	user, claims, err := store.Verify(r.Context(), token)
	if err != nil {
		var refusal *auth.Refusal
		if errors.As(err, &refusal) {
			Msg(w, refusal.Status, refusal.Message)
		} else {
			JSON(w, http.StatusInternalServerError, map[string]string{"msg": err.Error()})
		}
		return nil, false
	}
	return &Account{User: user, Token: claims, Raw: token}, true
}

// Allow is access.allow: a signed-in account whose role the policy key lets through.
func Allow(store *auth.Store, logger *slog.Logger, key string, next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		account, ok := Authenticate(store, r, w)
		if !ok {
			return
		}
		if !May(account.User.Role, key) {
			Refuse(w, logger, account.User.Role, key)
			return
		}
		next(w, r.WithContext(context.WithValue(r.Context(), ctxKey{}, account)))
	}
}

// Required is jwt_required() alone, for handlers that check the policy themselves.
func Required(store *auth.Store, next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		account, ok := Authenticate(store, r, w)
		if !ok {
			return
		}
		next(w, r.WithContext(context.WithValue(r.Context(), ctxKey{}, account)))
	}
}

// WithAccount stores an account on the request, for handlers that authenticate optionally.
func WithAccount(r *http.Request, account *Account) *http.Request {
	return r.WithContext(context.WithValue(r.Context(), ctxKey{}, account))
}
