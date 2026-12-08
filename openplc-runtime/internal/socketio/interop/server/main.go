// SPDX-License-Identifier: GPL-3.0-only
// Copyright (c) 2026 Autonomy®

// Command server is the interop target of interop/run.sh: /api/debug and /api/hmi on plain HTTP,
// backed by a real account store, a fake plc_main command socket and a fake HMI host.
package main

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"

	_ "modernc.org/sqlite"

	"github.com/Autonomy-Logic/openplc-runtime/openplc-runtime/internal/auth"
	"github.com/Autonomy-Logic/openplc-runtime/openplc-runtime/internal/features/debug"
	"github.com/Autonomy-Logic/openplc-runtime/openplc-runtime/internal/features/hmi"
	"github.com/Autonomy-Logic/openplc-runtime/openplc-runtime/internal/socketio"
)

// echoRuntime answers DEBUG:<hex> with DEBUG:7E <hex>.
type echoRuntime struct{}

func (echoRuntime) IsConnected() bool { return true }

func (echoRuntime) SendAndReceive(message string, _ time.Duration) (string, error) {
	hexCommand := strings.TrimSuffix(strings.TrimPrefix(message, "DEBUG:"), "\n")
	return "DEBUG:7E " + hexCommand, nil
}

// hostWrites counts the WRITE messages the fake host received.
var (
	hostMu     sync.Mutex
	hostWrites int
)

// fakeHost opens every viewer and answers each WRITE with VALUES carrying the written value.
func fakeHost(path string, logger *slog.Logger) error {
	listener, err := net.Listen("unix", path)
	if err != nil {
		return err
	}
	if err := os.Chmod(path, 0o600); err != nil {
		return err
	}
	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			go serveHost(conn, logger)
		}
	}()
	return nil
}

func frame(kind byte, payload []byte) []byte {
	out := binary.LittleEndian.AppendUint32(nil, uint32(len(payload)+1))
	return append(append(out, kind), payload...)
}

func serveHost(conn net.Conn, logger *slog.Logger) {
	defer conn.Close()
	head := make([]byte, 5)
	for {
		if _, err := io.ReadFull(conn, head); err != nil {
			return
		}
		payload := make([]byte, binary.LittleEndian.Uint32(head)-1)
		if _, err := io.ReadFull(conn, payload); err != nil {
			return
		}
		switch head[4] {
		case hmi.MsgOpen:
			_, _ = conn.Write(frame(hmi.MsgOpened, payload[:4]))
		case hmi.MsgWrite:
			hostMu.Lock()
			hostWrites++
			writes := hostWrites
			hostMu.Unlock()
			tag, size := binary.LittleEndian.Uint16(payload[4:]), binary.LittleEndian.Uint16(payload[6:])
			values := append([]byte(nil), payload[:4]...)
			values = binary.LittleEndian.AppendUint16(values, 0)
			values = binary.LittleEndian.AppendUint32(values, uint32(writes))
			values = binary.LittleEndian.AppendUint16(values, 1)
			values = binary.LittleEndian.AppendUint16(values, tag)
			values = binary.LittleEndian.AppendUint16(values, size)
			values = append(values, payload[8:8+size]...)
			_, _ = conn.Write(frame(hmi.MsgValues, values))
		default:
			logger.Info("host message", "type", head[4])
		}
	}
}

func installHMI(dir string) (string, error) {
	files := map[string][]byte{"libhmi_plugin.so": []byte("\x7fELF"), "client/index.html": []byte("<!doctype html>"), "client/hmi.wasm": []byte("\x00asm-interop")}
	var seal []string
	build := ""
	for name, data := range files {
		if err := os.MkdirAll(filepath.Dir(filepath.Join(dir, name)), 0o755); err != nil {
			return "", err
		}
		if err := os.WriteFile(filepath.Join(dir, name), data, 0o644); err != nil {
			return "", err
		}
		sum := sha256.Sum256(data)
		seal = append(seal, hex.EncodeToString(sum[:])+"  "+name)
		if name == "client/hmi.wasm" {
			build = hex.EncodeToString(sum[:])
		}
	}
	return build, os.WriteFile(filepath.Join(dir, "hmi.seal"), []byte(strings.Join(seal, "\n")+"\n"), 0o644)
}

