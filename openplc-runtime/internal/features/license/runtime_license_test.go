// SPDX-License-Identifier: GPL-3.0-only
// Copyright (c) 2026 Autonomy®

package license

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"testing"
)

var unsigned = base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{1}, 64))

func makeLicense(change map[string]any) map[string]any {
	data := map[string]any{
		"fmt": 1, "product": Product, "hardware_id": testID, "seats": 2, "order_id": "ord_1",
		"issued_at": "2026-10-28T12:00:00.000Z", "key_id": 0, "sig": unsigned,
	}
	for k, v := range change {
		data[k] = v
	}
	return data
}

func asBytes(t *testing.T, data any) []byte {
	t.Helper()
	raw, err := json.Marshal(data)
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

func decode(t *testing.T, raw []byte) any {
	t.Helper()
	var v any
	if err := json.Unmarshal(raw, &v); err != nil {
		t.Fatalf("%q: %v", raw, err)
	}
	return v
}

func newLicenses(t *testing.T) *Licenses {
	t.Helper()
	h := newHardwareID(t)
	return NewLicenses(filepath.Dir(h.StoredPath), h, discardLogger())
}

func onDevice(t *testing.T, l *Licenses) {
	write(t, l.HardwareID.StoredPath, testID+"\nserial "+strings.Repeat("1", 64)+"\n")
}

func TestParseAcceptsAnEdgeLicence(t *testing.T) {
	lic := ParseLicense(asBytes(t, makeLicense(nil)))
	if lic == nil || lic.HardwareID != testID || lic.OrderID != "ord_1" || lic.KeyID != 0 || len(lic.Signature) != 64 {
		t.Fatalf("licence %+v", lic)
	}
}

func TestParseRefusesOtherShapes(t *testing.T) {
	for _, change := range []map[string]any{
		{"extra": 1}, {"fmt": 2}, {"product": "com.autonomy.openplc-runtime-baremetal"}, {"hardware_id": "hw2:abc"},
		{"seats": 0}, {"seats": true}, {"seats": 1001}, {"order_id": "../escape"}, {"order_id": 7}, {"issued_at": ""},
		{"key_id": -1}, {"key_id": 256}, {"key_id": false}, {"fmt": true}, {"fmt": json.Number("1.0")}, {"sig": "short"},
		{"hardware_id": testID + "\n"}, {"order_id": "ord_1\n"}, {"sig": unsigned + "\n"}, {"fmt": json.Number("1e0")},
	} {
		if ParseLicense(asBytes(t, makeLicense(change))) != nil {
			t.Errorf("%v must be refused", change)
		}
	}
	missing := makeLicense(nil)
	delete(missing, "sig")
	if ParseLicense(asBytes(t, missing)) != nil {
		t.Error("a missing field must be refused")
	}
}

func TestParseRefusesNonObjects(t *testing.T) {
	for _, raw := range []string{"null", "[]", `"x"`, "\xff", "{", "\xef\xbb\xbf{}"} {
		if ParseLicense([]byte(raw)) != nil {
			t.Errorf("%q must be refused", raw)
		}
	}
}

func TestBytesRoundTripsAndIsCanonical(t *testing.T) {
	data := makeLicense(map[string]any{"issued_at": "2026-10-28T12:00:00.000Z é\U0001F600\"\x7f/<"})
	lic := ParseLicense(asBytes(t, data))
	if lic == nil {
		t.Fatal("licence refused")
	}
	if !reflect.DeepEqual(decode(t, lic.Bytes()), decode(t, asBytes(t, data))) {
		t.Fatalf("round trip %s", lic.Bytes())
	}
	want := `{"fmt":1,"hardware_id":"` + testID + `","issued_at":"2026-10-28T12:00:00.000Z \u00e9\ud83d\ude00\"\u007f/<",` +
		`"key_id":0,"order_id":"ord_1","product":"com.autonomy.openplc-runtime","seats":2,"sig":"` + unsigned + `"}`
	if string(lic.Bytes()) != want {
		t.Fatalf("got  %s\nwant %s", lic.Bytes(), want)
	}
	pretty := []byte(" \n" + strings.Replace(string(asBytes(t, makeLicense(nil))), `"key_id":0`, `"key_id": -0`, 1) + "\n")
	if lic := ParseLicense(pretty); lic == nil || !strings.Contains(string(lic.Bytes()), `"key_id":0`) {
		t.Fatalf("whitespace and -0 must be accepted like json.loads")
	}
}

func TestStoreKeepsALicenceUnverified(t *testing.T) {
	l := newLicenses(t)
	onDevice(t, l)
	data := makeLicense(nil)
	if result := l.Store(asBytes(t, data)); result != (StoreResult{OK: true, OrderID: "ord_1"}) {
		t.Fatalf("result %+v", result)
	}
	raw, err := os.ReadFile(l.Path)
	if err != nil || !reflect.DeepEqual(decode(t, raw), decode(t, asBytes(t, data))) {
		t.Fatalf("stored %q %v", raw, err)
	}
	info, err := os.Stat(l.Path)
	if err != nil || info.Mode().Perm() != 0o644 {
		t.Fatalf("mode %v %v", info.Mode(), err)
	}
}

func TestStoreKeepsALicenceForAnotherHardwareIDOrWithoutOne(t *testing.T) {
	l := newLicenses(t)
	if !l.Store(asBytes(t, makeLicense(map[string]any{"hardware_id": otherID}))).OK {
		t.Fatal("refused")
	}
	if _, err := os.Stat(l.Path); err != nil {
		t.Fatal(err)
	}
}

func TestStoreRefuses(t *testing.T) {
	l := newLicenses(t)
	onDevice(t, l)
	for raw, msg := range map[string]string{strings.Repeat("x", 4097): "larger than 4096", "{}": "Not an OpenPLC Runtime licence"} {
		result := l.Store([]byte(raw))
		if result.OK || result.Internal || !strings.Contains(result.Error, msg) {
			t.Errorf("result %+v", result)
		}
	}
	if _, err := os.Stat(l.Path); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("nothing must be stored")
	}
}

