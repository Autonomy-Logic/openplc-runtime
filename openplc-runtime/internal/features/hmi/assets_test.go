// SPDX-License-Identifier: GPL-3.0-only
// Copyright (c) 2026 Autonomy®

package hmi

import (
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Autonomy-Logic/openplc-runtime/openplc-runtime/internal/socketio"
)

var securityHeaderValues = map[string]string{
	"Content-Security-Policy": "default-src 'self'; script-src 'self' 'wasm-unsafe-eval'; connect-src 'self'; " +
		"img-src 'self' data:; style-src 'self'; frame-ancestors 'none'; base-uri 'none'; form-action 'self'",
	"X-Content-Type-Options": "nosniff",
	"Cache-Control":          "no-store",
	"Referrer-Policy":        "no-referrer",
}

var public = map[string][]byte{
	"index.html": []byte("<!doctype html>"), "hmi.css": []byte("body{}"), "hmi-client.js": []byte("0"),
	"socket.io.min.js": []byte("0"), "socket.io-LICENSE.txt": []byte("MIT"), "fonts-LICENSE.txt": []byte("OFL"),
}

func withWasm(extra map[string][]byte) map[string][]byte {
	out := map[string][]byte{"hmi.wasm": wasm}
	for k, v := range public {
		out[k] = v
	}
	for k, v := range extra {
		out[k] = v
	}
	return out
}

type site struct {
	t        *testing.T
	dir      string
	base     string
	accounts *accounts
	logs     *logs
	proxy    *Proxy
	sockPath string
}

func newSite(t *testing.T) *site {
	t.Helper()
	captured := &logs{}
	s := &site{t: t, dir: filepath.Join(t.TempDir(), "hmi"), accounts: newAccounts(t), logs: captured, sockPath: socketPath(t)}
	mux := http.NewServeMux()
	sio := socketio.NewServer(socketio.FlaskConfig())
	sio.Mount(mux)
	s.proxy = Register(mux, Deps{SocketIO: sio, Tokens: s.accounts.store, Dir: s.dir, SocketPath: s.sockPath,
		Logger: slog.New(captured), Timing: Timing{Retry: 20 * time.Millisecond, AckTimeout: 50 * time.Millisecond, Reverify: time.Hour}})
	server := httptest.NewServer(mux)
	t.Cleanup(func() {
		s.proxy.Shutdown()
		sio.Close()
		server.Close()
	})
	s.base = server.URL
	return s
}

func (s *site) get(path string, header map[string]string) (*http.Response, string) {
	s.t.Helper()
	req, err := http.NewRequest(http.MethodGet, s.base+path, nil)
	if err != nil {
		s.t.Fatal(err)
	}
	for k, v := range header {
		req.Header.Set(k, v)
	}
	client := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	res, err := client.Do(req)
	if err != nil {
		s.t.Fatal(err)
	}
	defer res.Body.Close()
	body, err := io.ReadAll(res.Body)
	if err != nil {
		s.t.Fatal(err)
	}
	return res, string(body)
}

func bearer(token string) map[string]string {
	return map[string]string{"Authorization": "Bearer " + token}
}

func hasSecurityHeaders(t *testing.T, res *http.Response) {
	t.Helper()
	for name, value := range securityHeaderValues {
		if res.Header.Get(name) != value {
			t.Errorf("%s: %q", name, res.Header.Get(name))
		}
	}
}

func TestHMIRedirectsToTheClientFolder(t *testing.T) {
	s := newSite(t)
	res, body := s.get("/hmi", nil)
	if res.StatusCode != 302 || res.Header.Get("Location") != "/hmi/" || !strings.Contains(body, `<a href="/hmi/">/hmi/</a>`) {
		t.Fatalf("%d %q %q", res.StatusCode, res.Header.Get("Location"), body)
	}
	hasSecurityHeaders(t, res)
}

func TestIndexIsServedWithTheSecurityHeaders(t *testing.T) {
	s := newSite(t)
	install(t, s.dir, nil, nil, true)
	res, body := s.get("/hmi/", nil)
	if res.StatusCode != 200 || body != "<!doctype html><title>hmi</title>" || res.Header.Get("Content-Type") != "text/html; charset=utf-8" {
		t.Fatalf("%d %q", res.StatusCode, body)
	}
	hasSecurityHeaders(t, res)
}

func TestEachAllowedTypeIsServedWithItsMimeType(t *testing.T) {
	cases := map[string]string{
		"app.js": "text/javascript; charset=utf-8", "style.css": "text/css; charset=utf-8",
		"raster.wasm": "application/wasm", "licenses.txt": "text/plain; charset=utf-8",
		"font-1.ttf": "font/ttf", "index.html": "text/html; charset=utf-8",
	}
	for name, ctype := range cases {
		s := newSite(t)
		install(t, s.dir, map[string][]byte{name: []byte("body")}, nil, true)
		res, body := s.get("/hmi/"+name, bearer(s.accounts.tokens["admin"]))
		if res.StatusCode != 200 || res.Header.Get("Content-Type") != ctype || body != "body" {
			t.Errorf("%s: %d %q %q", name, res.StatusCode, res.Header.Get("Content-Type"), body)
		}
	}
}

