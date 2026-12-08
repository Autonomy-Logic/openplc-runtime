// SPDX-License-Identifier: GPL-3.0-only
// Copyright (c) 2026 Autonomy®

// Package hmi is webserver/hmi_proxy.py and webserver/hmi_upload.py: the sealed browser client at
// /hmi/, the Socket.IO namespace /api/hmi that relays viewers to the HMI host in plc_main over its
// Unix socket, and the hmi/ folder checks of a program upload.
package hmi

import (
	"fmt"
	"log/slog"
	"net/http"
	"sync"

	"github.com/Autonomy-Logic/openplc-runtime/openplc-runtime/internal/auth"
	"github.com/Autonomy-Logic/openplc-runtime/openplc-runtime/internal/socketio"
)

// Namespace is the Socket.IO namespace of the viewers.
const Namespace = "/api/hmi"

// Deps are what Register needs.
type Deps struct {
	SocketIO *socketio.Server
	Tokens   Tokens
	// Dir is build/hmi (DirFromEnv); SocketPath the host socket (SocketPathFromEnv).
	Dir        string
	SocketPath string
	Logger     *slog.Logger
	// Timing overrides the intervals of hmi_proxy.py, for tests.
	Timing Timing
}

// sockets maps the sids of /api/hmi to their sockets, for the proxy's emits and disconnects.
type sockets struct {
	mu   sync.Mutex
	byID map[string]*socketio.Socket
}

func (s *sockets) get(sid string) *socketio.Socket {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.byID[sid]
}

func (s *sockets) put(sock *socketio.Socket) {
	s.mu.Lock()
	s.byID[sock.ID] = sock
	s.mu.Unlock()
}

func (s *sockets) drop(sid string) {
	s.mu.Lock()
	delete(s.byID, sid)
	s.mu.Unlock()
}

// Register is the hmi blueprint and init_hmi_proxy: the /hmi routes on mux, the /api/hmi
// namespace on deps.SocketIO, token renewals followed, and the proxy started. Call Shutdown on
// the returned proxy to stop it.
func Register(mux *http.ServeMux, deps Deps) *Proxy {
	if deps.Logger == nil {
		deps.Logger = slog.Default()
	}
	files := &assets{dir: deps.Dir, tokens: deps.Tokens, logger: deps.Logger}
	mux.HandleFunc("GET /hmi", files.redirect)
	mux.HandleFunc("GET /hmi/{$}", files.index)
	mux.HandleFunc("GET /hmi/{name}", files.asset)

	open := &sockets{byID: map[string]*socketio.Socket{}}
	emit := func(event string, data any, sid string, callback func()) {
		sock := open.get(sid)
		if sock == nil {
			return
		}
		if callback == nil {
			_ = sock.Emit(event, data)
			return
		}
		_ = sock.EmitWithCallback(event, func([]any) { callback() }, data)
	}
	disconnect := func(sid string) {
		if sock := open.get(sid); sock != nil {
			sock.Disconnect()
		}
	}
	proxy := NewProxy(deps.Dir, deps.SocketPath, deps.Tokens, deps.Logger, deps.Timing, emit, disconnect)
	deps.Tokens.OnRotation(proxy.FollowRotation)

	deps.SocketIO.Handle(Namespace, &socketio.Namespace{
		Connect: func(s *socketio.Socket, authData any) error {
			m, _ := authData.(map[string]any)
			token, isString := m["token"].(string)
			if !isString || token == "" {
				deps.Logger.Warn("HMI viewer refused: no token")
				return socketio.Refuse("unauthorized")
			}
			refusal, user := accessRefusal(deps.Tokens, "Bearer "+token)
			if refusal != "" {
				deps.Logger.Warn(fmt.Sprintf("HMI viewer refused: %s", refusal))
				return socketio.Refuse("unauthorized")
			}
			open.put(s)
			proxy.AddViewer(s.ID, user.Username, user.Role, token)
			return nil
		},
		Disconnect: func(s *socketio.Socket, _ string) {
			proxy.RemoveViewer(s.ID)
			open.drop(s.ID)
		},
		Events: map[string]socketio.EventHandler{
			"in": func(s *socketio.Socket, args []any) bool {
				if len(args) != 1 {
					return false
				}
				proxy.HandleInput(s.ID, args[0])
				return true
			},
		},
	})
	proxy.Start()
	deps.Logger.Info("HMI endpoint initialized at /hmi/ and " + Namespace)
	return proxy
}

var _ Tokens = (*auth.Store)(nil)
