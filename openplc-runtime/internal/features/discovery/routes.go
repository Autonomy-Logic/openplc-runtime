// SPDX-License-Identifier: GPL-3.0-only
// Copyright (c) 2026 Autonomy®

// Package discovery serves /api/discovery (webserver/discovery/discovery_routes.py) through EtherDOG
// and runs the UDP network discovery responder (webserver/discovery/network_discovery.py).
package discovery

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"net/http"
	"strings"
	"time"

	"github.com/Autonomy-Logic/openplc-runtime/openplc-runtime/internal/auth"
	"github.com/Autonomy-Logic/openplc-runtime/openplc-runtime/internal/httpx"
)

// EtherDog is the part of the EtherDOG manager (webserver/etherdog_manager.py) these routes use.
type EtherDog interface {
	// PluginStyleCommand is plugin_style_command: the decoded reply, or {"error": message} on failure.
	// Numbers in the reply should be json.Number (json.Decoder.UseNumber) so ints and floats stay apart.
	PluginStyleCommand(ctx context.Context, request map[string]any, timeout time.Duration) map[string]any
	// LastHello is get_last_hello: features nil when the hello carried none, version nil likewise.
	LastHello() (features []string, version *string)
}

// Deps are the collaborators of the discovery routes.
type Deps struct {
	Auth     *auth.Store
	Logger   *slog.Logger
	EtherDog EtherDog
}

// Limits of the per-slave requests.
const (
	SlavePositionMin = 1
	SlavePositionMax = 65535
	TimeoutMsMin     = 100
	TimeoutMsMax     = 60000
	TimeoutMsDefault = 5000
	// MaxBodyBytes bounds a JSON request body.
	MaxBodyBytes = 4 << 20
)

// Register adds the /api/discovery routes, each behind access.allow("discovery").
func Register(mux *http.ServeMux, deps Deps) {
	routes := []struct {
		pattern string
		handler func(http.ResponseWriter, *http.Request) error
	}{
		{"GET /api/discovery/ethercat/status", deps.status},
		{"GET /api/discovery/ethercat/capabilities", deps.capabilities},
		{"GET /api/discovery/interfaces", deps.interfaces},
		{"POST /api/discovery/ethercat/scan", deps.scan},
		{"POST /api/discovery/ethercat/scan-modules", deps.scanModules},
		{"GET /api/discovery/ethercat/runtime-status", deps.runtimeStatus},
		{"GET /api/discovery/ethercat/diagnostics", deps.diagnostics},
		{"POST /api/discovery/ethercat/diagnostics", deps.slaveDiagnostics},
		{"POST /api/discovery/ethercat/validate", deps.validate},
		{"POST /api/discovery/ethercat/test", deps.test},
	}
	for _, route := range routes {
		handler := route.handler
		mux.HandleFunc(route.pattern, httpx.Allow(deps.Auth, deps.Logger, "discovery", func(w http.ResponseWriter, r *http.Request) {
			if err := handler(w, r); err != nil {
				var tooLarge errBodyTooLarge
				if errors.As(err, &tooLarge) {
					werkzeugError(w, http.StatusRequestEntityTooLarge, "Request Entity Too Large",
						"The data value transmitted exceeds the capacity limit.")
					return
				}
				deps.Logger.Error("Exception on "+r.URL.Path+" ["+r.Method+"]", "err", err)
				werkzeugError(w, http.StatusInternalServerError, "Internal Server Error",
					"The server encountered an internal error and was unable to complete your request. Either the server is overloaded or there is an error in the application.")
			}
		}))
	}
}

// werkzeugError writes the HTML page Flask answers an unhandled error with.
func werkzeugError(w http.ResponseWriter, status int, name, description string) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(status)
	_, _ = fmt.Fprintf(w, "<!doctype html>\n<html lang=en>\n<title>%d %s</title>\n<h1>%s</h1>\n<p>%s</p>\n", status, name, name, description)
}

