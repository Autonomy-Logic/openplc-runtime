// SPDX-License-Identifier: GPL-3.0-only
// Copyright (c) 2026 Autonomy®

package auth

import (
	"bytes"
	"crypto/rsa"
	"crypto/x509"
	"encoding/pem"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"
)

var quiet = slog.New(slog.NewTextHandler(io.Discard, nil))

func clearSecretsEnv(t *testing.T) {
	t.Helper()
	for _, name := range []string{"SQLALCHEMY_DATABASE_URI", "JWT_SECRET_KEY", "PEPPER"} {
		value, set := os.LookupEnv(name)
		if err := os.Unsetenv(name); err != nil {
			t.Fatal(err)
		}
		if set {
			t.Cleanup(func() { _ = os.Setenv(name, value) })
		}
	}
}

func TestAMissingEnvIsCreatedLikeConfigPy(t *testing.T) {
	clearSecretsEnv(t)
	dir := t.TempDir()
	t.Setenv("OPENPLC_PERSISTENT_DATA_DIR", filepath.Join(dir, "data"))
	t.Setenv("OPENPLC_RUNTIME_DIR", filepath.Join(dir, "run"))
	if err := os.MkdirAll(filepath.Join(dir, "data"), 0o755); err != nil {
		t.Fatal(err)
	}
	stale := filepath.Join(dir, "data", "restapi.db")
	if err := os.WriteFile(stale, []byte("old"), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg, err := LoadConfig(quiet)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.EnvPath != filepath.Join(dir, "data", ".env") || cfg.DatabasePath != stale || cfg.RuntimeDir != filepath.Join(dir, "run") {
		t.Fatalf("config %+v", cfg)
	}
	if _, err := os.Stat(stale); !os.IsNotExist(err) {
		t.Fatal("a new .env deletes the database its secrets no longer match")
	}
	info, err := os.Stat(cfg.EnvPath)
	if err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("mode %v %v", info.Mode(), err)
	}
	raw, err := os.ReadFile(cfg.EnvPath)
	if err != nil {
		t.Fatal(err)
	}
	pattern := regexp.MustCompile(`^FLASK_ENV=development\nSQLALCHEMY_DATABASE_URI=sqlite:///` + regexp.QuoteMeta(stale) +
		`\nJWT_SECRET_KEY=[0-9a-f]{64}\nPEPPER=[0-9a-f]{64}\n$`)
	if !pattern.Match(raw) {
		t.Fatalf(".env content %q", raw)
	}
	again, err := LoadConfig(quiet)
	if err != nil || again.Secrets != cfg.Secrets {
		t.Fatal("an existing .env is read, not regenerated")
	}
}

func TestTheEnvironmentWinsOverTheEnvFile(t *testing.T) {
	clearSecretsEnv(t)
	path := filepath.Join(t.TempDir(), ".env")
	content := "SQLALCHEMY_DATABASE_URI='sqlite:////x/restapi.db'\nexport JWT_SECRET_KEY=" + strings.Repeat("a", 64) +
		" # comment\nPEPPER=\"" + strings.Repeat("b", 64) + "\"\n"
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	secrets, err := LoadOrCreateSecrets(path, "/x/restapi.db")
	if err != nil || secrets.JWTSecret != strings.Repeat("a", 64) || secrets.Pepper != strings.Repeat("b", 64) {
		t.Fatalf("secrets %+v %v", secrets, err)
	}
	t.Setenv("PEPPER", strings.Repeat("c", 64))
	if secrets, err := LoadOrCreateSecrets(path, "/x/restapi.db"); err != nil || secrets.Pepper != strings.Repeat("c", 64) {
		t.Fatalf("the process environment wins: %+v %v", secrets, err)
	}
}

func TestAnInvalidSecretIsRefused(t *testing.T) {
	clearSecretsEnv(t)
	path := filepath.Join(t.TempDir(), ".env")
	content := "SQLALCHEMY_DATABASE_URI=sqlite:///x.db\nJWT_SECRET_KEY=" + strings.Repeat("a", 64) + "\nPEPPER=" + strings.Repeat("b", 32) + "\n"
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadOrCreateSecrets(path, "x.db"); err == nil || !strings.Contains(err.Error(), "'PEPPER' is invalid or missing") {
		t.Fatalf("a 32-character pepper must be refused, got %v", err)
	}
}

func TestTheCertificateMatchesCertGen(t *testing.T) {
	dir := t.TempDir()
	certFile, keyFile, err := CertificatePaths(dir)
	if err != nil {
		t.Fatal(err)
	}
	if certFile != filepath.Join(dir, "webserver", "certOPENPLC.pem") || keyFile != filepath.Join(dir, "webserver", "keyOPENPLC.pem") {
		t.Fatal(certFile, keyFile)
	}
	if err := os.MkdirAll(filepath.Dir(certFile), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := EnsureCertificate(certFile, keyFile, quiet); err != nil {
		t.Fatal(err)
	}
	certPEM, err := os.ReadFile(certFile)
	if err != nil {
		t.Fatal(err)
	}
	block, _ := pem.Decode(certPEM)
	if block == nil || block.Type != "CERTIFICATE" {
		t.Fatal("no certificate block")
	}
	cert, err := x509.ParseCertificate(block.Bytes)
	if err != nil {
		t.Fatal(err)
	}
	pub, ok := cert.PublicKey.(*rsa.PublicKey)
	if !ok || pub.N.BitLen() != 4096 || cert.SignatureAlgorithm != x509.SHA256WithRSA {
		t.Fatal("RSA 4096 with SHA-256 expected")
	}
	if cert.Subject.CommonName != "localhost" || len(cert.DNSNames) != 1 || cert.DNSNames[0] != "localhost" ||
		len(cert.IPAddresses) != 1 || cert.IPAddresses[0].String() != "127.0.0.1" {
		t.Fatalf("subject %v SANs %v %v", cert.Subject, cert.DNSNames, cert.IPAddresses)
	}
	if days := cert.NotAfter.Sub(cert.NotBefore) / (24 * time.Hour); days != 36500 || cert.CheckSignatureFrom(cert) != nil {
		t.Fatalf("validity %d days", days)
	}
	keyPEM, err := os.ReadFile(keyFile)
	if err != nil {
		t.Fatal(err)
	}
	keyBlock, _ := pem.Decode(keyPEM)
	if keyBlock == nil || keyBlock.Type != "PRIVATE KEY" {
		t.Fatal("PKCS#8 key expected, as openssl req writes")
	}
	if _, err := x509.ParsePKCS8PrivateKey(keyBlock.Bytes); err != nil {
		t.Fatal(err)
	}
	if err := EnsureCertificate(certFile, keyFile, quiet); err != nil {
		t.Fatal(err)
	}
	if again, err := os.ReadFile(certFile); err != nil || !bytes.Equal(again, certPEM) {
		t.Fatal("existing credentials are kept")
	}
}

func TestCertGenValidatesTheHostname(t *testing.T) {
	for _, bad := range []string{"", "a/b", "-x", "a..b", strings.Repeat("a", 254)} {
		if _, err := ValidateHostname(bad); err == nil {
			t.Errorf("%q must be refused", bad)
		}
	}
	if host, err := ValidateHostname(" localhost "); err != nil || host != "localhost" {
		t.Fatal(host, err)
	}
}
