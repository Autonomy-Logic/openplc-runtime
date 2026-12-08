// SPDX-License-Identifier: GPL-3.0-only
// Copyright (c) 2026 Autonomy®

package program

import (
	"encoding/base64"
	"errors"
	"io"
	"log/slog"
	"mime"
	"net/http"
	"os"
	"strings"

	"github.com/Autonomy-Logic/openplc-runtime/openplc-runtime/internal/auth"
	"github.com/Autonomy-Logic/openplc-runtime/openplc-runtime/internal/httpx"
)

// snapshotChunk is _BASE64_CHUNK_BYTES: a multiple of 3, so each chunk encodes to whole quads.
const snapshotChunk = 3 << 20

// Deps are what the routes need.
type Deps struct {
	Store   *auth.Store
	Logger  *slog.Logger
	Program *Program
}

// Register mounts GET /api/project-snapshot. POST /api/{command} is PostCommand, mounted by the caller.
func Register(mux *http.ServeMux, deps Deps) {
	mux.HandleFunc("GET /api/project-snapshot",
		httpx.Allow(deps.Store, deps.Logger, "project-snapshot", deps.getProjectSnapshot))
}

// PostCommand is restapi_plc_post with app.POST_HANDLERS, for POST /api/{command}.
func PostCommand(deps Deps) http.HandlerFunc {
	return httpx.Required(deps.Store, func(w http.ResponseWriter, r *http.Request) {
		command := r.PathValue("command")
		account := httpx.AccountOf(r)
		role := ""
		if account != nil && account.User != nil {
			role = account.User.Role
		}
		if !httpx.May(role, httpx.CommandKey(http.MethodPost, command)) {
			httpx.Refuse(w, deps.Logger, role, "POST "+command)
			return
		}
		var (
			result any
			err    error
		)
		switch command {
		case "upload-file":
			var form *Form
			result, err = deps.Program.Upload(func() (*Form, error) {
				var parseErr error
				form, parseErr = RequestForm(w, r)
				return form, parseErr
			})
			if form != nil {
				form.Close()
			}
		case "plugin-command":
			var data jsonValue
			data, err = requestJSON(w, r)
			if err == nil {
				result, err = deps.Program.PluginCommand(data)
			}
		default:
			result = map[string]string{"PostRequestError": "Unknown argument"}
		}
		if err != nil {
			httpx.JSON(w, http.StatusInternalServerError, map[string]string{"error": pyErrorText(err)})
			return
		}
		httpx.JSON(w, http.StatusOK, result)
	})
}

// requestJSON is request.get_json(silent=True) or {}: the body only for a JSON content type, and an
// empty object for a body that does not parse or is falsy.
func requestJSON(w http.ResponseWriter, r *http.Request) (jsonValue, error) {
	empty := newJSONObject()
	mediaType, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if err != nil || !(mediaType == "application/json" ||
		(strings.HasPrefix(mediaType, "application/") && strings.HasSuffix(mediaType, "+json"))) {
		return empty, nil
	}
	if r.ContentLength > MaxContentLength {
		return empty, ErrRequestTooLarge
	}
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, MaxContentLength))
	var tooLarge *http.MaxBytesError
	if errors.As(err, &tooLarge) {
		return empty, ErrRequestTooLarge
	}
	if err != nil {
		return empty, nil
	}
	data, err := parseJSON(body)
	if err != nil || !data.truthy() {
		return empty, nil
	}
	return data, nil
}

// PluginCommand is app.handle_plugin_command.
func (p *Program) PluginCommand(data jsonValue) (any, error) {
	if data.kind != jsonObject {
		return nil, &pyError{"'" + data.pyTypeName() + "' object has no attribute 'get'"}
	}
	plugin, _ := data.get("plugin")
	command, _ := data.get("command")
	params, ok := data.get("params")
	if !ok {
		params = newJSONObject()
	}
	if !plugin.truthy() || !command.truthy() {
		return map[string]string{"error": "Missing 'plugin' or 'command'"}, nil
	}
	message := newJSONObject()
	message.set("command", command)
	message.set("params", params)
	return p.cfg.Runtime.SendPluginCommand(plugin.pyStr(), message.dumps()), nil
}

// getProjectSnapshot is restapi.get_project_snapshot: the stored project as base64 inside JSON,
// streamed in chunks.
func (d Deps) getProjectSnapshot(w http.ResponseWriter, r *http.Request) {
	account := httpx.AccountOf(r)
	if account == nil || account.User == nil || account.User.Role != httpx.RoleAdmin {
		httpx.Msg(w, http.StatusForbidden, "Admin privileges required")
		return
	}
	snapshots := d.Program.Snapshots
	record, ok := snapshots.ReadMetadata()
	if !ok || !exists(snapshots.BlobPath()) {
		httpx.Msg(w, http.StatusNotFound, "No project is stored on this device")
		return
	}
	head := newJSONObject()
	name, ok := record.get("projectName")
	if !ok {
		name = jsonStr("")
	}
	head.set("projectName", name)
	version, ok := record.get("formatVersion")
	if !ok {
		version = jsonValue{kind: jsonNull}
	}
	head.set("formatVersion", version)
	head.set("filename", jsonStr("project.zip"))
	prefix := strings.TrimSuffix(head.dumps(), "}")

	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	if _, err := io.WriteString(w, prefix+`, "contentBase64": "`); err != nil {
		return
	}
	if err := streamBase64(w, snapshots.BlobPath()); err != nil {
		d.Logger.Error("Streaming the stored project failed: " + pyErrorText(err))
		return
	}
	_, _ = io.WriteString(w, `"}`)
}

// streamBase64 writes the base64 of the file at path, one chunk at a time.
func streamBase64(w io.Writer, path string) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	buf := make([]byte, snapshotChunk)
	out := make([]byte, base64.StdEncoding.EncodedLen(snapshotChunk))
	for {
		n, err := io.ReadFull(f, buf)
		if n > 0 {
			encoded := out[:base64.StdEncoding.EncodedLen(n)]
			base64.StdEncoding.Encode(encoded, buf[:n])
			if _, writeErr := w.Write(encoded); writeErr != nil {
				return nil
			}
			if flusher, ok := w.(http.Flusher); ok {
				flusher.Flush()
			}
		}
		if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
			return nil
		}
		if err != nil {
			return err
		}
	}
}
