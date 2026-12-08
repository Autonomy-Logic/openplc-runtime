// SPDX-License-Identifier: GPL-3.0-only
// Copyright (c) 2026 Autonomy®

// Package plccommands is the GET /api/<command> dispatcher of webserver/restapi.py with the
// GET handlers of webserver/app.py.
package plccommands

import (
	"fmt"
	"log/slog"
	"math/big"
	"net/http"
	"strings"

	"github.com/Autonomy-Logic/openplc-runtime/openplc-runtime/internal/auth"
	"github.com/Autonomy-Logic/openplc-runtime/openplc-runtime/internal/httpx"
	"github.com/Autonomy-Logic/openplc-runtime/openplc-runtime/internal/plc"
)

// Runtime is the part of RuntimeManager the commands use; *plc.Manager implements it.
type Runtime interface {
	StartPLC() plc.Reply
	StopPLC() plc.Reply
	StatusPLC() plc.Reply
	SwitchPLC() plc.Reply
	StatsPLC() plc.Reply
	Ping() plc.Reply
	GetLogs(minID *int64, level *string) []*plc.Record
}

var _ Runtime = (*plc.Manager)(nil)

// Handler answers one command from the query arguments (first value of each); an error is a 500.
type Handler func(args map[string]string) (any, error)

// Deps are the collaborators of the dispatcher.
type Deps struct {
	Auth    *auth.Store
	Logger  *slog.Logger
	Runtime Runtime
	// SerialPorts lists the serial ports; nil uses the Linux /dev and /sys scan of pyserial.
	SerialPorts func() map[string]any
	// Extra adds commands owned elsewhere, such as "compilation-status".
	Extra map[string]Handler
}

// Register adds GET /api/{command}.
func Register(mux *http.ServeMux, deps Deps) {
	mux.HandleFunc("GET /api/{command}", httpx.Required(deps.Auth, Dispatcher(deps)))
}

// Dispatcher is restapi_plc_get after jwt_required: the role check, then the command.
func Dispatcher(deps Deps) http.HandlerFunc {
	handlers := Handlers(deps)
	return func(w http.ResponseWriter, r *http.Request) {
		command := r.PathValue("command")
		role := ""
		if account := httpx.AccountOf(r); account != nil && account.User != nil {
			role = account.User.Role
		}
		if !httpx.May(role, httpx.CommandKey(http.MethodGet, command)) {
			httpx.Refuse(w, deps.Logger, role, "GET "+command)
			return
		}
		args := map[string]string{}
		for key, values := range r.URL.Query() {
			if len(values) > 0 {
				args[key] = values[0]
			}
		}
		handler, ok := handlers[command]
		if !ok {
			httpx.JSON(w, http.StatusOK, map[string]any{"error": "Unknown argument"})
			return
		}
		result, err := handler(args)
		if err != nil {
			httpx.JSON(w, http.StatusInternalServerError, map[string]any{"error": err.Error()})
			return
		}
		httpx.JSON(w, http.StatusOK, result)
	}
}

// Handlers is GET_HANDLERS, with deps.Extra added.
func Handlers(deps Deps) map[string]Handler {
	serial := deps.SerialPorts
	if serial == nil {
		serial = DefaultSerialPorts().List
	}
	rt := deps.Runtime
	handlers := map[string]Handler{
		"start-plc": func(map[string]string) (any, error) {
			return map[string]any{"status": rt.StartPLC().JSON()}, nil
		},
		"stop-plc": func(map[string]string) (any, error) {
			return map[string]any{"status": rt.StopPLC().JSON()}, nil
		},
		"runtime-logs": func(args map[string]string) (any, error) {
			var minID *int64
			if raw, ok := args["id"]; ok {
				id, err := pyInt(raw)
				if err != nil {
					return nil, err
				}
				minID = &id
			}
			var level *string
			if raw, ok := args["level"]; ok {
				level = &raw
			}
			return map[string]any{"runtime-logs": rt.GetLogs(minID, level)}, nil
		},
		"status": func(args map[string]string) (any, error) { return Status(rt, args), nil },
		"ping": func(map[string]string) (any, error) {
			return map[string]any{"status": rt.Ping().JSON()}, nil
		},
		"serial-ports": func(map[string]string) (any, error) { return serial(), nil },
		"switch": func(map[string]string) (any, error) {
			position, ok := ParseSwitchPosition(rt.SwitchPLC())
			if !ok {
				position = "unknown"
			}
			return map[string]any{"switchPosition": position}, nil
		},
	}
	for name, handler := range deps.Extra {
		handlers[name] = handler
	}
	return handlers
}

