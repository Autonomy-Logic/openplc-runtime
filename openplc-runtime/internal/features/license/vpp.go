// SPDX-License-Identifier: GPL-3.0-only
// Copyright (c) 2026 Autonomy®

package license

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"hash/crc32"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"unicode/utf8"
)

// VPP device-licence debug function codes and status bytes (webserver/vpp_license_debug.py).
const (
	FCGetBoardID   = 0x48
	FCWriteLicense = 0x49
	FCReadLicense  = 0x4A

	StSuccess        = 0x7E
	StLicTooLarge    = 0x81
	StLicIOError     = 0x82
	StLicEmpty       = 0x83
	StLicCorrupt     = 0x84
	StLicUnsupported = 0x85

	AnchorPath     = "/proc/device-tree/serial-number"
	VPPConf        = "vpp_plugins.conf"
	LicBlobSize    = 98
	AnchorMaxBytes = 64
	licMagicLE     = 0x434C504F
	licOffCRC32    = 94
)

// AnchorStripBytes must match the strip set of the C licence verifier.
const AnchorStripBytes = "\x00\r\n "

// VPP answers the licence function codes the debug WebSocket carries.
type VPP struct {
	AnchorPath  string // AnchorPath
	ConfPath    string // vpp_plugins.conf, relative to the working directory
	RuntimeRoot string // "" means the working directory
	DataDir     string // <persistent data dir>/vpp
	Logger      *slog.Logger
	Write       func(path string, data []byte) error
}

// NewVPP is the module configuration of vpp_license_debug with VPP_DATA_DIR under dataDir.
func NewVPP(dataDir string, logger *slog.Logger) *VPP {
	return &VPP{
		AnchorPath: AnchorPath, ConfPath: VPPConf, DataDir: filepath.Join(dataDir, "vpp"),
		Logger: logger, Write: WriteFileAtomically,
	}
}

func isLicenseFC(b byte) bool { return b == FCGetBoardID || b == FCWriteLicense || b == FCReadLicense }

// IsLicenseCommand is is_license_command: the PDU's first byte is a licence function code.
func IsLicenseCommand(commandHex string) bool {
	data := bytesFromHex(commandHex)
	return len(data) > 0 && isLicenseFC(data[0])
}

// pyHexByte is int(tok, 16) limited to the bytes() range.
func pyHexByte(token string) (byte, bool) {
	s := token
	negative := false
	if s != "" && (s[0] == '+' || s[0] == '-') {
		negative = s[0] == '-'
		s = s[1:]
	}
	if len(s) >= 2 && s[0] == '0' && (s[1] == 'x' || s[1] == 'X') {
		s = s[2:]
		s = strings.TrimPrefix(s, "_")
	}
	if s == "" || s[0] == '_' || s[len(s)-1] == '_' || strings.Contains(s, "__") {
		return 0, false
	}
	value, err := strconv.ParseUint(strings.ReplaceAll(s, "_", ""), 16, 64)
	if err != nil || value > 0xff || (negative && value != 0) {
		return 0, false
	}
	return byte(value), true
}

func bytesFromHex(commandHex string) []byte {
	tokens := strings.FieldsFunc(commandHex, pyIsSpace)
	out := make([]byte, 0, len(tokens))
	for _, token := range tokens {
		b, ok := pyHexByte(token)
		if !ok {
			return nil
		}
		out = append(out, b)
	}
	return out
}

func hexFromBytes(data []byte) string {
	parts := make([]string, len(data))
	for i, b := range data {
		parts[i] = fmt.Sprintf("%02X", b)
	}
	return strings.Join(parts, " ")
}

func (v *VPP) readAnchor() []byte {
	raw, err := os.ReadFile(v.AnchorPath)
	if err != nil {
		return nil
	}
	return bytes.TrimRight(raw, AnchorStripBytes)
}

// ValidateLicenseBlob is validate_license_blob: 0 when the blob could verify, else the status byte.
func ValidateLicenseBlob(blob []byte) byte {
	if len(blob) != LicBlobSize {
		return StLicCorrupt
	}
	if binary.LittleEndian.Uint32(blob[0:4]) != licMagicLE {
		return StLicEmpty
	}
	if crc32.ChecksumIEEE(blob[:licOffCRC32]) != binary.LittleEndian.Uint32(blob[licOffCRC32:licOffCRC32+4]) {
		return StLicCorrupt
	}
	return 0
}