type errBodyTooLarge struct{}

func (errBodyTooLarge) Error() string { return "request body too large" }

// jsonBody is request.get_json(silent=True): nil unless the body is JSON sent as JSON.
func jsonBody(r *http.Request) (any, error) {
	mimetype := strings.ToLower(strings.TrimSpace(strings.Split(r.Header.Get("Content-Type"), ";")[0]))
	if mimetype != "application/json" && !(strings.HasPrefix(mimetype, "application/") && strings.HasSuffix(mimetype, "+json")) {
		return nil, nil
	}
	if r.ContentLength > MaxBodyBytes {
		return nil, errBodyTooLarge{}
	}
	raw, err := io.ReadAll(io.LimitReader(r.Body, MaxBodyBytes+1))
	if err != nil {
		return nil, nil
	}
	if len(raw) > MaxBodyBytes {
		return nil, errBodyTooLarge{}
	}
	value, err := parsePyJSON(raw)
	if errors.Is(err, errRecursion) {
		return nil, err
	}
	if err != nil {
		return nil, nil
	}
	return value, nil
}

// bodyOrEmpty is "request.get_json(silent=True) or {}".
func bodyOrEmpty(r *http.Request) (any, error) {
	data, err := jsonBody(r)
	if err != nil {
		return nil, err
	}
	if !truthy(data) {
		return newObject(), nil
	}
	return data, nil
}

func (d Deps) command(r *http.Request, request map[string]any, timeout time.Duration) map[string]any {
	result := d.EtherDog.PluginStyleCommand(r.Context(), request, timeout)
	if result == nil {
		return map[string]any{}
	}
	return result
}

func seconds(s float64) time.Duration { return time.Duration(s * float64(time.Second)) }

func get(m map[string]any, key string, fallback any) any {
	if value, ok := m[key]; ok {
		return value
	}
	return fallback
}

func (d Deps) status(w http.ResponseWriter, r *http.Request) error {
	result := d.command(r, map[string]any{"command": "status"}, seconds(5))
	if message, failed := result["error"]; failed {
		httpx.JSON(w, http.StatusOK, map[string]any{"available": false, "message": "EtherDOG unavailable: " + pyStr(message)})
		return nil
	}
	httpx.JSON(w, http.StatusOK, map[string]any{"available": true, "message": "Discovery service is ready (EtherDOG)"})
	return nil
}

func (d Deps) capabilities(w http.ResponseWriter, r *http.Request) error {
	probe := d.command(r, map[string]any{"command": "status"}, seconds(5))
	if message, failed := probe["error"]; failed {
		httpx.JSON(w, http.StatusOK, map[string]any{"available": false, "features": []string{}, "version": nil, "message": message})
		return nil
	}
	features, version := d.EtherDog.LastHello()
	if features == nil {
		features = []string{}
	}
	var versionValue any
	if version != nil {
		versionValue = *version
	}
	httpx.JSON(w, http.StatusOK, map[string]any{"available": true, "features": features, "version": versionValue, "message": "ok"})
	return nil
}

func (d Deps) interfaces(w http.ResponseWriter, r *http.Request) error {
	result := d.command(r, map[string]any{"command": "list-interfaces"}, seconds(5))
	if message, failed := result["error"]; failed {
		httpx.JSON(w, http.StatusInternalServerError, map[string]any{"status": "error", "interfaces": []any{}, "message": message})
		return nil
	}
	httpx.JSON(w, http.StatusOK, map[string]any{
		"status": get(result, "status", "success"), "interfaces": get(result, "interfaces", []any{}), "message": get(result, "message", ""),
	})
	return nil
}

func badRequest(w http.ResponseWriter, message string) error {
	httpx.JSON(w, http.StatusBadRequest, map[string]any{"status": "error", "message": message})
	return nil
}

