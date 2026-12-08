// SPDX-License-Identifier: GPL-3.0-only
// Copyright (c) 2026 Autonomy®

package license

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"unicode/utf8"
)

// Constants of webserver/runtime_license.py.
const (
	Product         = "com.autonomy.openplc-runtime"
	Format          = 1
	MaxSeats        = 1000
	MaxLicenseBytes = 4096
	MaxKeyID        = 255
)

var (
	licenseHardwareIDPattern = regexp.MustCompile(`^hw2:[0-9a-f]{64}$`)
	orderIDPattern           = regexp.MustCompile(`^[A-Za-z0-9_-]{1,64}$`)
	sigPattern               = regexp.MustCompile(`^[A-Za-z0-9+/]{86}==$`)
	licenseFields            = []string{"fmt", "product", "hardware_id", "seats", "order_id", "issued_at", "key_id", "sig"}
)

// RuntimeLicense is one licence file, with the fields the signature covers kept as issued.
type RuntimeLicense struct {
	HardwareID string
	OrderID    string
	KeyID      int64
	Seats      int64
	IssuedAt   string
	Signature  []byte
}

// Bytes is RuntimeLicense.to_bytes: keys sorted, no whitespace, ASCII only, as json.dumps writes it.
func (l *RuntimeLicense) Bytes() []byte {
	var b strings.Builder
	b.WriteString(`{"fmt":` + strconv.Itoa(Format) + `,"hardware_id":`)
	pyJSONString(&b, l.HardwareID)
	b.WriteString(`,"issued_at":`)
	pyJSONString(&b, l.IssuedAt)
	b.WriteString(`,"key_id":` + strconv.FormatInt(l.KeyID, 10) + `,"order_id":`)
	pyJSONString(&b, l.OrderID)
	b.WriteString(`,"product":`)
	pyJSONString(&b, Product)
	b.WriteString(`,"seats":` + strconv.FormatInt(l.Seats, 10) + `,"sig":`)
	pyJSONString(&b, base64.StdEncoding.EncodeToString(l.Signature))
	b.WriteByte('}')
	return []byte(b.String())
}

// pyInt reads a JSON integer as Python's json module types it: no fraction, no exponent.
func pyInt(raw json.RawMessage) (int64, bool) {
	text := string(bytes.TrimSpace(raw))
	if text == "" || strings.ContainsAny(text, ".eE") || (text[0] != '-' && (text[0] < '0' || text[0] > '9')) {
		return 0, false
	}
	value, err := strconv.ParseInt(text, 10, 64)
	return value, err == nil
}

func pyString(raw json.RawMessage) (string, bool) {
	if len(raw) == 0 || raw[0] != '"' {
		return "", false
	}
	var s string
	if err := json.Unmarshal(raw, &s); err != nil {
		return "", false
	}
	return s, true
}

// ParseLicense is parse_license_bytes: nil unless raw is UTF-8 JSON with exactly the licence shape.
func ParseLicense(raw []byte) *RuntimeLicense {
	if !utf8.Valid(raw) {
		return nil
	}
	var data map[string]json.RawMessage
	if json.Unmarshal(raw, &data) != nil || len(data) != len(licenseFields) {
		return nil
	}
	for _, field := range licenseFields {
		if _, ok := data[field]; !ok {
			return nil
		}
	}
	if format, ok := pyInt(data["fmt"]); !ok || format != Format {
		return nil
	}
	if product, ok := pyString(data["product"]); !ok || product != Product {
		return nil
	}
	hardwareID, ok := pyString(data["hardware_id"])
	if !ok || !licenseHardwareIDPattern.MatchString(hardwareID) {
		return nil
	}
	seats, ok := pyInt(data["seats"])
	if !ok || seats < 1 || seats > MaxSeats {
		return nil
	}
	orderID, ok := pyString(data["order_id"])
	if !ok || !orderIDPattern.MatchString(orderID) {
		return nil
	}
	issuedAt, ok := pyString(data["issued_at"])
	if !ok || issuedAt == "" {
		return nil
	}
	keyID, ok := pyInt(data["key_id"])
	if !ok || keyID < 0 || keyID > MaxKeyID {
		return nil
	}
	sig, ok := pyString(data["sig"])
	if !ok || !sigPattern.MatchString(sig) {
		return nil
	}
	signature, err := base64.StdEncoding.DecodeString(sig)
	if err != nil {
		return nil
	}
	return &RuntimeLicense{
		HardwareID: hardwareID, OrderID: orderID, KeyID: keyID, Seats: seats, IssuedAt: issuedAt, Signature: signature,
	}
}

