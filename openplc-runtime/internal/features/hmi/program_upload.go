// SPDX-License-Identifier: GPL-3.0-only
// Copyright (c) 2026 Autonomy®

package hmi

import "github.com/Autonomy-Logic/openplc-runtime/openplc-runtime/internal/features/program"

// ProgramUpload is the program.HMI of the upload flow: hmi_upload.py for /api/upload-file.
type ProgramUpload struct{}

var _ program.HMI = ProgramUpload{}

// ExtensionAllowed is hmi_upload.extension_allowed.
func (ProgramUpload) ExtensionAllowed(name string, disallowed []string) bool {
	return ExtensionAllowed(name, disallowed)
}

// Check is hmi_upload.plan_from_zip.
func (ProgramUpload) Check(entries []program.ExtractedEntry) (program.HMIPlan, error) {
	converted := make([]Entry, len(entries))
	for i, entry := range entries {
		converted[i] = Entry{File: entry.File, Name: entry.Name}
	}
	plan, err := PlanFromZip(converted)
	if err != nil {
		return nil, err
	}
	return plan, nil
}

// Keep is hmi_upload.keep_previous around replace.
func (p Plan) Keep(generatedDir string, replace func() error) error {
	return KeepPrevious(generatedDir, p, replace)
}

// Install is hmi_upload.apply.
func (p Plan) Install(generatedDir string, log func(string)) error {
	return Apply(generatedDir, p, log)
}