func (d Deps) scan(w http.ResponseWriter, r *http.Request) error {
	data, err := bodyOrEmpty(r)
	if err != nil {
		return err
	}
	iface, err := getOr(data, "interface", nil)
	if err != nil {
		return err
	}
	if !truthy(iface) {
		return badRequest(w, "Missing required field: 'interface'")
	}
	if message, err := validateInterfaceName(iface); err != nil {
		return err
	} else if message != "" {
		return badRequest(w, message)
	}
	result := d.command(r, map[string]any{"command": "scan", "params": map[string]any{"interface": iface}}, seconds(10))
	if message, failed := result["error"]; failed {
		httpx.JSON(w, http.StatusInternalServerError, map[string]any{
			"status": "error", "devices": []any{}, "message": message, "scan_time_ms": 0, "interface": iface,
		})
		return nil
	}
	httpx.JSON(w, http.StatusOK, map[string]any{
		"status": get(result, "status", "success"), "devices": get(result, "devices", []any{}),
		"message": get(result, "message", ""), "scan_time_ms": 0, "interface": iface,
	})
	return nil
}

// slaveRequest is _slave_request: bus name and slave position, or the reason the request is invalid.
func slaveRequest(data any) (string, int64, string) {
	obj, ok := data.(*object)
	if !ok {
		obj = newObject()
	}
	busValue, _ := obj.get("bus_name")
	bus, isString := busValue.(string)
	if !isString || bus == "" {
		return "", 0, "Missing or invalid 'bus_name'"
	}
	positionValue, _ := obj.get("slave_position")
	n, isInt := pyInt(positionValue, false)
	if !isInt || n.Cmp(bigOf(SlavePositionMin)) < 0 || n.Cmp(bigOf(SlavePositionMax)) > 0 {
		return "", 0, fmt.Sprintf("'slave_position' must be an integer from %d to %d", SlavePositionMin, SlavePositionMax)
	}
	return bus, n.Int64(), ""
}

// timeoutMs is _timeout_ms: the request's timeout_ms clamped, errTypeError for an int too large for a float.
func timeoutMs(data *object) (int64, error) {
	value, _ := data.get("timeout_ms")
	var f float64
	if n, isInt := pyInt(value, false); isInt {
		converted, _ := n.Float64()
		if math.IsInf(converted, 0) {
			return 0, errTypeError
		}
		f = converted
	} else if v, isFloat := pyFloat(value); isFloat {
		f = v
	} else {
		return TimeoutMsDefault, nil
	}
	if math.IsNaN(f) || math.IsInf(f, 0) {
		return TimeoutMsDefault, nil
	}
	return int64(math.Min(math.Max(f, TimeoutMsMin), TimeoutMsMax)), nil
}

type httpFailure struct {
	message any
	status  int
}

// masterIndex is _master_index: EtherDOG's index of the master named bus.
func (d Deps) masterIndex(r *http.Request, bus string) (int, *httpFailure) {
	status := d.command(r, map[string]any{"command": "status"}, seconds(5))
	if message, failed := status["error"]; failed {
		return 0, &httpFailure{"EtherDOG status unavailable: " + pyStr(message), http.StatusBadGateway}
	}
	masters, _ := status["masters"].([]any)
	for index, master := range masters {
		if name, _, _ := dictGet(master, "name"); name == bus {
			return index, nil
		}
	}
	return 0, &httpFailure{"Bus '" + bus + "' is not in the loaded EtherCAT configuration", http.StatusNotFound}
}

func slaveError(w http.ResponseWriter, bus string, position int64, message any, status int, extra map[string]any) error {
	body := map[string]any{"status": "error", "bus_name": bus, "slave_position": position, "message": message}
	for k, v := range extra {
		body[k] = v
	}
	httpx.JSON(w, status, body)
	return nil
}