func TestNamesOutsideTheWhitelistAreNotFound(t *testing.T) {
	s := newSite(t)
	install(t, s.dir, map[string][]byte{"app.js": []byte("x"), "evil.php": []byte("x"), "noext": []byte("x")}, nil, true)
	for _, path := range []string{
		"/hmi/evil.php", "/hmi/.hidden.js", "/hmi/noext", "/hmi/a%20b.js", "/hmi/" + strings.Repeat("a", 62) + ".js",
		"/hmi/sub/app.js", "/hmi/..%2Fhmi.seal", "/hmi/missing.js",
	} {
		res, _ := s.get(path, bearer(s.accounts.tokens["admin"]))
		if res.StatusCode != 404 {
			t.Errorf("%s: %d", path, res.StatusCode)
		}
		if csp := res.Header.Get("Content-Security-Policy"); csp != "" && csp != securityHeaderValues["Content-Security-Policy"] {
			t.Errorf("%s: csp %q", path, csp)
		}
	}
}

func TestAFileThatDoesNotMatchTheSealIsRefusedAndLogged(t *testing.T) {
	s := newSite(t)
	install(t, s.dir, map[string][]byte{"index.html": []byte("good"), "hmi-client.js": []byte("good")}, nil, true)
	if err := os.WriteFile(filepath.Join(s.dir, "client", "hmi-client.js"), []byte("tampered"), 0o644); err != nil {
		t.Fatal(err)
	}
	if res, _ := s.get("/hmi/hmi-client.js", nil); res.StatusCode != 404 {
		t.Fatalf("tampered file served: %d", res.StatusCode)
	}
	if !s.logs.has("does not match the seal") {
		t.Fatal("not logged")
	}
	if res, _ := s.get("/hmi/", nil); res.StatusCode != 200 {
		t.Fatal("index refused")
	}
}

func TestAFileMissingFromTheSealIsRefusedAndLogged(t *testing.T) {
	s := newSite(t)
	install(t, s.dir, map[string][]byte{"index.html": []byte("good")}, nil, true)
	if err := os.WriteFile(filepath.Join(s.dir, "client", "extra.js"), []byte("unsealed"), 0o644); err != nil {
		t.Fatal(err)
	}
	if res, _ := s.get("/hmi/extra.js", bearer(s.accounts.tokens["admin"])); res.StatusCode != 404 || !s.logs.has("not in the seal") {
		t.Fatalf("%d", res.StatusCode)
	}
}

func TestMalformedSealLinesSealNothing(t *testing.T) {
	s := newSite(t)
	d := digest([]byte("x"))
	install(t, s.dir, map[string][]byte{"a.js": []byte("x"), "b.js": []byte("x"), "c.js": []byte("x")},
		[]string{d + " client/a.js", strings.ToUpper(d) + "  client/b.js", d + "  c.js"}, true)
	for _, name := range []string{"a.js", "b.js", "c.js"} {
		if res, _ := s.get("/hmi/"+name, bearer(s.accounts.tokens["admin"])); res.StatusCode != 404 {
			t.Errorf("%s: %d", name, res.StatusCode)
		}
	}
}

func TestAnUnreadableSealRefusesEveryFile(t *testing.T) {
	s := newSite(t)
	install(t, s.dir, map[string][]byte{"index.html": []byte("x")}, nil, true)
	if err := os.WriteFile(filepath.Join(s.dir, SealName), []byte("\xff\xfe"), 0o644); err != nil {
		t.Fatal(err)
	}
	if res, _ := s.get("/hmi/", nil); res.StatusCode != 404 || !s.logs.has("seal unreadable") {
		t.Fatalf("%d", res.StatusCode)
	}
}

func TestASymlinkOutOfTheClientFolderIsRefused(t *testing.T) {
	s := newSite(t)
	outside := filepath.Join(t.TempDir(), "secret.txt")
	if err := os.WriteFile(outside, []byte("secret"), 0o644); err != nil {
		t.Fatal(err)
	}
	install(t, s.dir, map[string][]byte{"index.html": []byte("x")}, nil, true)
	if err := os.Symlink(outside, filepath.Join(s.dir, "client", "secret.txt")); err != nil {
		t.Fatal(err)
	}
	if res, _ := s.get("/hmi/secret.txt", bearer(s.accounts.tokens["admin"])); res.StatusCode != 404 {
		t.Fatalf("%d", res.StatusCode)
	}
}

func TestWithoutAnInstalledHMITheIndexIsASelfRefreshingNotice(t *testing.T) {
	for _, missing := range []string{"plugin", "seal"} {
		s := newSite(t)
		install(t, s.dir, nil, nil, missing != "plugin")
		if missing == "seal" {
			if err := os.Remove(filepath.Join(s.dir, SealName)); err != nil {
				t.Fatal(err)
			}
		}
		res, body := s.get("/hmi/", nil)
		if res.StatusCode != 503 || !strings.Contains(body, "No HMI installed") || !strings.Contains(body, "http-equiv=refresh") {
			t.Fatalf("%s: %d %q", missing, res.StatusCode, body)
		}
		hasSecurityHeaders(t, res)
		if res, _ := s.get("/hmi/app.js", nil); res.StatusCode != 404 {
			t.Fatalf("%s: app.js %d", missing, res.StatusCode)
		}
	}
}