// DeriveLicensePath is derive_license_path: drop a trailing ".json" from a longer path, add ".license".
func DeriveLicensePath(configPath string) string {
	if configPath == "" {
		return ""
	}
	const ext = ".json"
	base := configPath
	if len(configPath) > len(ext) && strings.HasSuffix(configPath, ext) {
		base = configPath[:len(configPath)-len(ext)]
	}
	return base + ".license"
}

// realpath is os.path.realpath in its non-strict form: links of the existing prefix are resolved.
func realpath(path string) string {
	if !filepath.IsAbs(path) {
		if cwd, err := os.Getwd(); err == nil {
			path = filepath.Join(cwd, path)
		}
	}
	resolved := string(filepath.Separator)
	pending := strings.Split(filepath.Clean(path), string(filepath.Separator))
	for hops := 0; len(pending) > 0; {
		name := pending[0]
		pending = pending[1:]
		switch name {
		case "", ".":
			continue
		case "..":
			resolved = filepath.Dir(resolved)
			continue
		}
		next := filepath.Join(resolved, name)
		info, err := os.Lstat(next)
		if err != nil || info.Mode()&fs.ModeSymlink == 0 {
			resolved = next
			continue
		}
		hops++
		target, err := os.Readlink(next)
		if err != nil || hops > 40 {
			resolved = next
			continue
		}
		if filepath.IsAbs(target) {
			resolved = string(filepath.Separator)
		}
		pending = append(strings.Split(target, string(filepath.Separator)), pending...)
	}
	return resolved
}

func splitComponents(path string) []string {
	var parts []string
	for _, part := range strings.Split(path, string(filepath.Separator)) {
		if part != "" && part != "." {
			parts = append(parts, part)
		}
	}
	return parts
}

// IsInsideRoot is is_inside_root: path resolves (symlinks followed) to a location under root.
func IsInsideRoot(path, root string) bool {
	if root == "" {
		root = "."
	}
	rootParts := splitComponents(realpath(root))
	pathParts := splitComponents(realpath(path))
	if len(pathParts) < len(rootParts) {
		return false
	}
	for i, part := range rootParts {
		if pathParts[i] != part {
			return false
		}
	}
	return true
}

// ResolveLicensePath is resolve_license_path: the derived path when it stays under the runtime root
// or the persistent VPP directory, "" otherwise.
func (v *VPP) ResolveLicensePath(configPath string) string {
	path := DeriveLicensePath(configPath)
	if path == "" {
		return ""
	}
	if IsInsideRoot(path, v.RuntimeRoot) || IsInsideRoot(path, v.DataDir) {
		return path
	}
	return ""
}

// pyDecimal is int() on a base-10 string.
func pyDecimal(s string) (int64, bool) {
	s = pyStrip(s)
	digits := strings.TrimLeft(s, "+-")
	if len(s)-len(digits) > 1 || digits == "" || digits[0] == '_' || digits[len(digits)-1] == '_' || strings.Contains(digits, "__") {
		return 0, false
	}
	value, err := strconv.ParseInt(strings.ReplaceAll(s, "_", ""), 10, 64)
	return value, err == nil
}

type vppPlugin struct{ name, configPath string }