// Status is handle_status: STATUS, the mode-switch position and, with include_stats=true, STATS.
func Status(rt Runtime, args map[string]string) map[string]any {
	reply := rt.StatusPLC()
	if !reply.Valid {
		return map[string]any{"status": "No response from runtime"}
	}
	result := map[string]any{"status": reply.Text}
	if position, ok := ParseSwitchPosition(rt.SwitchPLC()); ok {
		result["switchPosition"] = position
	}
	if strings.ToLower(args["include_stats"]) == "true" {
		if stats, ok := ParseTimingStats(rt.StatsPLC()); ok {
			result["timing_stats"] = stats
		}
	}
	return result
}

// ParseSwitchPosition is parse_switch_position: run, stop or unknown; false for anything else.
func ParseSwitchPosition(reply plc.Reply) (string, bool) {
	if !reply.Valid {
		return "", false
	}
	switch strings.TrimSpace(reply.Text) {
	case "SWITCH:RUN":
		return "run", true
	case "SWITCH:STOP":
		return "stop", true
	case "SWITCH:UNKNOWN":
		return "unknown", true
	}
	return "", false
}

// ParseTimingStats is parse_timing_stats: the JSON after STATS:, false when absent, invalid or null.
func ParseTimingStats(reply plc.Reply) (any, bool) {
	if !reply.Valid || !strings.HasPrefix(reply.Text, "STATS:") {
		return nil, false
	}
	value, err := plc.ParseJSON(strings.TrimSpace(reply.Text[len("STATS:"):]))
	if err != nil || value == nil {
		return nil, false
	}
	return value, true
}

// pyInt is int(text) with Python's error message.
func pyInt(text string) (int64, error) {
	invalid := fmt.Errorf("invalid literal for int() with base 10: %s", pyQuote(text))
	s := strings.TrimSpace(text)
	sign := ""
	if strings.HasPrefix(s, "+") || strings.HasPrefix(s, "-") {
		sign, s = s[:1], s[1:]
	}
	if s == "" || strings.HasPrefix(s, "_") || strings.HasSuffix(s, "_") || strings.Contains(s, "__") {
		return 0, invalid
	}
	s = strings.ReplaceAll(s, "_", "")
	for _, c := range s {
		if c < '0' || c > '9' {
			return 0, invalid
		}
	}
	n, ok := new(big.Int).SetString(sign+s, 10)
	if !ok {
		return 0, invalid
	}
	if !n.IsInt64() {
		if n.Sign() < 0 {
			return -1 << 63, nil
		}
		return 1<<63 - 1, nil
	}
	return n.Int64(), nil
}

// pyQuote is repr(str) for the ASCII text of a query argument.
func pyQuote(s string) string {
	quote := "'"
	if strings.Contains(s, "'") && !strings.Contains(s, "\"") {
		quote = "\""
	}
	var b strings.Builder
	b.WriteString(quote)
	for _, r := range s {
		switch {
		case r == '\\':
			b.WriteString(`\\`)
		case string(r) == quote:
			b.WriteString(`\` + quote)
		case r == '\n':
			b.WriteString(`\n`)
		case r == '\r':
			b.WriteString(`\r`)
		case r == '\t':
			b.WriteString(`\t`)
		case r < 0x20 || r == 0x7f:
			fmt.Fprintf(&b, `\x%02x`, r)
		default:
			b.WriteRune(r)
		}
	}
	b.WriteString(quote)
	return b.String()
}