func TestTheSignInPageAndItsStaticFilesNeedNoAccount(t *testing.T) {
	s := newSite(t)
	install(t, s.dir, withWasm(nil), nil, true)
	if res, _ := s.get("/hmi/", nil); res.StatusCode != 200 {
		t.Fatal("index refused")
	}
	for name, body := range public {
		if res, got := s.get("/hmi/"+name, nil); res.StatusCode != 200 || got != string(body) {
			t.Errorf("%s: %d", name, res.StatusCode)
		}
	}
	if len(PublicAssets) != len(public) {
		t.Fatal("public assets differ")
	}
}

func TestTheScreensModuleNeedsATokenThatMayOpenTheHMI(t *testing.T) {
	s := newSite(t)
	install(t, s.dir, withWasm(map[string][]byte{"other.wasm": []byte("x")}), nil, true)
	for _, role := range roles {
		res, body := s.get("/hmi/hmi.wasm", bearer(s.accounts.tokens[role]))
		if res.StatusCode != 200 || body != string(wasm) || res.Header.Get("Content-Type") != "application/wasm" || res.Header.Get("Cache-Control") != "no-store" {
			t.Errorf("%s: %d", role, res.StatusCode)
		}
	}
	for _, header := range []map[string]string{nil, bearer(""), bearer("garbage"), bearer(s.accounts.expired(s.accounts.tokens["operator"]))} {
		res, body := s.get("/hmi/hmi.wasm", header)
		if res.StatusCode != 401 || body == string(wasm) || res.Header.Get("Cache-Control") != "no-store" || body != "Sign in to load the HMI" {
			t.Errorf("%v: %d", header, res.StatusCode)
		}
	}
	if res, _ := s.get("/hmi/other.wasm", nil); res.StatusCode != 401 {
		t.Fatal("other.wasm served")
	}
	if !s.logs.has("HMI client file hmi.wasm refused") {
		t.Fatal("not logged")
	}
}

func TestTheScreensModuleCarriesItsBuildID(t *testing.T) {
	s := newSite(t)
	install(t, s.dir, withWasm(nil), nil, true)
	res, _ := s.get("/hmi/hmi.wasm", bearer(s.accounts.tokens["operator"]))
	if res.StatusCode != 200 || res.Header.Get(BuildHeader) != build || HMIBuildID(s.dir, quiet()) != build {
		t.Fatalf("%d %q", res.StatusCode, res.Header.Get(BuildHeader))
	}
	if res, _ := s.get("/hmi/hmi-client.js", nil); res.Header.Get(BuildHeader) != "" {
		t.Fatal("build header on another file")
	}
}

func TestTheScreensModuleIsRefusedAfterSignOutAndAccountChanges(t *testing.T) {
	s := newSite(t)
	install(t, s.dir, withWasm(nil), nil, true)
	tokens := s.accounts.tokens
	if res, _ := s.get("/hmi/hmi.wasm", bearer(tokens["viewer"])); res.StatusCode != 200 {
		t.Fatal("viewer refused")
	}
	s.accounts.logout(tokens["viewer"])
	if res, _ := s.get("/hmi/hmi.wasm", bearer(tokens["viewer"])); res.StatusCode != 401 {
		t.Fatal("served after sign-out")
	}
	s.accounts.setRole("operator", "user")
	if res, _ := s.get("/hmi/hmi.wasm", bearer(tokens["operator"])); res.StatusCode != 401 {
		t.Fatal("served to role user")
	}
	s.accounts.remove("engineer")
	if res, _ := s.get("/hmi/hmi.wasm", bearer(tokens["engineer"])); res.StatusCode != 401 {
		t.Fatal("served to a deleted account")
	}
}

func TestAPageLoadOfTheScreensModuleWithoutATokenGoesToTheSignInPage(t *testing.T) {
	s := newSite(t)
	install(t, s.dir, withWasm(nil), nil, true)
	for _, header := range []map[string]string{
		{"Sec-Fetch-Mode": "navigate", "Accept": "text/html"},
		{"Accept": "text/html,application/xhtml+xml"},
	} {
		res, body := s.get("/hmi/hmi.wasm", header)
		if res.StatusCode != 302 || res.Header.Get("Location") != "/hmi/" || body == string(wasm) {
			t.Errorf("%v: %d", header, res.StatusCode)
		}
	}
	if res, _ := s.get("/hmi/hmi.wasm", map[string]string{"Sec-Fetch-Mode": "cors", "Accept": "text/html"}); res.StatusCode != 401 {
		t.Fatalf("fetch: %d", res.StatusCode)
	}
}
