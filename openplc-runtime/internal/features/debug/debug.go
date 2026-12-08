// SPDX-License-Identifier: GPL-3.0-only
// Copyright (c) 2026 Autonomy®

// Package debug is webserver/debug_websocket.py: the Socket.IO namespace /api/debug that forwards
// the editor's debugger commands to plc_main, with the token checked at connect and re-checked on
// every command.
package debug

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/Autonomy-Logic/openplc-runtime/openplc-runtime/internal/auth"
	"github.com/Autonomy-Logic/openplc-runtime/openplc-runtime/internal/httpx"
	"github.com/Autonomy-Logic/openplc-runtime/openplc-runtime/internal/socketio"
)

// Namespace is the Socket.IO namespace of the debugger.
const Namespace = "/api/debug"

// TooLongReply is unixclient.TOO_LONG_REPLY.
const TooLongReply = "COMMAND:ERROR_TOO_LONG"

// commandTimeout is the send_and_receive timeout of a debug command.
const commandTimeout = 2 * time.Second

// Tokens is what the debugger needs from the account store; *auth.Store implements it.
type Tokens interface {
	// Verify is verify_jwt_in_request: signature, expiry, revocation and account.
	Verify(ctx context.Context, token string) (*auth.User, *auth.Claims, error)
	// DecodeToken is decode_token; allowExpired skips the exp check only.
	DecodeToken(token string, allowExpired bool) (*auth.Claims, error)
	// TokenRevoked is restapi.check_if_token_revoked.
	TokenRevoked(ctx context.Context, c *auth.Claims) (bool, error)
	// UserBySubject is restapi.user_lookup_callback; nil when the account is gone.
	UserBySubject(ctx context.Context, sub string) (*auth.User, error)
	// OnRotation is sessions.on_rotation.
	OnRotation(listener auth.RotationListener)
}

// Runtime is the command connection to plc_main (unixclient.SyncUnixClient); *plc.Client implements it.
type Runtime interface {
	IsConnected() bool
	// SendAndReceive returns "" when no reply came and an error when there is no connection.
	SendAndReceive(message string, timeout time.Duration) (string, error)
}

// License answers the licence function codes 0x48, 0x49 and 0x4A (vpp_license_debug); *license.VPP implements it.
type License interface {
	HandleLicenseCommand(commandHex string) (reply string, handled bool)
}

// Deps are what Register needs.
type Deps struct {
	SocketIO *socketio.Server
	Tokens   Tokens
	Runtime  Runtime
	// License may be nil: every command then goes to the runtime.
	License License
	Logger  *slog.Logger
}

// Debug holds the token captured for each open debug socket.
type Debug struct {
	deps Deps

	mu     sync.Mutex
	tokens map[string]string
}

// Register is init_debug_websocket: it installs the /api/debug handlers on deps.SocketIO and
// follows token renewals. The namespace has no HTTP routes; mux is unused.
func Register(_ *http.ServeMux, deps Deps) *Debug {
	if deps.Logger == nil {
		deps.Logger = slog.Default()
	}
	d := &Debug{deps: deps, tokens: map[string]string{}}
	deps.Tokens.OnRotation(d.followRotation)
	deps.SocketIO.Handle(Namespace, &socketio.Namespace{
		Connect:    d.connect,
		Disconnect: d.disconnect,
		Events: map[string]socketio.EventHandler{
			"reauth":        d.reauth,
			"debug_command": d.command,
		},
	})
	deps.Logger.Info("Debug WebSocket endpoint initialized at /api/debug")
	return d
}

type status struct {
	Status string `json:"status"`
}

type failure struct {
	Success bool   `json:"success"`
	Error   string `json:"error"`
}

type success struct {
	Success bool   `json:"success"`
	Data    string `json:"data"`
}

type renewed struct {
	Success bool `json:"success"`
}

// SessionCount reports the sockets holding a token.
func (d *Debug) SessionCount() int {
	d.mu.Lock()
	defer d.mu.Unlock()
	return len(d.tokens)
}

// verify is verify_jwt_in_request on "Authorization: Bearer <token>", plus the debugger role.
func (d *Debug) verify(token string) (allowed bool, err error) {
	parsed, missing, refusal := auth.ParseAuthorization("Bearer " + token)
	if missing {
		return false, fmt.Errorf("Missing Authorization Header")
	}
	if refusal != nil {
		return false, refusal
	}
	user, _, err := d.deps.Tokens.Verify(context.Background(), parsed)
	if err != nil {
		return false, err
	}
	return d.callerMayDebug(user), nil
}

