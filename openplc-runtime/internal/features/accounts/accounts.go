// SPDX-License-Identifier: GPL-3.0-only
// Copyright (c) 2026 Autonomy®

// Package accounts serves the account and version routes of webserver/restapi.py: version,
// capabilities, create-user, login, renew, logout, whoami, get-user-info, get-users-info,
// update-user and delete-user.
package accounts

import (
	"log/slog"
	"net/http"

	"github.com/Autonomy-Logic/openplc-runtime/openplc-runtime/internal/auth"
	"github.com/Autonomy-Logic/openplc-runtime/openplc-runtime/internal/httpx"
)

// Deps are what the routes need.
type Deps struct {
	Store  *auth.Store
	Logger *slog.Logger
	// Version is RUNTIME_VERSION, from ResolveVersion.
	Version string
}

// Register adds the routes to mux under /api.
func Register(mux *http.ServeMux, deps Deps) {
	logger := deps.Logger
	if logger == nil {
		logger = slog.Default()
	}
	svc := &Service{Store: deps.Store, Logger: logger}
	store := deps.Store
	handle := func(pattern string, handler http.HandlerFunc) {
		mux.Handle(pattern, WithVersionHeader(deps.Version, handler))
	}
	allow := func(key string, handler http.HandlerFunc) http.HandlerFunc {
		return httpx.Allow(store, logger, key, handler)
	}

	handle("GET /api/version", func(w http.ResponseWriter, _ *http.Request) {
		httpx.JSON(w, http.StatusOK, map[string]string{"version": deps.Version})
	})
	handle("GET /api/capabilities", func(w http.ResponseWriter, _ *http.Request) {
		httpx.JSON(w, http.StatusOK, map[string]any{
			"runtimeVersion": deps.Version, "minEditorVersion": MinEditorVersion,
			"projectSnapshot": true, "hmi": true,
		})
	})
	handle("POST /api/create-user", func(w http.ResponseWriter, r *http.Request) {
		svc.CreateUser(r.Context(), r.Header.Get("Authorization"), ReadBody(w, r)).write(w)
	})
	handle("GET /api/get-user-info/{user_id}", withUserID(func(w http.ResponseWriter, r *http.Request, id int64) {
		allow("get-user-info", func(w http.ResponseWriter, r *http.Request) {
			svc.GetUser(r.Context(), id).write(w)
		})(w, r)
	}))
	handle("GET /api/get-users-info", func(w http.ResponseWriter, r *http.Request) {
		svc.ListUsers(r.Context(), r.Header.Get("Authorization")).write(w)
	})
	handle("GET /api/whoami", allow("whoami", func(w http.ResponseWriter, r *http.Request) {
		svc.Whoami(httpx.AccountOf(r).User).write(w)
	}))
	handle("PUT /api/update-user/{user_id}", withUserID(func(w http.ResponseWriter, r *http.Request, id int64) {
		allow("update-user", func(w http.ResponseWriter, r *http.Request) {
			svc.UpdateUser(r.Context(), UpdateInput{
				Caller: httpx.AccountOf(r).User, TargetID: id, Body: ReadBody(w, r), RemoteAddr: remoteAddr(r),
			}).write(w)
		})(w, r)
	}))
	handle("DELETE /api/delete-user/{user_id}", withUserID(func(w http.ResponseWriter, r *http.Request, id int64) {
		allow("delete-user", func(w http.ResponseWriter, r *http.Request) {
			svc.DeleteUser(r.Context(), httpx.AccountOf(r).User, id).write(w)
		})(w, r)
	}))
	handle("POST /api/login", func(w http.ResponseWriter, r *http.Request) {
		svc.Login(r.Context(), ReadBody(w, r), remoteAddr(r)).write(w)
	})
	handle("POST /api/renew", allow("renew", func(w http.ResponseWriter, r *http.Request) {
		account := httpx.AccountOf(r)
		svc.Renew(r.Context(), account.User, account.Token).write(w)
	}))
	handle("POST /api/logout", allow("logout", func(w http.ResponseWriter, r *http.Request) {
		svc.Logout(r.Context(), httpx.AccountOf(r).Token).write(w)
	}))
}

// withUserID answers 404 when the user_id segment is not what Werkzeug's int converter matches.
func withUserID(next func(http.ResponseWriter, *http.Request, int64)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		id, ok := userIDParam(r)
		if !ok {
			notFound().write(w)
			return
		}
		next(w, r, id)
	}
}
