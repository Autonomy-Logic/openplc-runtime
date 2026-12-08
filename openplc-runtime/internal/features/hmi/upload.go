// SPDX-License-Identifier: GPL-3.0-only
// Copyright (c) 2026 Autonomy®

package hmi

import (
	"archive/zip"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"unicode/utf8"
)

// The hmi/ folder of an upload (webserver/hmi_upload.py, docs/HMI.md "Upload artefact").
const (
	UploadDir        = "hmi"
	ManifestPath     = "hmi/manifest.json"
	SrcPrefix        = "hmi/src/"
	ClientPrefix     = "hmi/client/"
	ManifestMaxBytes = 1024
	ManifestFormat   = 2
	// StashName is where the previous HMI waits while core/generated is replaced.
	StashName = ".hmi_previous"
)

var (
	clientNameRE = regexp.MustCompile(`^[A-Za-z0-9._-]{1,64}$`)
	srcNameRE    = regexp.MustCompile(`^[A-Za-z0-9._-]{1,128}$`)
)

func isOneOf(value string, set ...string) bool {
	for _, item := range set {
		if value == item {
			return true
		}
	}
	return false
}

func isClientExtension(ext string) bool {
	return isOneOf(ext, ".html", ".js", ".css", ".wasm", ".txt", ".ttf")
}

// UploadError is HmiUploadError: the upload's hmi/ folder is not one the runtime accepts.
type UploadError struct{ msg string }

func (e *UploadError) Error() string { return e.msg }

func uploadError(format string, args ...any) *UploadError {
	return &UploadError{fmt.Sprintf(format, args...)}
}

// Action is HmiAction.
type Action string

// The HmiAction values.
const (
	ActionKeep    Action = "keep"
	ActionInstall Action = "install"
	ActionRemove  Action = "remove"
)

// Plan is HmiPlan.
type Plan struct {
	Action      Action
	SrcFiles    int
	ClientFiles int
}

// splitext is os.path.splitext on a slash-separated path.
func splitext(name string) (root, ext string) {
	base := name[strings.LastIndex(name, "/")+1:]
	dot := strings.LastIndex(base, ".")
	if dot <= 0 || strings.Trim(base[:dot], ".") == "" {
		return name, ""
	}
	cut := len(name) - len(base) + dot
	return name[:cut], name[cut:]
}

// IsClientFile is is_client_file: an allowed hmi/client/ file, lower case extensions only.
func IsClientFile(name string) bool {
	base, found := strings.CutPrefix(name, ClientPrefix)
	if !found || strings.Contains(base, "/") || !clientNameRE.MatchString(base) || base == "." || base == ".." {
		return false
	}
	_, ext := splitext(base)
	return isClientExtension(ext)
}

// ExtensionAllowed is extension_allowed: .js, .wasm and .html only as HMI client files, the
// disallowed extensions nowhere.
func ExtensionAllowed(name string, disallowed []string) bool {
	_, ext := splitext(name)
	ext = strings.ToLower(ext)
	if isOneOf(ext, ".js", ".wasm", ".html") {
		return IsClientFile(name)
	}
	return !isOneOf(ext, disallowed...)
}

func srcFileAllowed(name string) bool {
	rel := name[len(SrcPrefix):]
	if strings.Contains(rel, "/") || rel == "." || rel == ".." || !srcNameRE.MatchString(rel) {
		return false
	}
	_, ext := splitext(rel)
	return ext == ".c" || ext == ".h"
}

// ParseManifest is parse_manifest: {"format": 2} installs, {"format": 2, "remove": true} removes.
func ParseManifest(data []byte) (Action, error) {
	if len(data) > ManifestMaxBytes {
		return "", uploadError("hmi/manifest.json is too large")
	}
	if !utf8.Valid(data) {
		return "", uploadError("hmi/manifest.json is not valid JSON: %s", utf8Failure(data))
	}
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.UseNumber()
	var value any
	err := decoder.Decode(&value)
	if err == nil {
		if _, extra := decoder.Token(); !errors.Is(extra, io.EOF) {
			err = errors.New("Extra data")
		}
	}
	if err != nil {
		return "", uploadError("hmi/manifest.json is not valid JSON: %s", err)
	}
	manifest, isObject := value.(map[string]any)
	if !isObject {
		return "", uploadError("hmi/manifest.json must be an object")
	}
	format, isNumber := manifest["format"].(json.Number)
	if !isNumber || format.String() != fmt.Sprint(ManifestFormat) {
		return "", uploadError("hmi/manifest.json format must be %d: this HMI was built by an editor "+
			"this runtime does not match; build the project with an editor of the same release", ManifestFormat)
	}
	if len(manifest) == 1 {
		return ActionInstall, nil
	}
	if remove, present := manifest["remove"]; present && len(manifest) == 2 && remove == true {
		return ActionRemove, nil
	}
	return "", uploadError("hmi/manifest.json has fields format 1 does not define")
}

// utf8Failure is the message of bytes.decode("utf-8") on data that is not UTF-8.
func utf8Failure(data []byte) string {
	for i := 0; i < len(data); {
		r, size := utf8.DecodeRune(data[i:])
		if r == utf8.RuneError && size <= 1 {
			return fmt.Sprintf("'utf-8' codec can't decode byte 0x%02x in position %d", data[i], i)
		}
		i += size
	}
	return "invalid UTF-8"
}

