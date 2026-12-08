// SPDX-License-Identifier: GPL-3.0-only
// Copyright (c) 2026 Autonomy®

package hmi

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/Autonomy-Logic/openplc-runtime/openplc-runtime/internal/auth"
	"github.com/Autonomy-Logic/openplc-runtime/openplc-runtime/internal/httpx"
)

// Names and headers of hmi_proxy.py.
const (
	PluginName   = "libhmi_plugin.so"
	SealName     = "hmi.seal"
	ClientDir    = "client"
	ClientModule = "hmi.wasm"
	BuildHeader  = "X-HMI-Build"
	// sealMaxBytes bounds the seal read; a larger one is treated as unreadable.
	sealMaxBytes = 4 << 20
	noHMIPage    = "<!doctype html><html><head><meta charset=utf-8>" +
		"<meta name=viewport content='width=device-width, initial-scale=1'>" +
		"<meta http-equiv=refresh content=5><title>OpenPLC HMI</title></head>" +
		"<body><p>No HMI installed.</p></body></html>"
)

var (
	assetNameRE = regexp.MustCompile(`^[A-Za-z0-9._-]{1,64}$`)
	digestRE    = regexp.MustCompile(`^[0-9a-f]{64}$`)

	// PublicAssets are the client files any visitor may load (PUBLIC_ASSETS).
	PublicAssets = map[string]bool{
		"index.html": true, "hmi.css": true, "hmi-client.js": true, "socket.io.min.js": true,
		"socket.io-LICENSE.txt": true, "fonts-LICENSE.txt": true,
	}
	mimeTypes = map[string]string{
		".html": "text/html; charset=utf-8",
		".js":   "text/javascript; charset=utf-8",
		".css":  "text/css; charset=utf-8",
		".wasm": "application/wasm",
		".txt":  "text/plain; charset=utf-8",
		".ttf":  "font/ttf",
	}
	securityHeaders = [][2]string{
		{"Content-Security-Policy", "default-src 'self'; script-src 'self' 'wasm-unsafe-eval'; connect-src 'self'; " +
			"img-src 'self' data:; style-src 'self'; frame-ancestors 'none'; base-uri 'none'; form-action 'self'"},
		{"X-Content-Type-Options", "nosniff"},
		{"Cache-Control", "no-store"},
		{"Referrer-Policy", "no-referrer"},
	}
)

// DirFromEnv is HMI_DIR: OPENPLC_HMI_DIR, else build/hmi under the runtime root.
func DirFromEnv(root string) string {
	if dir := os.Getenv("OPENPLC_HMI_DIR"); dir != "" {
		return dir
	}
	return filepath.Join(root, "build", "hmi")
}

// SocketPathFromEnv is HMI_SOCKET_PATH: OPENPLC_HMI_SOCKET, else /run/runtime/hmi/hmi.socket.
func SocketPathFromEnv() string {
	if path := os.Getenv("OPENPLC_HMI_SOCKET"); path != "" {
		return path
	}
	return "/run/runtime/hmi/hmi.socket"
}

func parentDir(path string) string { return filepath.Dir(path) }

func isFile(path string) bool {
	info, err := os.Stat(path)
	return err == nil && info.Mode().IsRegular()
}

// Installed is hmi_installed: the plugin and the seal of a built HMI are present.
func Installed(dir string) bool {
	return isFile(filepath.Join(dir, PluginName)) && isFile(filepath.Join(dir, SealName))
}

// splitLines is str.splitlines.
func splitLines(text string) []string {
	var lines []string
	start := 0
	for i := 0; i < len(text); {
		r, size := utf8.DecodeRuneInString(text[i:])
		switch r {
		case '\n', '\v', '\f', 0x1c, 0x1d, 0x1e, 0x85, 0x2028, 0x2029:
			lines = append(lines, text[start:i])
			i += size
			start = i
		case '\r':
			lines = append(lines, text[start:i])
			i += size
			if i < len(text) && text[i] == '\n' {
				i++
			}
			start = i
		default:
			i += size
		}
	}
	if start < len(text) {
		lines = append(lines, text[start:])
	}
	return lines
}

// SealedDigest is sealed_digest: the sha256 the seal records for relative, "" when none.
func SealedDigest(dir, relative string, logger *slog.Logger) string {
	text, err := readSeal(filepath.Join(dir, SealName))
	if err != nil {
		logger.Warn(fmt.Sprintf("HMI seal unreadable: %s", err))
		return ""
	}
	for _, line := range splitLines(text) {
		digest, path, found := strings.Cut(line, "  ")
		if found && path == relative && digestRE.MatchString(digest) {
			return digest
		}
	}
	return ""
}

func readSeal(path string) (string, error) {
	file, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer file.Close()
	data, err := io.ReadAll(io.LimitReader(file, sealMaxBytes+1))
	if err != nil {
		return "", err
	}
	if len(data) > sealMaxBytes {
		return "", fmt.Errorf("%s is over %d bytes", path, sealMaxBytes)
	}
	if !utf8.Valid(data) {
		return "", fmt.Errorf("%s", utf8Failure(data))
	}
	return string(data), nil
}

// HMIBuildID is hmi_build_id: the sha256 the seal records for the screens module, "" when none.
func HMIBuildID(dir string, logger *slog.Logger) string {
	return SealedDigest(dir, ClientDir+"/"+ClientModule, logger)
}

// sealedFile is a client file that matched its seal line, positioned at its start.
type sealedFile struct {
	file   *os.File
	size   int64
	digest string
}