func (d Deps) scanModules(w http.ResponseWriter, r *http.Request) error {
	data, err := jsonBody(r)
	if err != nil {
		return err
	}
	bus, position, problem := slaveRequest(data)
	if problem != "" {
		return badRequest(w, problem)
	}
	obj, _ := data.(*object)
	ms, err := timeoutMs(obj)
	if err != nil {
		return err
	}
	timeout := seconds(float64(ms)/1000.0 + 2.0)

	iface, hasInterface := obj.get("interface")
	hasInterface = hasInterface && iface != nil
	if hasInterface {
		name, isString := iface.(string)
		if !isString {
			return badRequest(w, "'interface' must be a string")
		}
		if message, err := validateInterfaceName(name); err != nil {
			return err
		} else if message != "" {
			return badRequest(w, message)
		}
	}

	noModules := map[string]any{"modules": []any{}}
	var params map[string]any
	master, failure := d.masterIndex(r, bus)
	if failure != nil {
		if failure.status != http.StatusNotFound || !hasInterface {
			return slaveError(w, bus, position, failure.message, failure.status, noModules)
		}
		params = map[string]any{"interface": iface, "slave": position}
	} else {
		params = map[string]any{"master": master, "slave": position}
	}
	result := d.command(r, map[string]any{"command": "scan-modules", "params": params}, timeout)
	if message, failed := result["error"]; failed {
		return slaveError(w, bus, position, message, http.StatusBadGateway, noModules)
	}
	if result["status"] != "success" {
		return slaveError(w, bus, position, get(result, "message", "scan-modules did not succeed"), http.StatusBadGateway, noModules)
	}
	idents := result["idents"]
	if !truthy(idents) {
		idents = []any{}
	}
	list, err := iterate(idents)
	if err != nil {
		return err
	}
	modules := []map[string]any{}
	for i, ident := range list {
		if s, ok := ident.(string); ok {
			modules = append(modules, map[string]any{"slot": i + 1, "ident": s})
		}
	}
	httpx.JSON(w, http.StatusOK, map[string]any{"status": "success", "bus_name": bus, "slave_position": position, "modules": modules})
	return nil
}

// withPluginState is _with_plugin_state: each master gets "plugin_state" next to its "state".
func withPluginState(result map[string]any) error {
	masters, err := iterate(get(result, "masters", []any{}))
	if err != nil {
		return err
	}
	for _, master := range masters {
		state, found, _ := dictGet(master, "state")
		if !found {
			continue
		}
		switch m := master.(type) {
		case map[string]any:
			if _, set := m["plugin_state"]; !set {
				m["plugin_state"] = state
			}
		case interface{ SetDefault(key string, value any) }:
			m.SetDefault("plugin_state", state)
		}
	}
	return nil
}

func (d Deps) passthrough(w http.ResponseWriter, r *http.Request, command string) error {
	result := d.command(r, map[string]any{"command": command}, seconds(5))
	if message, failed := result["error"]; failed {
		httpx.JSON(w, http.StatusServiceUnavailable, map[string]any{"status": "error", "message": message})
		return nil
	}
	if err := withPluginState(result); err != nil {
		return err
	}
	httpx.JSON(w, http.StatusOK, result)
	return nil
}

func (d Deps) runtimeStatus(w http.ResponseWriter, r *http.Request) error {
	return d.passthrough(w, r, "status")
}

func (d Deps) diagnostics(w http.ResponseWriter, r *http.Request) error {
	return d.passthrough(w, r, "diagnostics")
}