func TestStoreReportsAWriteFailure(t *testing.T) {
	l := newLicenses(t)
	l.Write = func(string, []byte) error { return errors.New("read-only") }
	if result := l.Store(asBytes(t, makeLicense(nil))); result.OK || !result.Internal {
		t.Fatalf("result %+v", result)
	}
}

func TestStoreReplacesThePreviousLicence(t *testing.T) {
	l := newLicenses(t)
	onDevice(t, l)
	if !l.Store(asBytes(t, makeLicense(nil))).OK {
		t.Fatal("refused")
	}
	newer := makeLicense(map[string]any{"order_id": "ord_2", "hardware_id": otherID})
	if !l.Store(asBytes(t, newer)).OK {
		t.Fatal("refused")
	}
	licenses := decode(t, asBytes(t, l.Report()["licenses"]))
	if !reflect.DeepEqual(licenses, []any{decode(t, asBytes(t, newer))}) {
		t.Fatalf("licenses %v", licenses)
	}
	entries, _ := os.ReadDir(filepath.Dir(l.Path))
	var names []string
	for _, e := range entries {
		names = append(names, e.Name())
	}
	sort.Strings(names)
	if !reflect.DeepEqual(names, []string{"hardware-id", "runtime.license"}) {
		t.Fatalf("files %v", names)
	}
}

func TestRemove(t *testing.T) {
	l := newLicenses(t)
	if removed, err := l.Remove(); removed || err != nil {
		t.Fatal("nothing to remove")
	}
	l.Store(asBytes(t, makeLicense(nil)))
	if removed, err := l.Remove(); !removed || err != nil {
		t.Fatal("the licence must be removed")
	}
	if len(l.Reported()) != 0 {
		t.Fatal("no licence after removal")
	}
	for _, content := range []string{"", "{", strings.Repeat(" ", 5000)} {
		write(t, l.Path, content)
		if removed, err := l.Remove(); removed || err != nil {
			t.Errorf("%q: removed %v", content, removed)
		}
		if _, err := os.Stat(l.Path); !errors.Is(err, os.ErrNotExist) {
			t.Error("an unusable slot is deleted too")
		}
	}
}

func TestReport(t *testing.T) {
	l := newLicenses(t)
	if got := string(asBytes(t, l.Report())); got != `{"hardwareId":null,"licenses":[]}` {
		t.Fatalf("report %s", got)
	}
	onDevice(t, l)
	l.Store(asBytes(t, makeLicense(nil)))
	want := map[string]any{"hardwareId": testID, "licenses": []any{decode(t, asBytes(t, makeLicense(nil)))}}
	if got := decode(t, asBytes(t, l.Report())); !reflect.DeepEqual(got, want) {
		t.Fatalf("report %v", got)
	}
	for _, content := range []string{"", "{", "\xff", strings.Repeat(" ", 5000)} {
		write(t, l.Path, content)
		if len(l.Reported()) != 0 {
			t.Errorf("%q must not be reported", content)
		}
	}
}

// Routes.

func serve(t *testing.T, l *Licenses, a *accounts) http.Handler {
	t.Helper()
	mux := http.NewServeMux()
	Register(mux, Deps{Auth: a.store, Logger: discardLogger(), HardwareID: l.HardwareID, Licenses: l})
	return mux
}

func call(h http.Handler, method, path, token string, body []byte) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, path, bytes.NewReader(body))
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