// plugins reads the entries of vpp_plugins.conf as PluginsConfiguration.from_file parses them.
func (v *VPP) plugins() []vppPlugin {
	raw, err := os.ReadFile(v.ConfPath)
	if err != nil || !utf8.Valid(raw) {
		return nil
	}
	text := strings.ReplaceAll(strings.ReplaceAll(string(raw), "\r\n", "\n"), "\r", "\n")
	var plugins []vppPlugin
	for _, line := range strings.Split(text, "\n") {
		line = pyStrip(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		parts := strings.Split(line, ",")
		if len(parts) < 4 {
			continue
		}
		if kind, ok := pyDecimal(parts[3]); !ok || (kind != 0 && kind != 1) {
			continue
		}
		plugin := vppPlugin{name: pyStrip(parts[0])}
		if len(parts) > 4 {
			plugin.configPath = pyStrip(parts[4])
		}
		plugins = append(plugins, plugin)
	}
	return plugins
}

// licensePath is _license_path: the .license sibling of the first plugin with a config_path.
func (v *VPP) licensePath() string {
	var candidates []vppPlugin
	for _, plugin := range v.plugins() {
		if plugin.configPath != "" {
			candidates = append(candidates, plugin)
		}
	}
	if len(candidates) == 0 {
		return ""
	}
	if len(candidates) > 1 {
		names := make([]string, len(candidates))
		for i, plugin := range candidates {
			names[i] = plugin.name
		}
		v.Logger.Warn(fmt.Sprintf("vpp_plugins.conf lists %d plugins with a config_path; license FCs (0x49/0x4A) act on "+
			"the FIRST one (%s). If the licensable VPP is not that one, its license lands on the wrong file and 0x4A "+
			"still reports SUCCESS while the plugin runs in demo. Install the licensable VPP alone, or first in the "+
			"list. Candidates: %v", len(candidates), candidates[0].name, names))
	}
	return v.ResolveLicensePath(candidates[0].configPath)
}

func reply(parts ...byte) string { return hexFromBytes(parts) }

// HandleLicenseCommand is handle_license_command: the reply as spaced hex, ok false when the PDU is
// not a licence function code and goes to the core.
func (v *VPP) HandleLicenseCommand(commandHex string) (string, bool) {
	data := bytesFromHex(commandHex)
	if len(data) == 0 || !isLicenseFC(data[0]) {
		return "", false
	}
	fc := data[0]
	switch fc {
	case FCGetBoardID:
		anchor := v.readAnchor()
		if len(anchor) == 0 {
			return reply(fc, StLicUnsupported), true
		}
		if len(anchor) > AnchorMaxBytes {
			v.Logger.Error(fmt.Sprintf("Anchor at %s is %d bytes after normalization, over the %d-byte ceiling the "+
				"license verifier reads; refusing 0x48 rather than returning bytes that derive a device_id the "+
				"verifier cannot reproduce.", v.AnchorPath, len(anchor), AnchorMaxBytes))
			return reply(fc, StLicTooLarge), true
		}
		return hexFromBytes(append([]byte{fc, StSuccess, byte(len(anchor))}, anchor...)), true
	case FCReadLicense:
		path := v.licensePath()
		if path == "" {
			return reply(fc, StLicEmpty), true
		}
		if _, err := os.Stat(path); err != nil {
			return reply(fc, StLicEmpty), true
		}
		blob, err := os.ReadFile(path)
		if err != nil {
			v.Logger.Error(fmt.Sprintf("0x4A could not read %s: %v", path, err))
			return reply(fc, StLicIOError), true
		}
		if bad := ValidateLicenseBlob(blob); bad != 0 {
			v.Logger.Warn(fmt.Sprintf("0x4A: license at %s failed validation (%d bytes) -> status 0x%02X", path, len(blob), bad))
			return reply(fc, bad), true
		}
		return hexFromBytes(append([]byte{fc, StSuccess, byte(LicBlobSize >> 8), byte(LicBlobSize & 0xff)}, blob...)), true
	default:
		if len(data) < 3 {
			return reply(fc, StLicCorrupt), true
		}
		length := int(data[1])<<8 | int(data[2])
		blob := data[3:min(len(data), 3+length)]
		if len(blob) != length {
			return reply(fc, StLicCorrupt), true
		}
		if bad := ValidateLicenseBlob(blob); bad != 0 {
			v.Logger.Warn(fmt.Sprintf("0x49 refused a %d-byte blob that does not validate -> status 0x%02X", len(blob), bad))
			return reply(fc, bad), true
		}
		path := v.licensePath()
		if path == "" {
			return reply(fc, StLicUnsupported), true
		}
		if err := v.Write(path, blob); err != nil {
			v.Logger.Error(fmt.Sprintf("0x49 could not write %s: %v", path, err))
			return reply(fc, StLicIOError), true
		}
		return reply(fc, StSuccess), true
	}
}
