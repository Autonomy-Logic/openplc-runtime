// SPDX-License-Identifier: GPL-3.0-only
// Copyright (c) 2026 Autonomy®

package accounts

import (
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
)

// MinEditorVersion is version.MIN_EDITOR_VERSION.
const MinEditorVersion = "4.3.5"

// VersionHeader is the header restapi.add_runtime_version_header puts on every /api response
// of the REST blueprint.
const VersionHeader = "X-OpenPLC-Runtime-Version"

// ResolveVersion is version._resolve_runtime_version: RUNTIME_VERSION unless empty or "dev",
// then the VERSION file at the repository root, then "dev".
func ResolveVersion(repoDir string) string {
	if env := strings.TrimSpace(os.Getenv("RUNTIME_VERSION")); env != "" && env != "dev" {
		return env
	}
	file, err := os.Open(filepath.Join(repoDir, "VERSION"))
	if err != nil {
		return "dev"
	}
	defer file.Close()
	raw, err := io.ReadAll(io.LimitReader(file, 4096))
	if text := strings.TrimSpace(string(raw)); err == nil && text != "" {
		return text
	}
	return "dev"
}

// WithVersionHeader adds the runtime version header to every response of next, for the routes
// of the REST blueprint that other areas register.
func WithVersionHeader(version string, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set(VersionHeader, version)
		next.ServeHTTP(w, r)
	})
}
