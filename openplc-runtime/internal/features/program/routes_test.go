// SPDX-License-Identifier: GPL-3.0-only
// Copyright (c) 2026 Autonomy®

package program

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"net/textproto"
	"path/filepath"
	"strings"
	"testing"

	_ "modernc.org/sqlite"

	"github.com/Autonomy-Logic/openplc-runtime/openplc-runtime/internal/auth"
)

type server struct {
	p      *testProgram
	mux    *http.ServeMux
	tokens map[string]string
}

func newServer(t *testing.T) *server {
	t.Helper()
	p := newTestProgram(t)
	dir := t.TempDir()
	secrets, err := auth.LoadOrCreateSecrets(filepath.Join(dir, ".env"), filepath.Join(dir, "restapi.db"))
	if err != nil {
		t.Fatal(err)
	}
	db, err := sql.Open("sqlite", "file:"+filepath.Join(dir, "restapi.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	store := &auth.Store{DB: db, Secrets: secrets}
	ctx := context.Background()
	if err := store.EnsureSchema(ctx); err != nil {
		t.Fatal(err)
	}
	tokens := map[string]string{}
	for _, role := range []string{"admin", "engineer", "viewer"} {
		if _, err := store.CreateUser(ctx, role, "Pass-"+role, role); err != nil {
			t.Fatal(err)
		}
		token, _, err := store.Login(ctx, role, "Pass-"+role)
		if err != nil {
			t.Fatal(err)
		}
		tokens[role] = token
	}
	deps := Deps{Store: store, Logger: p.logger, Program: p.Program}
	mux := http.NewServeMux()
	Register(mux, deps)
	mux.HandleFunc("POST /api/{command}", PostCommand(deps))
	return &server{p: p, mux: mux, tokens: tokens}
}

func (s *server) do(t *testing.T, req *http.Request, role string) (*httptest.ResponseRecorder, map[string]any) {
	t.Helper()
	if role != "" {
		req.Header.Set("Authorization", "Bearer "+s.tokens[role])
	}
	rec := httptest.NewRecorder()
	s.mux.ServeHTTP(rec, req)
	var body map[string]any
	_ = json.Unmarshal(rec.Body.Bytes(), &body)
	return rec, body
}

func jsonRequest(path, body string) *http.Request {
	req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	return req
}

func TestPostCommandsReachOnlyEngineeringRoles(t *testing.T) {
	s := newServer(t)
	for _, path := range []string{"/api/upload-file", "/api/plugin-command", "/api/anything"} {
		if rec, _ := s.do(t, jsonRequest(path, "{}"), "viewer"); rec.Code != http.StatusForbidden {
			t.Fatalf("%s: %d", path, rec.Code)
		}
		if rec, _ := s.do(t, jsonRequest(path, "{}"), ""); rec.Code != http.StatusUnauthorized {
			t.Fatalf("%s: %d", path, rec.Code)
		}
		if rec, _ := s.do(t, jsonRequest(path, "{}"), "engineer"); rec.Code != http.StatusOK {
			t.Fatalf("%s: %d", path, rec.Code)
		}
	}
	_, body := s.do(t, jsonRequest("/api/anything", "{}"), "admin")
	if body["PostRequestError"] != "Unknown argument" {
		t.Fatal(body)
	}
	_, body = s.do(t, jsonRequest("/api/upload-file", "{}"), "admin")
	if body["UploadFileFail"] != "No file part in the request" || body["CompilationStatus"] != "FAILED" {
		t.Fatal(body)
	}
}

func TestPluginCommandForwardsPythonJSON(t *testing.T) {
	s := newServer(t)
	s.p.runtime.pluginReply = map[string]any{"ok": true}
	_, body := s.do(t, jsonRequest("/api/plugin-command", `{"plugin": "modbus", "command": "scan", "params": {"z": 1, "a": "é"}}`), "engineer")
	if body["ok"] != true {
		t.Fatal(body)
	}
	call := s.p.runtime.pluginCalls[0]
	if call[0] != "modbus" || call[1] != `{"command": "scan", "params": {"z": 1, "a": "\u00e9"}}` {
		t.Fatalf("%q", call)
	}
	_, body = s.do(t, jsonRequest("/api/plugin-command", `{"plugin": "modbus"}`), "engineer")
	if body["error"] != "Missing 'plugin' or 'command'" {
		t.Fatal(body)
	}
	_, body = s.do(t, jsonRequest("/api/plugin-command", `{"plugin": "m", "command": "c"}`), "engineer")
	if s.p.runtime.pluginCalls[1][1] != `{"command": "c", "params": {}}` {
		t.Fatal(s.p.runtime.pluginCalls)
	}
	rec, body := s.do(t, jsonRequest("/api/plugin-command", `[1]`), "engineer")
	if rec.Code != http.StatusInternalServerError || body["error"] != "'list' object has no attribute 'get'" {
		t.Fatal(rec.Code, body)
	}
	req := httptest.NewRequest(http.MethodPost, "/api/plugin-command", strings.NewReader(`{"plugin": "m", "command": "c"}`))
	if _, body = s.do(t, req, "engineer"); body["error"] != "Missing 'plugin' or 'command'" {
		t.Fatal("a body without a JSON content type is ignored", body)
	}
}

func multipartUpload(t *testing.T, parts func(w *multipart.Writer)) *http.Request {
	var buf bytes.Buffer
	w := multipart.NewWriter(&buf)
	parts(w)
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest(http.MethodPost, "/api/upload-file?clean=0", &buf)
	req.Header.Set("Content-Type", w.FormDataContentType())
	return req
}

func TestUploadFileThroughTheRoute(t *testing.T) {
	s := newServer(t)
	quiet(t, s.p)
	done := make(chan struct{}, 1)
	s.p.compileDone = func() { done <- struct{}{} }
	req := multipartUpload(t, func(w *multipart.Writer) {
		part, _ := w.CreateFormFile("file", "program.zip")
		_, _ = part.Write(program(t))
		snap, _ := w.CreateFormFile("snapshot", "project.zip")
		_, _ = snap.Write([]byte("archive"))
		_ = w.WriteField("snapshot_metadata", `{"formatVersion": 1, "projectName": "P"}`)
	})
	rec, body := s.do(t, req, "engineer")
	if rec.Code != http.StatusOK || body["UploadFileFail"] != "" || body["CompilationStatus"] != "COMPILING" || body["ProjectSnapshotWarning"] != "" {
		t.Fatal(rec.Code, body)
	}
	<-done
	if s.p.State.Status() != StatusSuccess || !s.p.Snapshots.HasSnapshot() {
		t.Fatal(s.p.State.Logs())
	}
}

func TestAFileFieldWithoutAFilenameIsNotAFile(t *testing.T) {
	s := newServer(t)
	req := multipartUpload(t, func(w *multipart.Writer) { _ = w.WriteField("file", "zip") })
	if _, body := s.do(t, req, "engineer"); body["UploadFileFail"] != "No file part in the request" {
		t.Fatal(body)
	}
}

func TestAnOversizedFormIsTheWerkzeug413AsA500(t *testing.T) {
	s := newServer(t)
	req := multipartUpload(t, func(w *multipart.Writer) {
		_ = w.WriteField("snapshot_metadata", strings.Repeat("x", maxFormMemorySize+1))
	})
	rec, body := s.do(t, req, "engineer")
	if rec.Code != http.StatusInternalServerError || body["error"] != ErrRequestTooLarge.Error() || s.p.State.Status() != StatusIdle {
		t.Fatal(rec.Code, body)
	}
	req = httptest.NewRequest(http.MethodPost, "/api/upload-file", strings.NewReader(""))
	req.ContentLength = MaxContentLength + 1
	req.Header.Set("Content-Type", "multipart/form-data; boundary=x")
	if rec, _ := s.do(t, req, "engineer"); rec.Code != http.StatusInternalServerError {
		t.Fatal(rec.Code)
	}
}

func TestAFileDeclaringATooLargeLengthIsRefused(t *testing.T) {
	s := newServer(t)
	req := multipartUpload(t, func(w *multipart.Writer) {
		h := textproto.MIMEHeader{}
		h.Set("Content-Disposition", `form-data; name="file"; filename="program.zip"`)
		h.Set("Content-Length", "999999999999")
		part, _ := w.CreatePart(h)
		_, _ = part.Write([]byte("x"))
	})
	if _, body := s.do(t, req, "engineer"); body["UploadFileFail"] != "File is too large (limit 128 MB)" {
		t.Fatal(body)
	}
}

func TestProjectSnapshotRoute(t *testing.T) {
	s := newServer(t)
	get := func(role string) (*httptest.ResponseRecorder, map[string]any) {
		return s.do(t, httptest.NewRequest(http.MethodGet, "/api/project-snapshot", nil), role)
	}
	if rec, _ := get(""); rec.Code != http.StatusUnauthorized {
		t.Fatal(rec.Code)
	}
	if rec, body := get("admin"); rec.Code != http.StatusNotFound || body["msg"] != "No project is stored on this device" {
		t.Fatal(rec.Code, body)
	}
	stage(t, s.p.Snapshots, "payload", metadata(t, ""))
	if rec, _ := get("admin"); rec.Code != http.StatusNotFound {
		t.Fatal("a staged snapshot is not retrievable")
	}
	blob := "PK\x03\x04 pretend archive \x00\xff" + strings.Repeat("z", snapshotChunk+5)
	storeSnapshot(t, s.p.Snapshots, blob, "")
	if rec, _ := get("engineer"); rec.Code != http.StatusForbidden {
		t.Fatal(rec.Code)
	}
	rec, body := get("admin")
	if rec.Code != http.StatusOK || rec.Header().Get("Content-Type") != "application/json" {
		t.Fatal(rec.Code)
	}
	encoded, _ := body["contentBase64"].(string)
	content, err := base64.StdEncoding.DecodeString(encoded)
	if err != nil || string(content) != blob || body["projectName"] != "Traffic Light" || body["filename"] != "project.zip" {
		t.Fatal(err, body["projectName"])
	}
	if head := rec.Body.String(); !strings.HasPrefix(head, `{"projectName": "Traffic Light", "formatVersion": 1, "filename": "project.zip", "contentBase64": "`) {
		t.Fatalf("%.120s", head)
	}
}