// callerMayDebug is _caller_may_debug.
func (d *Debug) callerMayDebug(user *auth.User) bool {
	role := ""
	if user != nil {
		role = user.Role
	}
	if httpx.May(role, "debugger") {
		return true
	}
	if role == "" {
		role = "none"
	}
	d.deps.Logger.Warn("Debugger refused for role " + role)
	return false
}

func tokenOf(value any) (string, bool) {
	text, isString := value.(string)
	return text, isString
}

// connect is handle_connect: auth.token, else the token query parameter.
func (d *Debug) connect(s *socketio.Socket, authData any) error {
	var token any
	if m, ok := authData.(map[string]any); ok {
		token = m["token"]
	}
	if !truthy(token) {
		if query := s.Handshake().Query.Get("token"); query != "" {
			token = query
		}
	}
	if !truthy(token) {
		d.deps.Logger.Warn("Debug WebSocket connection attempt without token")
		return socketio.ErrRejected
	}
	text, isString := tokenOf(token)
	if !isString {
		d.deps.Logger.Warn("Debug WebSocket auth failed: Not enough segments")
		return socketio.ErrRejected
	}
	allowed, err := d.verify(text)
	if err != nil {
		d.deps.Logger.Warn("Debug WebSocket auth failed: " + err.Error())
		return socketio.ErrRejected
	}
	if !allowed {
		return socketio.ErrRejected
	}
	d.mu.Lock()
	d.tokens[s.ID] = text
	d.mu.Unlock()
	d.deps.Logger.Info("Debug WebSocket connected")
	return s.Emit("connected", status{"ok"})
}

// reauth is handle_reauth: the new token goes through the full check.
func (d *Debug) reauth(s *socketio.Socket, args []any) bool {
	if len(args) != 1 {
		return false
	}
	var token any = ""
	if m, ok := args[0].(map[string]any); ok {
		if value, present := m["token"]; present {
			token = value
		}
	}
	if !truthy(token) {
		_ = s.Emit("reauth_result", failure{false, "no token"})
		return true
	}
	text, isString := tokenOf(token)
	var allowed bool
	var err error
	if isString {
		allowed, err = d.verify(text)
	} else {
		err = fmt.Errorf("Not enough segments")
	}
	if err != nil {
		d.deps.Logger.Warn("reauth rejected: " + err.Error())
		_ = s.Emit("reauth_result", failure{false, "Unauthorized"})
		return true
	}
	if !allowed {
		_ = s.Emit("reauth_result", failure{false, "Forbidden"})
		return true
	}
	d.mu.Lock()
	d.tokens[s.ID] = text
	d.mu.Unlock()
	d.deps.Logger.Info("Debug session token renewed via reauth")
	_ = s.Emit("reauth_result", renewed{true})
	return true
}

func (d *Debug) disconnect(s *socketio.Socket, _ string) {
	d.mu.Lock()
	delete(d.tokens, s.ID)
	d.mu.Unlock()
	d.deps.Logger.Info("Debug WebSocket disconnected")
}

// followRotation is _follow_rotation: sockets holding the renewed token take its successor.
func (d *Debug) followRotation(oldJTI, newToken string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	for id, token := range d.tokens {
		claims, err := d.deps.Tokens.DecodeToken(token, true)
		if err != nil {
			continue
		}
		if claims.JTI == oldJTI {
			d.tokens[id] = newToken
			d.deps.Logger.Info("Debug session token followed a renewal")
		}
	}
}

// reverify is _reverify_session_token: revocation, account and role, but not expiry.
func (d *Debug) reverify(id string) (bool, error) {
	d.mu.Lock()
	token, held := d.tokens[id]
	d.mu.Unlock()
	if !held || token == "" {
		d.deps.Logger.Warn("Debug command on a session with no captured token")
		return false, nil
	}
	claims, err := d.deps.Tokens.DecodeToken(token, true)
	if err != nil {
		d.deps.Logger.Warn("Debug command rejected, token did not verify: " + err.Error())
		return false, nil
	}
	if claims.Type != "access" {
		d.deps.Logger.Warn("Debug command rejected, token is not an access token")
		return false, nil
	}
	ctx := context.Background()
	revoked, err := d.deps.Tokens.TokenRevoked(ctx, claims)
	if err != nil {
		return false, err
	}
	if revoked {
		d.deps.Logger.Info("Debug command rejected: this session's token was revoked")
		return false, nil
	}
	user, err := d.deps.Tokens.UserBySubject(ctx, claims.Sub)
	if err != nil {
		return false, err
	}
	if user == nil {
		d.deps.Logger.Info("Debug command rejected: the account behind this session no longer exists")
		return false, nil
	}
	if !httpx.May(user.Role, "debugger") {
		d.deps.Logger.Warn("Debug command rejected for role " + user.Role)
		return false, nil
	}
	return true, nil
}

