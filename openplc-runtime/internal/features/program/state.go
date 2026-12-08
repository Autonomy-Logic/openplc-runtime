// SPDX-License-Identifier: GPL-3.0-only
// Copyright (c) 2026 Autonomy®

package program

import "sync"

// BuildStatus is plcapp_management.BuildStatus by name.
type BuildStatus string

// The BuildStatus members.
const (
	StatusIdle      BuildStatus = "IDLE"
	StatusUnzipping BuildStatus = "UNZIPPING"
	StatusCompiling BuildStatus = "COMPILING"
	StatusSuccess   BuildStatus = "SUCCESS"
	StatusFailed    BuildStatus = "FAILED"
)

// maxBuildLogLines bounds the build log; the oldest lines go first.
const maxBuildLogLines = 50000

// BuildState is plcapp_management.build_state, safe for the compile goroutine and the handlers.
type BuildState struct {
	mu       sync.Mutex
	status   BuildStatus
	logs     []string
	exitCode *int
	refusals []string
}

// NewBuildState returns an IDLE state.
func NewBuildState() *BuildState { return &BuildState{status: StatusIdle} }

// Log is BuildProcess.log.
func (s *BuildState) Log(msg string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.logs = append(s.logs, msg)
	if len(s.logs) > maxBuildLogLines {
		s.logs = append([]string(nil), s.logs[len(s.logs)-maxBuildLogLines:]...)
	}
}

// Clear is BuildProcess.clear.
func (s *BuildState) Clear() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.status, s.logs, s.exitCode, s.refusals = StatusIdle, nil, nil, nil
}

// Status returns the current status.
func (s *BuildState) Status() BuildStatus {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.status
}

// SetStatus sets the status.
func (s *BuildState) SetStatus(status BuildStatus) {
	s.mu.Lock()
	s.status = status
	s.mu.Unlock()
}

// finish sets the status and the exit code together.
func (s *BuildState) finish(status BuildStatus, code int) {
	s.mu.Lock()
	s.status, s.exitCode = status, &code
	s.mu.Unlock()
}

func (s *BuildState) refuse(reason string) {
	s.mu.Lock()
	s.refusals = append(s.refusals, reason)
	s.mu.Unlock()
}

// Refusals returns the reasons analyze_zip gave.
func (s *BuildState) Refusals() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.refusals...)
}

// Logs returns a copy of the log lines.
func (s *BuildState) Logs() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string{}, s.logs...)
}

// ExitCode returns the exit code, nil while none is set.
func (s *BuildState) ExitCode() *int {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.exitCode == nil {
		return nil
	}
	code := *s.exitCode
	return &code
}

// CompilationStatus is app.handle_compilation_status, the reply of GET /api/compilation-status.
func (s *BuildState) CompilationStatus() map[string]any {
	s.mu.Lock()
	defer s.mu.Unlock()
	var exitCode any
	if s.exitCode != nil {
		exitCode = *s.exitCode
	}
	return map[string]any{"status": string(s.status), "logs": append([]string{}, s.logs...), "exit_code": exitCode}
}