// openSealedClientFile is read_sealed_client_file: the file when its bytes match the seal.
func openSealedClientFile(dir, name string, logger *slog.Logger) *sealedFile {
	refuse := func(reason string) *sealedFile {
		logger.Warn(fmt.Sprintf("HMI client file %s refused: %s", name, reason))
		return nil
	}
	clientDir, err := filepath.EvalSymlinks(filepath.Join(dir, ClientDir))
	if err != nil {
		return refuse("not found")
	}
	clientDir, err = filepath.Abs(clientDir)
	if err != nil {
		return refuse(err.Error())
	}
	resolved, err := filepath.EvalSymlinks(filepath.Join(clientDir, name))
	if err != nil || filepath.Dir(resolved) != clientDir || !isFile(resolved) {
		return refuse("not found")
	}
	file, err := os.Open(resolved)
	if err != nil {
		return refuse(err.Error())
	}
	hash := sha256.New()
	size, err := io.Copy(hash, file)
	if err == nil {
		_, err = file.Seek(0, io.SeekStart)
	}
	if err != nil {
		_ = file.Close()
		return refuse(err.Error())
	}
	expected := SealedDigest(dir, ClientDir+"/"+name, logger)
	if expected == "" {
		_ = file.Close()
		return refuse("not in the seal")
	}
	actual := hex.EncodeToString(hash.Sum(nil))
	if subtle.ConstantTimeCompare([]byte(actual), []byte(expected)) != 1 {
		_ = file.Close()
		return refuse("does not match the seal")
	}
	return &sealedFile{file: file, size: size, digest: actual}
}

// assets serves /hmi and /hmi/<file>.
type assets struct {
	dir    string
	tokens Tokens
	logger *slog.Logger
}

func withHeaders(w http.ResponseWriter) {
	for _, header := range securityHeaders {
		w.Header().Set(header[0], header[1])
	}
}

func reply(w http.ResponseWriter, status int, contentType, body string) {
	withHeaders(w)
	w.Header().Set("Content-Type", contentType)
	w.Header().Set("Content-Length", strconv.Itoa(len(body)))
	w.WriteHeader(status)
	_, _ = io.WriteString(w, body)
}

func notFound(w http.ResponseWriter) {
	reply(w, http.StatusNotFound, "text/plain; charset=utf-8", "Not found")
}

// redirectToIndex is werkzeug's redirect("/hmi/", 302) with the security headers.
func redirectToIndex(w http.ResponseWriter) {
	w.Header().Set("Location", "/hmi/")
	reply(w, http.StatusFound, "text/html; charset=utf-8", "<!doctype html>\n<html lang=en>\n<title>Redirecting...</title>\n"+
		"<h1>Redirecting...</h1>\n<p>You should be redirected automatically to the target URL: "+
		`<a href="/hmi/">/hmi/</a>. If not, click the link.`+"\n")
}

// accessRefusal is hmi_access_refusal: why the token may not use the HMI, "" when it may.
func accessRefusal(tokens Tokens, header string) (string, *auth.User) {
	token, missing, refusal := auth.ParseAuthorization(header)
	if missing {
		return "Missing Authorization Header", nil
	}
	if refusal != nil {
		return refusal.Message, nil
	}
	user, _, err := tokens.Verify(context.Background(), token)
	if err != nil {
		return err.Error(), nil
	}
	_, known := RoleCodes[user.Role]
	if !httpx.May(user.Role, PolicyKey) || !known {
		role := user.Role
		if role == "" {
			role = "none"
		}
		return fmt.Sprintf("role %s may not open the HMI", role), nil
	}
	return "", user
}

// isNavigation is _is_navigation: a browser loading the URL as a page.
func isNavigation(r *http.Request) bool {
	if modes, present := r.Header["Sec-Fetch-Mode"]; present {
		return len(modes) > 0 && modes[0] == "navigate"
	}
	return strings.Contains(r.Header.Get("Accept"), "text/html")
}

func (a *assets) redirect(w http.ResponseWriter, _ *http.Request) { redirectToIndex(w) }

func (a *assets) index(w http.ResponseWriter, r *http.Request) { a.serve(w, r, "index.html") }

func (a *assets) asset(w http.ResponseWriter, r *http.Request) { a.serve(w, r, r.PathValue("name")) }

// serve is hmi_asset.
func (a *assets) serve(w http.ResponseWriter, r *http.Request, name string) {
	_, suffix := splitext(name)
	mime, known := mimeTypes[suffix]
	if !assetNameRE.MatchString(name) || strings.HasPrefix(name, ".") || !known {
		notFound(w)
		return
	}
	if !Installed(a.dir) {
		if name != "index.html" {
			notFound(w)
			return
		}
		reply(w, http.StatusServiceUnavailable, "text/html; charset=utf-8", noHMIPage)
		return
	}
	if !PublicAssets[name] {
		if refusal, _ := accessRefusal(a.tokens, r.Header.Get("Authorization")); refusal != "" {
			a.logger.Warn(fmt.Sprintf("HMI client file %s refused: %s", name, refusal))
			if isNavigation(r) {
				redirectToIndex(w)
				return
			}
			reply(w, http.StatusUnauthorized, "text/plain; charset=utf-8", "Sign in to load the HMI")
			return
		}
	}
	sealed := openSealedClientFile(a.dir, name, a.logger)
	if sealed == nil {
		notFound(w)
		return
	}
	defer sealed.file.Close()
	withHeaders(w)
	w.Header().Set("Content-Type", mime)
	w.Header().Set("Content-Length", strconv.FormatInt(sealed.size, 10))
	if name == ClientModule {
		w.Header().Set(BuildHeader, sealed.digest)
	}
	w.WriteHeader(http.StatusOK)
	_, _ = io.CopyN(w, sealed.file, sealed.size)
}
