// SPDX-License-Identifier: GPL-3.0-only
// Copyright (c) 2026 Autonomy®

package program

import (
	"path/filepath"
	"strings"
	"testing"
)

func compileRoot(t *testing.T, compileBody string) *testProgram {
	p := newTestProgram(t)
	writeFile(t, filepath.Join(p.root, "build", "libplc_1.so"), "running program")
	writeFile(t, filepath.Join(p.root, "build", "hmi", "hmi.seal"), "installed hmi")
	writeFile(t, filepath.Join(p.root, "scripts", "compile-clean.sh"), "touch build/cleaned\nmv build/new_libplc.so build/libplc_2.so\n")
	writeFile(t, filepath.Join(p.root, "scripts", "compile.sh"), "echo built > build/new_libplc.so\n"+compileBody)
	writeFile(t, filepath.Join(p.root, "plugins.conf"), "")
	return p
}

func TestAFailedBuildStopsNothingAndSwapsNothing(t *testing.T) {
	p := compileRoot(t, "echo oops >&2\nexit 4\n")
	p.RunCompile(generatedRel, false)
	if p.State.Status() != StatusFailed || *p.State.ExitCode() != 1 || len(p.runtime.recorded()) != 0 {
		t.Fatal(p.State.Status(), p.runtime.recorded())
	}
	if exists(filepath.Join(p.root, "build", "cleaned")) || exists(filepath.Join(p.root, "build", "new_libplc.so")) {
		t.Fatal("cleanup ran or the new program survived")
	}
	if readFile(t, filepath.Join(p.root, "build", "libplc_1.so")) != "running program" ||
		readFile(t, filepath.Join(p.root, "build", "hmi", "hmi.seal")) != "installed hmi" {
		t.Fatal("running program or HMI touched")
	}
	logs := strings.Join(p.State.Logs(), "")
	for _, line := range []string{"[ERROR] oops\n", "[ERROR] Build failed (exit=4)\n", "has not been updated"} {
		if !strings.Contains(logs, line) {
			t.Fatalf("%q missing in %q", line, logs)
		}
	}
}

func TestASuccessfulBuildSwapsTheProgramAndPromotesTheSnapshot(t *testing.T) {
	p := compileRoot(t, "printf 'line one\\r\\nline two'\nexit 0\n")
	stage(t, p.Snapshots, "zip", metadata(t, ""))
	p.RunCompile(generatedRel, false)
	if p.State.Status() != StatusSuccess || *p.State.ExitCode() != 0 {
		t.Fatal(p.State.Status(), p.State.Logs())
	}
	if calls := p.runtime.recorded(); len(calls) != 1 || calls[0] != "stop" || p.runtime.resets != 1 {
		t.Fatal(calls)
	}
	if readFile(t, filepath.Join(p.root, "build", "libplc_2.so")) != "built\n" || !p.Snapshots.HasSnapshot() {
		t.Fatal("not swapped or snapshot not promoted")
	}
	logs := p.State.Logs()
	if logs[0] != "[INFO] Starting compilation\n" || logs[1] != "line one\n" || logs[2] != "line two" ||
		logs[3] != "[INFO] Build finished successfully\n" {
		t.Fatalf("%q", logs)
	}
}

func TestAFailedBuildDiscardsTheStagedSnapshot(t *testing.T) {
	p := compileRoot(t, "exit 1\n")
	stage(t, p.Snapshots, "zip", metadata(t, ""))
	p.RunCompile(generatedRel, false)
	if p.Snapshots.HasSnapshot() || p.Snapshots.Promote() {
		t.Fatal("staged snapshot survived a failed build")
	}
}

func TestACleanBuildWipesCoreBuild(t *testing.T) {
	p := compileRoot(t, "exit 0\n")
	writeFile(t, filepath.Join(p.root, "core", "build", "obj.o"), "")
	p.RunCompile(generatedRel, true)
	if exists(filepath.Join(p.root, "core", "build")) {
		t.Fatal("core/build kept")
	}
	logs := strings.Join(p.State.Logs(), "")
	if !strings.Contains(logs, "[INFO] Clean build requested — wiping core/build/ and ccache\n") ||
		!(strings.Contains(logs, "ccache not installed") || strings.Contains(logs, "ccache cleared") || strings.Contains(logs, "ccache -C exited")) {
		t.Fatalf("%q", logs)
	}
}

func TestAMissingShellIsAnOrchestratorCrash(t *testing.T) {
	p := compileRoot(t, "")
	p.shell = "no-such-shell-here"
	p.RunCompile(generatedRel, false)
	logs := p.State.Logs()
	if p.State.Status() != StatusFailed || *p.State.ExitCode() != -1 ||
		logs[len(logs)-1] != "[ERROR] Compile orchestrator crashed: [Errno 2] No such file or directory: 'no-such-shell-here'\n" {
		t.Fatalf("%q", logs)
	}
}

func TestEnsurePLCStopped(t *testing.T) {
	p := newTestProgram(t)
	p.runtime.state = "RUNNING"
	if stopped, was := p.EnsurePLCStopped(p.stopTimeout); !stopped || !was {
		t.Fatal("running PLC must be stopped")
	}
	p.runtime.state, p.runtime.stopsOnRequest = "RUNNING", false
	if stopped, was := p.EnsurePLCStopped(p.stopTimeout); stopped || !was {
		t.Fatal("a PLC that keeps running is not stopped")
	}
	p.runtime.state = "TRANSITIONING"
	if stopped, was := p.EnsurePLCStopped(p.stopTimeout); stopped || was {
		t.Fatal("a PLC stuck in a transition is not stopped")
	}
}