func run(logger *slog.Logger) error {
	work, err := os.MkdirTemp("", "interop")
	if err != nil {
		return err
	}
	db, err := sql.Open("sqlite", "file:"+filepath.Join(work, "restapi.db")+"?_pragma=busy_timeout(5000)")
	if err != nil {
		return err
	}
	db.SetMaxOpenConns(1)
	store := &auth.Store{DB: db, Secrets: auth.Secrets{JWTSecret: strings.Repeat("ab", 32), Pepper: "pepper"}, Logger: logger}
	ctx := context.Background()
	if err := store.Boot(ctx); err != nil {
		return err
	}
	tokens := map[string]string{}
	for _, role := range []string{"admin", "engineer", "operator", "viewer"} {
		if _, err := store.CreateUser(ctx, role, "pw", role); err != nil {
			return err
		}
	}
	signIn := func(role string) (string, error) {
		token, _, err := store.Login(ctx, role, "pw")
		return token, err
	}
	for _, role := range []string{"admin", "engineer", "operator", "viewer"} {
		if tokens[role], err = signIn(role); err != nil {
			return err
		}
	}

	hmiDir := filepath.Join(work, "hmi")
	build, err := installHMI(hmiDir)
	if err != nil {
		return err
	}
	sockDir := filepath.Join(work, "run")
	if err := os.Mkdir(sockDir, 0o700); err != nil {
		return err
	}
	sockPath := filepath.Join(sockDir, "hmi.socket")
	if err := fakeHost(sockPath, logger); err != nil {
		return err
	}

	mux := http.NewServeMux()
	cfg := socketio.FlaskConfig()
	if ms := os.Getenv("INTEROP_PING_MS"); ms != "" {
		if d, err := time.ParseDuration(ms + "ms"); err == nil {
			cfg.PingInterval, cfg.PingTimeout = d, d
		}
	}
	sio := socketio.NewServer(cfg)
	sio.Mount(mux)
	debug.Register(mux, debug.Deps{SocketIO: sio, Tokens: store, Runtime: echoRuntime{}, Logger: logger})
	hmi.Register(mux, hmi.Deps{SocketIO: sio, Tokens: store, Dir: hmiDir, SocketPath: sockPath, Logger: logger})

	control := http.NewServeMux()
	writeJSON := func(w http.ResponseWriter, v any) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(v)
	}
	control.HandleFunc("GET /tokens", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, map[string]any{"tokens": tokens, "build": build})
	})
	control.HandleFunc("POST /logout", func(w http.ResponseWriter, r *http.Request) {
		role := r.URL.Query().Get("role")
		claims, err := store.DecodeToken(tokens[role], false)
		if err == nil {
			err = store.SignOut(ctx, claims)
		}
		if err == nil {
			tokens[role], err = signIn(role)
		}
		writeJSON(w, map[string]any{"ok": err == nil})
	})
	control.HandleFunc("GET /state", func(w http.ResponseWriter, _ *http.Request) {
		var stats runtime.MemStats
		runtime.ReadMemStats(&stats)
		hostMu.Lock()
		writes := hostWrites
		hostMu.Unlock()
		writeJSON(w, map[string]any{"sessions": sio.SessionCount(), "goroutines": runtime.NumGoroutine(),
			"heapAlloc": stats.HeapAlloc, "hostWrites": writes})
	})
	go func() {
		if err := http.ListenAndServe(":13102", control); err != nil {
			logger.Error("control", "err", err)
		}
	}()
	logger.Info("interop server on :13101, control on :13102")
	return http.ListenAndServe(":13101", mux)
}

func main() {
	logger := slog.New(slog.NewTextHandler(os.Stdout, &slog.HandlerOptions{Level: slog.LevelWarn}))
	if err := run(logger); err != nil {
		logger.Error("fatal", "err", err)
		os.Exit(1)
	}
}
