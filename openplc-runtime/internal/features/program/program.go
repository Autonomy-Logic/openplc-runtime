// SPDX-License-Identifier: GPL-3.0-only
// Copyright (c) 2026 Autonomy®

// Package program is the program upload and build of the runtime REST server: plcapp_management.py,
// the upload-file and plugin-command handlers of app.py, project_snapshot.py, retain_config.py,
// image_config.py, plugin_config_model.py and zip_entry.py.
package program

import (
	"archive/zip"
	"log/slog"
	"path/filepath"
	"sync"
	"time"
)

// Runtime is the part of runtimemanager.RuntimeManager the upload and build use.
type Runtime interface {
	// StopPLC is stop_plc: the reply line of STOP.
	StopPLC() string
	// StatusPLC is status_plc: the reply line of STATUS, "" when the runtime gave none.
	StatusPLC() string
	// ResetCrashTracking is reset_crash_tracking.
	ResetCrashTracking()
	// SendPluginCommand is send_plugin_command(plugin, command_json): the JSON value to answer with.
	SendPluginCommand(plugin, commandJSON string) any
}

// EtherDOG is the part of etherdog_manager.EtherDogManager the upload uses.
type EtherDOG interface {
	// ApplyBusconfig is apply_busconfig: source is the uploaded ethercat_busconfig.json, "" for None.
	ApplyBusconfig(source string) error
}

// ExtractedEntry is one file entry of an upload with the path safe_extract gives it.
type ExtractedEntry struct {
	File     *zip.File
	Original string // ZipInfo.filename
	Name     string // the extracted path, relative to core/generated
}

// HMI is the hmi/ folder handling of an upload (webserver/hmi_upload.py).
type HMI interface {
	// ExtensionAllowed is hmi_upload.extension_allowed for one extracted path.
	ExtensionAllowed(name string, disallowed []string) bool
	// Check is hmi_upload.plan_from_zip; an error is an HmiUploadError, answered as "HMI: <error>".
	Check(entries []ExtractedEntry) (HMIPlan, error)
}

// HMIPlan is the hmi_upload.HmiPlan of one upload.
type HMIPlan interface {
	// Keep is hmi_upload.keep_previous around replace, which wipes and re-extracts generatedDir.
	Keep(generatedDir string, replace func() error) error
	// Install is hmi_upload.apply.
	Install(generatedDir string, log func(string)) error
}

// Config holds the paths config.py and the modules derive, and the collaborators.
type Config struct {
	// Root is the runtime root, the working directory of the Python server ("." in production).
	Root string
	// PersistentDataDir is config.PERSISTENT_DATA_DIR.
	PersistentDataDir string
	Runtime           Runtime
	EtherDOG          EtherDOG
	HMI               HMI
	Logger            *slog.Logger
}

// Limits of plcapp_management.py, app.py and project_snapshot.py.
const (
	MaxFileSize       int64 = 128 << 20
	MaxTotalSize      int64 = 512 << 20
	ExtractChunkSize        = 1 << 20
	MaxCompression          = 1000
	EtherCATMaxBytes  int64 = 16 << 20
	MaxSnapshotBytes  int64 = 100 << 20
	MaxContentLength        = MaxFileSize + MaxSnapshotBytes + 8<<20
	maxFormMemorySize       = 500_000
	maxFormParts            = 1000
	plcStopTimeout          = 30 * time.Second
	idleAfterStop           = 30 * time.Second
	generatedRel            = "core/generated"
)

// DisallowedExt is plcapp_management.DISALLOWED_EXT.
var DisallowedExt = []string{".exe", ".dll", ".sh", ".bat", ".js", ".vbs", ".scr", ".wasm", ".html"}

// Program owns the build state, the upload lock and the stored project snapshot.
type Program struct {
	cfg       Config
	root      string // absolute Root
	logger    *slog.Logger
	State     *BuildState
	Snapshots *Snapshots

	uploadLock sync.Mutex

	// Limits the tests shorten.
	maxFileSize      int64
	maxTotalSize     int64
	etherCATMaxBytes int64
	stopTimeout      time.Duration
	idleTimeout      time.Duration
	poll             time.Duration
	shell            string
	compileDone      func()
}

// New builds the program area from cfg.
func New(cfg Config) (*Program, error) {
	if cfg.Root == "" {
		cfg.Root = "."
	}
	root, err := filepath.Abs(cfg.Root)
	if err != nil {
		return nil, err
	}
	logger := cfg.Logger
	if logger == nil {
		logger = slog.Default()
	}
	return &Program{
		cfg: cfg, root: root, logger: logger,
		State:            NewBuildState(),
		Snapshots:        NewSnapshots(filepath.Join(cfg.PersistentDataDir, "project_snapshot"), logger),
		maxFileSize:      MaxFileSize,
		maxTotalSize:     MaxTotalSize,
		etherCATMaxBytes: EtherCATMaxBytes,
		stopTimeout:      plcStopTimeout,
		idleTimeout:      idleAfterStop,
		poll:             100 * time.Millisecond,
		shell:            "bash",
	}, nil
}

// at resolves a path the Python code gives relative to its working directory.
func (p *Program) at(path string) string {
	if filepath.IsAbs(path) {
		return path
	}
	return filepath.Join(p.cfg.Root, path)
}

// vppDataDir is config.VPP_DATA_DIR.
func (p *Program) vppDataDir() string {
	return filepath.Join(p.cfg.PersistentDataDir, "vpp")
}

// retainConfPath is retain_config.RETAIN_CONF_PATH.
func (p *Program) retainConfPath() string { return filepath.Join(p.root, "retain.conf") }

// imageConfPath is image_config.IMAGE_CONF_PATH.
func (p *Program) imageConfPath() string { return filepath.Join(p.root, "image.conf") }

// defaultRetainPath is retain_config.DEFAULT_RETAIN_PATH.
func (p *Program) defaultRetainPath() string {
	return filepath.Join(p.cfg.PersistentDataDir, "retain.bin")
}
