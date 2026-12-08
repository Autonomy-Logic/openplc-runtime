// SPDX-License-Identifier: GPL-3.0-only
// Copyright (c) 2026 Autonomy®

package program

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"
)

// Versions named by the legacy EtherCAT refusal of app.py.
const (
	EtherDOGMinRuntimeVersion = "4.3.0"
	EtherDOGMinEditorVersion  = "4.3.2"
)

func uploadReply(fail string, status BuildStatus) map[string]string {
	return map[string]string{"UploadFileFail": fail, "CompilationStatus": string(status)}
}

// Upload is app.handle_upload_file: one upload at a time, checked, extracted and compiled in the
// background. A returned error is one Python lets reach the dispatcher (a 500 with {"error": ...}).
func (p *Program) Upload(source FormSource) (map[string]string, error) {
	if !p.uploadLock.TryLock() {
		return uploadReply("Another upload is in progress, please wait", p.State.Status()), nil
	}
	defer p.uploadLock.Unlock()
	return p.upload(source)
}

func (p *Program) upload(source FormSource) (map[string]string, error) {
	state := p.State
	if state.Status() == StatusCompiling {
		return uploadReply("Runtime is compiling another program, please wait", StatusCompiling), nil
	}
	state.Clear()
	form, err := source()
	if err != nil {
		return nil, err
	}
	if form.File == nil {
		state.SetStatus(StatusFailed)
		return uploadReply("No file part in the request", StatusFailed), nil
	}
	if form.File.Declared > MaxFileSize {
		state.SetStatus(StatusFailed)
		return uploadReply(fmt.Sprintf("File is too large (limit %d MB)", MaxFileSize/mb), StatusFailed), nil
	}
	reply, err := p.uploadChecked(form)
	if err == nil {
		return reply, nil
	}
	state.SetStatus(StatusFailed)
	if isOSError(err) {
		state.Log("[ERROR] File system error: " + pyOSError(err))
		return uploadReply("File system error: "+pyOSError(err), StatusFailed), nil
	}
	state.Log("[ERROR] Unexpected error: " + err.Error())
	return uploadReply("Unexpected error: "+err.Error(), StatusFailed), nil
}

func (p *Program) uploadChecked(form *Form) (map[string]string, error) {
	state := p.State
	state.SetStatus(StatusUnzipping)
	zipFile, err := os.Open(form.File.Path)
	if err != nil {
		return nil, err
	}
	defer zipFile.Close()
	info, err := zipFile.Stat()
	if err != nil {
		return nil, err
	}
	safe, archive := p.AnalyzeZip(zipFile, info.Size())
	if !safe {
		state.SetStatus(StatusFailed)
		reasons := append([]string{"Uploaded ZIP file failed safety checks"}, state.Refusals()...)
		return uploadReply(strings.Join(reasons, "; "), StatusFailed), nil
	}
	extracted := ExtractedNames(archive.Entries)
	plan, err := p.cfg.HMI.Check(extracted)
	if err != nil {
		state.SetStatus(StatusFailed)
		state.Log("[ERROR] HMI: " + err.Error() + "\n")
		return uploadReply("HMI: "+err.Error(), StatusFailed), nil
	}
	legacy, err := p.uploadHasLegacyEtherCAT(archive)
	var tooLarge *EntryTooLargeError
	if errors.As(err, &tooLarge) {
		state.SetStatus(StatusFailed)
		state.Log("[ERROR] " + err.Error() + "\n")
		return uploadReply(err.Error(), StatusFailed), nil
	}
	if legacy {
		state.SetStatus(StatusFailed)
		return uploadReply(fmt.Sprintf("This program was built with an Editor that writes the old EtherCAT "+
			"configuration (conf/ethercat.json), which runtime %s and newer no longer read. Rebuild it with "+
			"OpenPLC Editor %s or newer.", EtherDOGMinRuntimeVersion, EtherDOGMinEditorVersion), StatusFailed), nil
	}
	stopped, wasRunning := p.EnsurePLCStopped(p.stopTimeout)
	if !stopped {
		state.SetStatus(StatusFailed)
		return uploadReply("The running PLC could not be stopped; upload cancelled", StatusFailed), nil
	}
	if wasRunning {
		state.Log("[WARNING] The PLC was running; stopped it before the upload\n")
	}
	p.Snapshots.Clear()

	generated := p.at(generatedRel)
	err = plan.Keep(generated, func() error {
		if exists(generated) {
			if err := os.RemoveAll(generated); err != nil {
				return err
			}
		}
		return p.SafeExtract(archive, generated)
	})
	if err != nil {
		return nil, err
	}
	if err := plan.Install(generated, state.Log); err != nil {
		return nil, err
	}
	if err := p.applyVPPPluginConf(generatedRel); err != nil {
		return nil, err
	}
	if err := p.applyRetainConf(generatedRel); err != nil {
		return nil, err
	}
	if err := p.applyImageConf(generatedRel); err != nil {
		return nil, err
	}
	if err := p.UpdatePluginConfigurations(generatedRel); err != nil {
		return nil, err
	}
	busconfig := p.at(pyJoin(generatedRel, "conf/ethercat_busconfig.json"))
	if !exists(busconfig) {
		busconfig = ""
	}
	if err := p.cfg.EtherDOG.ApplyBusconfig(busconfig); err != nil {
		return nil, err
	}
	snapshotWarning, err := p.stageProjectSnapshot(form)
	if err != nil {
		return nil, err
	}
	state.SetStatus(StatusCompiling)
	go p.RunCompile(generatedRel, form.Clean)
	return map[string]string{
		"UploadFileFail":         "",
		"CompilationStatus":      string(StatusCompiling),
		"ProjectSnapshotWarning": snapshotWarning,
	}, nil
}