func (d Deps) slaveDiagnostics(w http.ResponseWriter, r *http.Request) error {
	data, err := jsonBody(r)
	if err != nil {
		return err
	}
	bus, position, problem := slaveRequest(data)
	if problem != "" {
		return badRequest(w, problem)
	}
	master, failure := d.masterIndex(r, bus)
	if failure != nil {
		return slaveError(w, bus, position, failure.message, failure.status, nil)
	}
	result := d.command(r, map[string]any{"command": "diagnostics-slave", "params": map[string]any{"master": master, "slave": position}}, seconds(10))
	if message, failed := result["error"]; failed {
		return slaveError(w, bus, position, message, http.StatusBadGateway, nil)
	}
	if result["status"] != "success" {
		return slaveError(w, bus, position, get(result, "message", "diagnostics-slave did not succeed"), http.StatusBadGateway, nil)
	}
	couplerRaw := result["coupler"]
	statusWord, _, _ := dictGet(couplerRaw, "status_word")
	if statusWord != nil {
		if _, ok := pyUint(statusWord, 0xFFFF); !ok {
			return slaveError(w, bus, position, "EtherDOG returned an invalid coupler status word", http.StatusBadGateway, nil)
		}
	}
	modulesRaw, _ := result["modules"].([]any)
	modules := []map[string]any{}
	for _, entry := range modulesRaw {
		slotValue, _, isDict := dictGet(entry, "slot")
		if !isDict {
			continue
		}
		slot, ok := pyUint(slotValue, SlavePositionMax)
		if !ok || slot < 1 {
			continue
		}
		statusByte, _, _ := dictGet(entry, "status_byte")
		if statusByte != nil {
			if _, ok := pyUint(statusByte, 0xFF); !ok {
				continue
			}
		}
		modules = append(modules, map[string]any{"slot": slotValue, "status_byte": statusByte})
	}
	coupler := map[string]any{"status_word": statusWord}
	if poll, ok, _ := dictGet(couplerRaw, "poll_at_ms"); ok {
		if _, isInt := pyInt(poll, true); isInt {
			coupler["poll_at_ms"] = poll
		} else if _, isFloat := pyFloat(poll); isFloat {
			coupler["poll_at_ms"] = poll
		}
	}
	httpx.JSON(w, http.StatusOK, map[string]any{
		"status": "success", "bus_name": bus, "slave_position": position, "coupler": coupler, "modules": modules,
	})
	return nil
}

func (d Deps) validate(w http.ResponseWriter, r *http.Request) error {
	data, err := bodyOrEmpty(r)
	if err != nil {
		return err
	}
	if !truthy(data) {
		httpx.JSON(w, http.StatusBadRequest, map[string]any{"valid": false, "errors": []string{"Empty configuration"}, "warnings": []string{}})
		return nil
	}
	result, err := validateConfig(data)
	if err != nil {
		return err
	}
	status := http.StatusOK
	if !result.Valid {
		status = http.StatusBadRequest
	}
	httpx.JSON(w, status, map[string]any{"valid": result.Valid, "errors": result.Errors, "warnings": result.Warnings})
	return nil
}

func (d Deps) test(w http.ResponseWriter, r *http.Request) error {
	data, err := bodyOrEmpty(r)
	if err != nil {
		return err
	}
	iface, err := getOr(data, "interface", nil)
	if err != nil {
		return err
	}
	if !truthy(iface) {
		return badRequest(w, "Missing required field: 'interface'")
	}
	position, err := getOr(data, "position", nil)
	if err != nil {
		return err
	}
	if position == nil {
		return badRequest(w, "Missing required field: 'position'")
	}
	if n, ok := pyInt(position, true); !ok || n.Sign() <= 0 {
		return badRequest(w, "'position' must be a positive integer")
	}
	if message, err := validateInterfaceName(iface); err != nil {
		return err
	} else if message != "" {
		return badRequest(w, message)
	}
	result := d.command(r, map[string]any{"command": "test", "params": map[string]any{"interface": iface, "position": position}}, seconds(10))
	if message, failed := result["error"]; failed {
		httpx.JSON(w, http.StatusInternalServerError, map[string]any{
			"status": "error", "connected": false, "device": nil, "message": message, "response_time_ms": 0,
		})
		return nil
	}
	httpx.JSON(w, http.StatusOK, map[string]any{
		"status": get(result, "status", "success"), "connected": get(result, "connected", false),
		"device": result["device"], "message": get(result, "message", ""), "response_time_ms": 0,
	})
	return nil
}
