// SPDX-License-Identifier: GPL-3.0-only
// Copyright (c) 2026 Autonomy®

package auth

import (
	"bufio"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
)

// Config is what webserver/config.py resolves at import time.
type Config struct {
	RuntimeDir        string
	PersistentDataDir string
	EnvPath           string
	// DBPath is PERSISTENT_DATA_DIR/restapi.db, the path a new .env names.
	DBPath string
	// DatabasePath is the file SQLALCHEMY_DATABASE_URI names, the one to open.
	DatabasePath string
	Secrets      Secrets
}

// RuntimeDir is config.get_runtime_dir, creating the directory.
func RuntimeDir() (string, error) {
	dir := "/var/run/runtime"
	if override := os.Getenv("OPENPLC_RUNTIME_DIR"); override != "" {
		dir = override
	} else if runtime.GOOS != "linux" {
		dir = "/run/runtime"
	}
	return dir, os.MkdirAll(dir, 0o755)
}

// PersistentDataDir is config.get_persistent_data_dir, creating the directory.
func PersistentDataDir() (string, error) {
	var dir string
	switch {
	case os.Getenv("OPENPLC_PERSISTENT_DATA_DIR") != "":
		dir = os.Getenv("OPENPLC_PERSISTENT_DATA_DIR")
	case runtime.GOOS != "linux":
		dir = "/run/runtime"
	case RunningInContainer():
		dir = "/var/run/runtime"
	default:
		dir = "/var/lib/openplc-runtime"
	}
	return dir, os.MkdirAll(dir, 0o755)
}

// RunningInContainer is config.is_running_in_container.
func RunningInContainer() bool {
	if _, err := os.Stat("/.dockerenv"); err == nil {
		return true
	}
	if os.Getenv("container") != "" || os.Getenv("DOCKER_CONTAINER") != "" {
		return true
	}
	if cgroup, err := readBounded("/proc/1/cgroup", 1<<20); err == nil {
		for _, marker := range []string{"docker", "kubepods", "/lxc/", "containerd"} {
			if strings.Contains(cgroup, marker) {
				return true
			}
		}
	}
	if environ, err := readBounded("/proc/1/environ", 1<<20); err == nil && strings.Contains(environ, "container=") {
		return true
	}
	return false
}

func readBounded(path string, limit int64) (string, error) {
	file, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer file.Close()
	raw, err := io.ReadAll(io.LimitReader(file, limit))
	return string(raw), err
}

// LoadConfig resolves the directories, creates the .env when missing and reads the secrets.
func LoadConfig(logger *slog.Logger) (Config, error) {
	if logger == nil {
		logger = slog.Default()
	}
	runtimeDir, err := RuntimeDir()
	if err != nil {
		return Config{}, err
	}
	dataDir, err := PersistentDataDir()
	if err != nil {
		return Config{}, err
	}
	cfg := Config{
		RuntimeDir: runtimeDir, PersistentDataDir: dataDir,
		EnvPath: filepath.Join(dataDir, ".env"), DBPath: filepath.Join(dataDir, "restapi.db"),
	}
	values, err := loadEnv(cfg.EnvPath, cfg.DBPath, logger)
	if err != nil {
		return Config{}, err
	}
	cfg.Secrets = Secrets{JWTSecret: values["JWT_SECRET_KEY"], Pepper: values["PEPPER"]}
	cfg.DatabasePath = strings.TrimPrefix(values["SQLALCHEMY_DATABASE_URI"], "sqlite:///")
	return cfg, nil
}

// LoadOrCreateSecrets reads the .env at path, creating it like config.generate_env_file when
// missing; databasePath is the restapi.db a new .env names and that a new .env deletes.
func LoadOrCreateSecrets(path, databasePath string) (Secrets, error) {
	values, err := loadEnv(path, databasePath, slog.Default())
	if err != nil {
		return Secrets{}, err
	}
	return Secrets{JWTSecret: values["JWT_SECRET_KEY"], Pepper: values["PEPPER"]}, nil
}