// Classify is classify: the plan for an upload whose extracted paths are names; manifest is nil
// when the upload has no hmi/manifest.json. Directory entries are ignored.
func Classify(names []string, manifest []byte) (Plan, error) {
	var hmi []string
	hasManifest := false
	for _, name := range names {
		if (name == UploadDir || strings.HasPrefix(name, UploadDir+"/")) && !strings.HasSuffix(name, "/") {
			hmi = append(hmi, name)
			hasManifest = hasManifest || name == ManifestPath
		}
	}
	if len(hmi) == 0 {
		return Plan{Action: ActionKeep}, nil
	}
	if !hasManifest || manifest == nil {
		return Plan{}, uploadError("hmi/ has no manifest.json")
	}
	action, err := ParseManifest(manifest)
	if err != nil {
		return Plan{}, err
	}
	var others []string
	for _, name := range hmi {
		if name != ManifestPath {
			others = append(others, name)
		}
	}
	if action == ActionRemove {
		if len(others) > 0 {
			return Plan{}, uploadError("an HMI removal carries nothing but hmi/manifest.json")
		}
		return Plan{Action: ActionRemove}, nil
	}
	plan := Plan{Action: ActionInstall}
	for _, name := range others {
		switch {
		case strings.HasPrefix(name, SrcPrefix) && srcFileAllowed(name):
			plan.SrcFiles++
		case strings.HasPrefix(name, ClientPrefix) && IsClientFile(name):
			plan.ClientFiles++
		default:
			return Plan{}, uploadError("%s is not allowed in an HMI", name)
		}
	}
	if plan.SrcFiles == 0 {
		return Plan{}, uploadError("hmi/src/ has no sources")
	}
	return plan, nil
}

// Entry is one file entry of an upload with the path it is extracted to.
type Entry struct {
	File *zip.File
	Name string
}

// readBounded is zip_entry.read_entry_bounded: at most limit+1 bytes are decompressed.
func readBounded(file *zip.File, limit int64) ([]byte, error) {
	tooLarge := uploadError("hmi/manifest.json is too large")
	if file.UncompressedSize64 > uint64(limit) {
		return nil, tooLarge
	}
	rc, err := file.Open()
	if err != nil {
		return nil, err
	}
	defer rc.Close()
	data, err := io.ReadAll(io.LimitReader(rc, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > limit {
		return nil, tooLarge
	}
	return data, nil
}

// PlanFromZip is plan_from_zip: the plan for an upload, from its entries and extracted paths.
func PlanFromZip(entries []Entry) (Plan, error) {
	names := make([]string, len(entries))
	var manifest []byte
	read := false
	for i, entry := range entries {
		names[i] = entry.Name
		if entry.Name == ManifestPath && !read {
			read = true
			data, err := readBounded(entry.File, ManifestMaxBytes)
			if err != nil {
				return Plan{}, err
			}
			manifest = data
		}
	}
	return Classify(names, manifest)
}

func lexists(path string) bool {
	_, err := os.Lstat(path)
	return err == nil
}

func isRealDir(path string) bool {
	info, err := os.Lstat(path)
	return err == nil && info.IsDir()
}

// KeepPrevious is keep_previous around replace: when the upload has no hmi/, generatedDir/hmi
// survives the replacement of generatedDir; on any exit it is back unless one was extracted.
func KeepPrevious(generatedDir string, plan Plan, replace func() error) error {
	hmiDir := filepath.Join(generatedDir, UploadDir)
	absolute, err := filepath.Abs(generatedDir)
	if err != nil {
		return err
	}
	stash := filepath.Join(filepath.Dir(absolute), StashName)
	if lexists(stash) {
		if err := os.RemoveAll(stash); err != nil {
			return err
		}
	}
	stashed := false
	if plan.Action == ActionKeep && isRealDir(hmiDir) {
		if err := os.Rename(hmiDir, stash); err != nil {
			return err
		}
		stashed = true
	}
	replaced := replace()
	if stashed {
		if lexists(hmiDir) {
			if err := os.RemoveAll(stash); err != nil {
				return err
			}
		} else {
			if err := os.MkdirAll(generatedDir, 0o755); err != nil {
				return err
			}
			if err := os.Rename(stash, hmiDir); err != nil {
				return err
			}
		}
	}
	return replaced
}

// Apply is apply: a removal deletes generatedDir/hmi; every action logs its line.
func Apply(generatedDir string, plan Plan, log func(string)) error {
	hmiDir := filepath.Join(generatedDir, UploadDir)
	switch plan.Action {
	case ActionRemove:
		if lexists(hmiDir) {
			if err := os.RemoveAll(hmiDir); err != nil {
				return err
			}
		}
		log("[INFO] HMI: removed by this upload\n")
	case ActionInstall:
		log(fmt.Sprintf("[INFO] HMI: installed from upload (%d sources, %d client files)\n", plan.SrcFiles, plan.ClientFiles))
	default:
		if info, err := os.Stat(hmiDir); err == nil && info.IsDir() {
			log("[INFO] HMI: kept the installed HMI (this upload carries none)\n")
		}
	}
	return nil
}
