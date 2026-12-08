// SPDX-License-Identifier: GPL-3.0-only
// Copyright (c) 2026 Autonomy®

// Command openplc-runtime is the Go port of the runtime REST server (webserver/app.py): HTTPS on 8443,
// accounts, plc_main and EtherDOG supervision, program upload and build, the debug and HMI Socket.IO
// namespaces, discovery and licences.
package main

import (
	"context"
	"database/sql"
	"errors"
	"log/slog"
	"net/http"
	"os"
	"strings"
	"time"

	_ "modernc.org/sqlite"

	"github.com/Autonomy-Logic/openplc-runtime/openplc-runtime/internal/auth"
	"github.com/Autonomy-Logic/openplc-runtime/openplc-runtime/internal/features/accounts"
	"github.com/Autonomy-Logic/openplc-runtime/openplc-runtime/internal/features/debug"
	"github.com/Autonomy-Logic/openplc-runtime/openplc-runtime/internal/features/discovery"
	"github.com/Autonomy-Logic/openplc-runtime/openplc-runtime/internal/features/hmi"
	"github.com/Autonomy-Logic/openplc-runtime/openplc-runtime/internal/features/license"
	"github.com/Autonomy-Logic/openplc-runtime/openplc-runtime/internal/features/plccommands"
	"github.com/Autonomy-Logic/openplc-runtime/openplc-runtime/internal/features/program"
	"github.com/Autonomy-Logic/openplc-runtime/openplc-runtime/internal/plc"
	"github.com/Autonomy-Logic/openplc-runtime/openplc-runtime/internal/socketio"
)

// maxContentLength is app.config["MAX_CONTENT_LENGTH"] of app.py.
const maxContentLength = 236 << 20

func main() {
	if err := run(); err != nil {
		slog.Error("fatal", "err", err)
		os.Exit(1)
	}
}

func run() error {
	// Runtime services first: their logger feeds the buffer runtime-logs serves, as Python's does.
	services := plc.NewServices(plc.PrintDebugFromArgs(os.Args), plc.DefaultRunDir)
	logger := services.Logger
	slog.SetDefault(logger)

	cfg, err := auth.LoadConfig(logger)
	if err != nil {
		return err
	}
	db, err := sql.Open("sqlite", "file:"+cfg.DatabasePath+"?_pragma=busy_timeout(5000)")
	if err != nil {
		return err
	}
	db.SetMaxOpenConns(1)
	defer db.Close()
	store := &auth.Store{DB: db, Secrets: cfg.Secrets, Logger: logger}

	ctx, cancel := plc.NotifyShutdown(context.Background())
	defer cancel()

	// app.py module level: EtherDOG, then plc_main, then the discovery responder.
	services.Boot()
	manager := services.Runtime

	const root = "."
	version := accounts.ResolveVersion(root)

	prog, err := program.New(program.Config{
		Root: root, PersistentDataDir: cfg.PersistentDataDir,
		Runtime: plc.ProgramView{M: manager}, EtherDOG: services.EtherDog, HMI: hmi.ProgramUpload{}, Logger: logger,
	})
	if err != nil {
		return err
	}
	responder := discovery.NewResponder(version, prog.Snapshots, logger)
	responder.Start()
	defer services.Shutdown(responder)

	hardwareID := license.NewHardwareID(cfg.PersistentDataDir, "scripts/hardware-id.sh", logger)
	licenses := license.NewLicenses(cfg.PersistentDataDir, hardwareID, logger)
	vpp := license.NewVPP(cfg.PersistentDataDir, logger)

	// run_https: routes, Socket.IO, hardware ID, database, certificate.
	mux := http.NewServeMux()
	accounts.Register(mux, accounts.Deps{Store: store, Logger: logger, Version: version})
	plccommands.Register(mux, plccommands.Deps{
		Auth: store, Logger: logger, Runtime: manager,
		Extra: map[string]plccommands.Handler{
			"compilation-status": func(map[string]string) (any, error) { return prog.State.CompilationStatus(), nil },
		},
	})
	programDeps := program.Deps{Store: store, Logger: logger, Program: prog}
	program.Register(mux, programDeps)
	mux.Handle("POST /api/{command}", program.PostCommand(programDeps))
	license.Register(mux, license.Deps{Auth: store, Logger: logger, HardwareID: hardwareID, Licenses: licenses})
	discovery.Register(mux, discovery.Deps{Auth: store, Logger: logger, EtherDog: services.EtherDog})

	sio := socketio.NewServer(socketio.FlaskConfig())
	sio.Mount(mux)
	defer sio.Close()
	debug.Register(mux, debug.Deps{SocketIO: sio, Tokens: store, Runtime: manager.RuntimeSocket(), License: vpp, Logger: logger})
	proxy := hmi.Register(mux, hmi.Deps{
		SocketIO: sio, Tokens: store, Dir: hmi.DirFromEnv(root), SocketPath: hmi.SocketPathFromEnv(), Logger: logger,
	})
	defer proxy.Shutdown()

	hardwareID.EnsureStored(ctx)
	if err := store.Boot(ctx); err != nil {
		// app.py ignores a failed db.create_all and keeps serving.
		logger.Error("database setup failed", "err", err)
	}

	certFile, keyFile, err := auth.CertificatePaths(root)
	if err != nil {
		return err
	}
	if err := auth.EnsureCertificate(certFile, keyFile, logger); err != nil {
		return err
	}

	server := &http.Server{
		Addr:              "0.0.0.0:8443",
		Handler:           withEnvelope(version, mux),
		ReadHeaderTimeout: 30 * time.Second,
		ErrorLog:          slog.NewLogLogger(logger.Handler(), slog.LevelDebug),
	}
	failed := make(chan error, 1)
	go func() { failed <- server.ListenAndServeTLS(certFile, keyFile) }()
	logger.Info("Runtime REST server listening on 0.0.0.0:8443")

	select {
	case err := <-failed:
		if !errors.Is(err, http.ErrServerClosed) {
			return err
		}
	case <-ctx.Done():
	}
	shutdown, done := context.WithTimeout(context.Background(), 10*time.Second)
	defer done()
	return server.Shutdown(shutdown)
}

// withEnvelope applies Flask's app-wide request size limit and the restapi blueprint's version header.
func withEnvelope(version string, mux http.Handler) http.Handler {
	versioned := accounts.WithVersionHeader(version, mux)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.ContentLength > maxContentLength {
			http.Error(w, "Request Entity Too Large", http.StatusRequestEntityTooLarge)
			return
		}
		r.Body = http.MaxBytesReader(w, r.Body, maxContentLength)
		if strings.HasPrefix(r.URL.Path, "/api/") && !strings.HasPrefix(r.URL.Path, "/api/discovery") {
			versioned.ServeHTTP(w, r)
			return
		}
		mux.ServeHTTP(w, r)
	})
}