// StoreResult is runtime_license.StoreResult.
type StoreResult struct {
	OK       bool
	Error    string
	OrderID  string
	Internal bool
}

// Licenses stores the one runtime licence (runtime.license in the persistent data directory).
type Licenses struct {
	Path       string
	HardwareID *HardwareID
	Logger     *slog.Logger
	Write      func(path string, data []byte) error
}

// NewLicenses keeps the licence in dataDir/runtime.license.
func NewLicenses(dataDir string, hardwareID *HardwareID, logger *slog.Logger) *Licenses {
	return &Licenses{
		Path: filepath.Join(dataDir, "runtime.license"), HardwareID: hardwareID, Logger: logger, Write: WriteFileAtomically,
	}
}

// TooLargeMessage is the refusal for a body over MaxLicenseBytes.
func TooLargeMessage() string { return fmt.Sprintf("Licence is larger than %d bytes", MaxLicenseBytes) }

// Store is runtime_license.store: replace the stored licence; only its shape is checked.
func (l *Licenses) Store(raw []byte) StoreResult {
	if len(raw) > MaxLicenseBytes {
		return StoreResult{Error: TooLargeMessage()}
	}
	lic := ParseLicense(raw)
	if lic == nil {
		return StoreResult{Error: "Not an OpenPLC Runtime licence"}
	}
	if err := l.Write(l.Path, lic.Bytes()); err != nil {
		l.Logger.Error("Could not store runtime licence "+lic.OrderID, "err", err)
		return StoreResult{Error: "Licence could not be stored", Internal: true}
	}
	l.Logger.Info("Stored runtime licence " + lic.OrderID + " for " + lic.HardwareID)
	return StoreResult{OK: true, OrderID: lic.OrderID}
}

// Remove is runtime_license.remove: delete the file; true only when it held a licence.
func (l *Licenses) Remove() (bool, error) {
	held := len(l.Reported()) > 0
	if err := os.Remove(l.Path); err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return false, nil
		}
		return false, err
	}
	if held {
		l.Logger.Info("Removed the stored runtime licence")
	}
	return held, nil
}

func readSmall(path string, limit int64) []byte {
	handle, err := os.Open(path)
	if err != nil {
		return nil
	}
	defer handle.Close()
	raw, err := io.ReadAll(io.LimitReader(handle, limit+1))
	if err != nil || int64(len(raw)) > limit {
		return nil
	}
	return raw
}

// Reported is reported_licenses: the stored licence when it has the licence shape.
func (l *Licenses) Reported() []*RuntimeLicense {
	raw := readSmall(l.Path, MaxLicenseBytes)
	if len(raw) == 0 {
		return nil
	}
	if lic := ParseLicense(raw); lic != nil {
		return []*RuntimeLicense{lic}
	}
	return nil
}

// Report is runtime_license.report, the GET /api/runtime-license body.
func (l *Licenses) Report() map[string]any {
	var hardwareID any
	if record := l.HardwareID.Current(); record != nil {
		hardwareID = record.Value
	}
	licenses := []json.RawMessage{}
	for _, lic := range l.Reported() {
		licenses = append(licenses, lic.Bytes())
	}
	return map[string]any{"hardwareId": hardwareID, "licenses": licenses}
}