func TestLicenceRoutes(t *testing.T) {
	l := newLicenses(t)
	a := newAccounts(t, "admin", "engineer", "operator", "viewer")
	h := serve(t, l, a)
	onDevice(t, l)
	licence := asBytes(t, makeLicense(nil))

	if call(h, "POST", "/api/runtime-license", "", []byte("{}")).Code != 401 || call(h, "DELETE", "/api/runtime-license", "", nil).Code != 401 {
		t.Fatal("writes need a login")
	}
	if call(h, "GET", "/api/hardware-id", "", nil).Code != 401 {
		t.Fatal("the hardware ID needs a login")
	}
	for _, role := range []string{"operator", "viewer"} {
		if call(h, "POST", "/api/runtime-license", a.tokens[role], licence).Code != 403 ||
			call(h, "DELETE", "/api/runtime-license", a.tokens[role], nil).Code != 403 {
			t.Fatalf("%s must be refused", role)
		}
	}
	if got := call(h, "GET", "/api/runtime-license", "", nil).Body.String(); got != `{"hardwareId":"`+testID+`","licenses":[]}`+"\n" {
		t.Fatalf("public read %s", got)
	}

	rec := call(h, "POST", "/api/runtime-license", a.tokens["engineer"], licence)
	if rec.Code != 200 || rec.Body.String() != `{"orderId":"ord_1"}`+"\n" {
		t.Fatalf("upload %d %s", rec.Code, rec.Body)
	}
	rec = call(h, "GET", "/api/runtime-license", "", nil)
	if rec.Code != 200 || rec.Body.String() != `{"hardwareId":"`+testID+`","licenses":[`+string(ParseLicense(licence).Bytes())+"]}\n" {
		t.Fatalf("read back %s", rec.Body)
	}

	rec = call(h, "POST", "/api/runtime-license", a.tokens["admin"], asBytes(t, makeLicense(map[string]any{"seats": 0})))
	if rec.Code != 400 || !strings.Contains(rec.Body.String(), "Not an OpenPLC Runtime licence") {
		t.Fatalf("shape %d %s", rec.Code, rec.Body)
	}
	if rec := call(h, "POST", "/api/runtime-license", a.tokens["admin"], bytes.Repeat([]byte("x"), 5000)); rec.Code != 413 ||
		rec.Body.String() != `{"error":"Licence is larger than 4096 bytes"}`+"\n" {
		t.Fatalf("large %d %s", rec.Code, rec.Body)
	}
	req := httptest.NewRequest("POST", "/api/runtime-license", bytes.NewReader(bytes.Repeat([]byte("x"), 5000)))
	req.ContentLength = -1
	req.Header.Set("Authorization", "Bearer "+a.tokens["admin"])
	streamed := httptest.NewRecorder()
	h.ServeHTTP(streamed, req)
	if streamed.Code != 413 {
		t.Fatalf("streamed %d", streamed.Code)
	}

	if rec := call(h, "DELETE", "/api/runtime-license", a.tokens["admin"], nil); rec.Code != 200 || rec.Body.String() != `{"removed":true}`+"\n" {
		t.Fatalf("delete %s", rec.Body)
	}
	if rec := call(h, "DELETE", "/api/runtime-license", a.tokens["admin"], nil); rec.Body.String() != `{"removed":false}`+"\n" {
		t.Fatalf("delete again %s", rec.Body)
	}

	l.Write = func(string, []byte) error { return errors.New("full") }
	if call(h, "POST", "/api/runtime-license", a.tokens["admin"], licence).Code != 500 {
		t.Fatal("a write failure is a 500")
	}
	if err := os.Mkdir(l.Path, 0o755); err != nil {
		t.Fatal(err)
	}
	write(t, filepath.Join(l.Path, "x"), "")
	if rec := call(h, "DELETE", "/api/runtime-license", a.tokens["admin"], nil); rec.Code != 500 ||
		rec.Body.String() != `{"error":"Licence could not be removed"}`+"\n" {
		t.Fatalf("delete failure %d %s", rec.Code, rec.Body)
	}
}

func TestHardwareIDRoute(t *testing.T) {
	l := newLicenses(t)
	a := newAccounts(t, "viewer")
	h := serve(t, l, a)
	if got := call(h, "GET", "/api/hardware-id", a.tokens["viewer"], nil).Body.String(); got != `{"elements":[],"hardwareId":null}`+"\n" {
		t.Fatalf("no id %s", got)
	}
	write(t, l.HardwareID.StoredPath, testRecord)
	want := `{"elements":[{"hash":"` + strings.Repeat("1", 64) + `","kind":"serial"},{"hash":"` + strings.Repeat("2", 64) +
		`","kind":"mac"},{"hash":"` + strings.Repeat("3", 64) + `","kind":"cpu"}],"hardwareId":"` + testID + `"}` + "\n"
	if got := call(h, "GET", "/api/hardware-id", a.tokens["viewer"], nil).Body.String(); got != want {
		t.Fatalf("record %s", got)
	}
}
