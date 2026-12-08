// SPDX-License-Identifier: GPL-3.0-only
// Copyright (c) 2026 Autonomy®

package plc

import (
	"context"
	"log/slog"
	"os"
	"os/signal"
	"path/filepath"
	"slices"
	"syscall"
)

// Default paths of webserver/app.py.
const (
	DefaultRuntimePath   = "./build/plc_main"
	DefaultCommandSocket = "/run/runtime/plc_runtime.socket"
	DefaultLogSocket     = "/run/runtime/log_runtime.socket"
)

// PrintDebugFromArgs is the --print-debug check app.py makes before anything logs.
func PrintDebugFromArgs(args []string) bool { return slices.Contains(args, "--print-debug") }

// Services is what app.py builds at import time: the log buffer, EtherDOG and the runtime manager.
type Services struct {
	Logs     *LogBuffer
	Logger   *slog.Logger
	EtherDog *EtherDog
	Runtime  *Manager
}

// NewServices builds the services with the app.py paths; runDir is /run/runtime outside tests.
func NewServices(printDebug bool, runDir string) *Services {
	logs := NewLogBuffer(printDebug, os.Stdout)
	logger := logs.Logger()
	commandSocket, logSocket := DefaultCommandSocket, DefaultLogSocket
	if runDir != DefaultRunDir {
		commandSocket = filepath.Join(runDir, "plc_runtime.socket")
		logSocket = filepath.Join(runDir, "log_runtime.socket")
	}
	return &Services{
		Logs:     logs,
		Logger:   logger,
		EtherDog: NewEtherDog(EtherDogConfig{RunDir: runDir, Logger: logger}),
		Runtime: New(Config{
			RuntimePath: DefaultRuntimePath, CommandSocket: commandSocket, LogSocket: logSocket,
			PrintDebug: printDebug, Logs: logs, Logger: logger,
		}),
	}
}

// Boot starts EtherDOG first (plc_main's EtherCAT plugin reads its session file), then plc_main.
// The discovery responder starts after this.
func (s *Services) Boot() {
	s.EtherDog.Start()
	s.Runtime.Start()
}

// Stopper is anything Shutdown stops, such as the discovery responder.
type Stopper interface{ Stop() }

// Shutdown is the finally of run_https: EtherDOG, then plc_main, then the discovery responder (may be nil).
func (s *Services) Shutdown(discovery Stopper) {
	s.EtherDog.Stop()
	s.Logger.Info("Runtime manager stopped")
	s.Runtime.Stop()
	if discovery != nil {
		discovery.Stop()
	}
}

// NotifyShutdown returns a context cancelled by SIGTERM, SIGHUP or SIGINT. The signal that
// cancelled it is ignored afterwards, so a repeat does not interrupt the cleanup.
func NotifyShutdown(parent context.Context) (context.Context, context.CancelFunc) {
	ctx, cancel := context.WithCancel(parent)
	signals := make(chan os.Signal, 1)
	signal.Notify(signals, syscall.SIGTERM, syscall.SIGHUP, syscall.SIGINT)
	go func() {
		select {
		case sig := <-signals:
			signal.Ignore(sig)
			cancel()
		case <-ctx.Done():
		}
	}()
	return ctx, func() {
		cancel()
	}
}