var hex64 = regexp.MustCompile(`^[a-fA-F0-9]{64}$`)

// validEnv is config.is_valid_env.
func validEnv(name, value string) bool {
	switch name {
	case "SQLALCHEMY_DATABASE_URI":
		return strings.HasPrefix(value, "sqlite:///")
	case "JWT_SECRET_KEY", "PEPPER":
		return hex64.MatchString(value)
	}
	return false
}

// loadEnv creates the .env when missing, then reads the mandatory settings, the process
// environment winning over the file as load_dotenv(override=False) does.
func loadEnv(path, databasePath string, logger *slog.Logger) (map[string]string, error) {
	if _, err := os.Stat(path); errors.Is(err, os.ErrNotExist) {
		logger.Info(".env file not found, creating one...")
		if err := GenerateEnvFile(path, databasePath, logger); err != nil {
			return nil, err
		}
	} else if err != nil {
		return nil, err
	}
	file, err := parseDotenv(path)
	if err != nil {
		return nil, err
	}
	values := map[string]string{}
	for _, name := range []string{"SQLALCHEMY_DATABASE_URI", "JWT_SECRET_KEY", "PEPPER"} {
		value, set := os.LookupEnv(name)
		if !set {
			value = file[name]
		}
		if value == "" || !validEnv(name, value) {
			logger.Error(fmt.Sprintf("Environment variable '%s' is invalid or missing", name))
			return nil, fmt.Errorf("environment variable '%s' is invalid or missing", name)
		}
		values[name] = value
	}
	return values, nil
}

// GenerateEnvFile is config.generate_env_file: new secrets, mode 0600, and the old database deleted.
func GenerateEnvFile(path, databasePath string, logger *slog.Logger) error {
	jwt, err := tokenHex(32)
	if err != nil {
		return err
	}
	pepper, err := tokenHex(32)
	if err != nil {
		return err
	}
	content := "FLASK_ENV=development\n" +
		"SQLALCHEMY_DATABASE_URI=sqlite:///" + databasePath + "\n" +
		"JWT_SECRET_KEY=" + jwt + "\n" +
		"PEPPER=" + pepper + "\n"
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		return err
	}
	if err := os.Chmod(path, 0o600); err != nil {
		return err
	}
	logger.Info(".env file created at " + path)
	if _, err := os.Stat(databasePath); err == nil {
		if err := os.Remove(databasePath); err != nil {
			return err
		}
		logger.Warn("Deleted existing database file: " + databasePath)
	}
	return nil
}

func tokenHex(n int) (string, error) {
	buf := make([]byte, n)
	if _, err := rand.Read(buf); err != nil {
		return "", err
	}
	return hex.EncodeToString(buf), nil
}

// parseDotenv reads KEY=VALUE lines the way python-dotenv does for the forms a .env holds.
func parseDotenv(path string) (map[string]string, error) {
	file, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer file.Close()
	values := map[string]string{}
	scanner := bufio.NewScanner(file)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		line = strings.TrimSpace(strings.TrimPrefix(line, "export "))
		key, value, ok := strings.Cut(line, "=")
		if !ok {
			continue
		}
		values[strings.TrimSpace(key)] = dotenvValue(strings.TrimSpace(value))
	}
	return values, scanner.Err()
}

func dotenvValue(raw string) string {
	if len(raw) >= 2 && (raw[0] == '"' || raw[0] == '\'') {
		if end := strings.IndexByte(raw[1:], raw[0]); end >= 0 {
			value := raw[1 : end+1]
			if raw[0] == '"' {
				value = strings.NewReplacer(`\n`, "\n", `\t`, "\t", `\"`, `"`, `\\`, `\`).Replace(value)
			}
			return value
		}
	}
	if idx := strings.Index(raw, " #"); idx >= 0 {
		raw = raw[:idx]
	}
	return strings.TrimSpace(raw)
}