// uploadHasLegacyEtherCAT is _upload_has_legacy_ethercat; only an EntryTooLargeError is returned.
func (p *Program) uploadHasLegacyEtherCAT(archive *Archive) (bool, error) {
	name := ""
	for _, entry := range archive.Entries {
		if entry.Filename == "conf/ethercat.json" || strings.HasSuffix(entry.Filename, "/conf/ethercat.json") {
			name = entry.Filename
			break
		}
	}
	if name == "" {
		return false, nil
	}
	var chosen *ArchiveEntry
	for i := range archive.Entries {
		if archive.Entries[i].Filename == name {
			chosen = &archive.Entries[i]
		}
	}
	data, err := ReadEntryBounded(chosen.File, name, p.etherCATMaxBytes)
	var tooLarge *EntryTooLargeError
	if errors.As(err, &tooLarge) {
		return false, err
	}
	if err != nil {
		p.logger.Warn("Could not inspect conf/ethercat.json in the upload: " + err.Error())
		return false, nil
	}
	return LegacyEtherCATConfigInUse(replaceInvalidUTF8(data)), nil
}

// LegacyEtherCATConfigInUse is etherdog_manager.legacy_ethercat_config_in_use for the text of a
// pre-split ethercat.json: a list holding a master whose protocol is ETHERCAT.
func LegacyEtherCATConfigInUse(text string) bool {
	if text == "" {
		text = "null"
	}
	var masters []any
	if err := json.Unmarshal([]byte(text), &masters); err != nil {
		return false
	}
	for _, master := range masters {
		fields, ok := master.(map[string]any)
		if !ok {
			continue
		}
		if protocol, ok := fields["protocol"].(string); ok && strings.ToUpper(protocol) == "ETHERCAT" {
			return true
		}
	}
	return false
}

// stageProjectSnapshot is app.stage_project_snapshot: "" when nothing was stored or it was staged,
// the reason otherwise. Only a failure Python lets escape is returned as an error.
func (p *Program) stageProjectSnapshot(form *Form) (string, error) {
	snapshot := form.Snapshot
	if snapshot == nil {
		return "", nil
	}
	if form.SnapshotMetadata == nil || *form.SnapshotMetadata == "" {
		return "Snapshot ignored: the upload carried an archive but no snapshot_metadata", nil
	}
	raw, err := parseJSON([]byte(*form.SnapshotMetadata))
	if err != nil {
		return fmt.Sprintf("Snapshot ignored: snapshot_metadata is not valid JSON (%s)", err), nil
	}
	metadata, err := NormalizeMetadata(raw)
	if err != nil {
		return "Snapshot ignored: " + err.Error(), nil
	}
	if snapshot.Declared > MaxSnapshotBytes {
		return fmt.Sprintf("Snapshot ignored: archive is too large (%d bytes, limit %d)", snapshot.Declared, MaxSnapshotBytes), nil
	}
	if snapshot.Size > MaxSnapshotBytes {
		return fmt.Sprintf("Snapshot ignored: archive is too large (limit %d bytes)", MaxSnapshotBytes), nil
	}
	blob, err := os.Open(snapshot.Path)
	if err != nil {
		return "Snapshot ignored: could not read the uploaded archive (" + pyOSError(err) + ")", nil
	}
	defer blob.Close()
	err = p.Snapshots.Stage(blob, snapshot.Size, metadata)
	var refused *SnapshotError
	if errors.As(err, &refused) {
		return "Snapshot ignored: " + err.Error(), nil
	}
	return "", err
}