// command is handle_debug_command.
func (d *Debug) command(s *socketio.Socket, args []any) bool {
	if len(args) != 1 {
		return false
	}
	reply := d.execute(s.ID, args[0])
	_ = s.Emit("debug_response", reply)
	return true
}

func (d *Debug) fail(message string) failure {
	d.deps.Logger.Error("Error processing debug command: " + message)
	return failure{false, message}
}

// execute runs one debug command and returns the debug_response payload.
func (d *Debug) execute(id string, data any) any {
	request, isDict := data.(map[string]any)
	if !isDict {
		return d.fail(fmt.Sprintf("'%s' object has no attribute 'get'", pyTypeName(data)))
	}
	command, present := request["command"]
	if !present || !truthy(command) {
		d.deps.Logger.Warn("Empty debug command received")
		return failure{false, "Empty command"}
	}
	allowed, err := d.reverify(id)
	if err != nil {
		return d.fail(err.Error())
	}
	if !allowed {
		return failure{false, "Unauthorized"}
	}
	commandHex, isString := command.(string)
	if !isString {
		return d.fail(fmt.Sprintf("'%s' object has no attribute 'split'", pyTypeName(command)))
	}
	if d.deps.License != nil {
		if reply, handled := d.deps.License.HandleLicenseCommand(commandHex); handled {
			d.deps.Logger.Debug(fmt.Sprintf("License FC handled locally: %s -> %s", commandHex, reply))
			return success{true, reply}
		}
	}
	if d.deps.Runtime == nil || !d.deps.Runtime.IsConnected() {
		d.deps.Logger.Error("Unix socket not connected")
		return failure{false, "Runtime not connected"}
	}
	d.deps.Logger.Debug("Debug command received: " + commandHex)
	response, err := d.deps.Runtime.SendAndReceive("DEBUG:"+commandHex+"\n", commandTimeout)
	if err != nil {
		return d.fail(err.Error())
	}
	switch {
	case response == "":
		d.deps.Logger.Warn("No response from runtime")
		return failure{false, "No response from runtime"}
	case strings.HasPrefix(response, "DEBUG:ERROR"):
		message := response[len("DEBUG:"):]
		d.deps.Logger.Warn("Debug error from runtime: " + message)
		return failure{false, message}
	case strings.HasPrefix(response, "DEBUG:"):
		hex := strings.TrimSpace(response[len("DEBUG:"):])
		d.deps.Logger.Debug("Debug response: " + hex)
		return success{true, hex}
	case response == TooLongReply:
		d.deps.Logger.Warn(fmt.Sprintf("Debug command too long for the runtime (%d bytes)", len(commandHex)))
		return failure{false, "Debug command too long; request fewer variables"}
	default:
		d.deps.Logger.Warn("Unexpected response format: " + response)
		return failure{false, "Unexpected response format"}
	}
}

// truthy is Python's bool() of a decoded Socket.IO value.
func truthy(value any) bool {
	switch v := value.(type) {
	case nil:
		return false
	case bool:
		return v
	case json.Number:
		f, err := v.Float64()
		return err != nil || f != 0
	case string:
		return v != ""
	case []any:
		return len(v) > 0
	case map[string]any:
		return len(v) > 0
	case []byte:
		return len(v) > 0
	default:
		return true
	}
}

// pyTypeName is type(value).__name__ for a decoded Socket.IO value.
func pyTypeName(value any) string {
	switch v := value.(type) {
	case nil:
		return "NoneType"
	case bool:
		return "bool"
	case json.Number:
		if strings.ContainsAny(v.String(), ".eE") {
			return "float"
		}
		return "int"
	case string:
		return "str"
	case []any:
		return "list"
	case map[string]any:
		return "dict"
	case []byte:
		return "bytes"
	default:
		return fmt.Sprintf("%T", value)
	}
}
