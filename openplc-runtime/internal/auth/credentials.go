// SPDX-License-Identifier: GPL-3.0-only
// Copyright (c) 2026 Autonomy®

package auth

import (
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha1"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/asn1"
	"encoding/pem"
	"errors"
	"fmt"
	"log/slog"
	"math/big"
	"net"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"
)

// Certificate settings of app.py and credentials.CertGen.
const (
	CertHostname   = "localhost"
	certKeyBits    = 4096
	certValidDays  = 36500
	maxSANEntries  = 100
	certFileName   = "certOPENPLC.pem"
	keyFileName    = "keyOPENPLC.pem"
	maxHostnameLen = 253
)

// CertIPAddresses are the IP SANs app.py passes to CertGen.
var CertIPAddresses = []string{"127.0.0.1"}

// CertificatePaths are app.CERT_FILE and app.KEY_FILE: webserver/ under the repository root.
func CertificatePaths(repoDir string) (certFile, keyFile string, err error) {
	base, err := filepath.Abs(filepath.Join(repoDir, "webserver"))
	if err != nil {
		return "", "", err
	}
	return filepath.Join(base, certFileName), filepath.Join(base, keyFileName), nil
}

// EnsureCertificate is the certificate step of app.run_https: a self-signed certificate is
// generated only when the certificate or the key file is missing.
func EnsureCertificate(certFile, keyFile string, logger *slog.Logger) error {
	if logger == nil {
		logger = slog.Default()
	}
	if exists(certFile) && exists(keyFile) {
		logger.Warn("Credentials already generated!")
		return nil
	}
	logger.Info("Generating https certificate...")
	return GenerateSelfSignedCert(CertHostname, CertIPAddresses, certFile, keyFile, logger)
}

func exists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}

var hostnamePattern = regexp.MustCompile(`^[A-Za-z0-9]([A-Za-z0-9-]{0,61}[A-Za-z0-9])?(\.[A-Za-z0-9]([A-Za-z0-9-]{0,61}[A-Za-z0-9])?)*$`)

// ValidateHostname is credentials.validate_hostname.
func ValidateHostname(hostname string) (string, error) {
	hostname = strings.TrimSpace(hostname)
	if hostname == "" {
		return "", errors.New("Hostname must be a non-empty string")
	}
	if len(hostname) > maxHostnameLen {
		return "", fmt.Errorf("Hostname too long: %d characters (max 253)", len(hostname))
	}
	if !hostnamePattern.MatchString(hostname) {
		return "", fmt.Errorf("Invalid hostname format: '%s'. Hostname must contain only alphanumeric characters, dots, and hyphens", hostname)
	}
	return hostname, nil
}

// GenerateSelfSignedCert is CertGen.generate_self_signed_cert, which runs
// "openssl req -x509 -newkey rsa:4096 -sha256 -nodes -days 36500 -subj /CN=<host>
// -addext subjectAltName=DNS:<host>,IP:<ip>...", producing the same kind of certificate natively.
func GenerateSelfSignedCert(hostname string, ips []string, certFile, keyFile string, logger *slog.Logger) error {
	hostname, err := ValidateHostname(hostname)
	if err != nil {
		return err
	}
	if len(ips) > maxSANEntries {
		return fmt.Errorf("Too many IP addresses: %d (max %d)", len(ips), maxSANEntries)
	}
	if len(ips)+1 > maxSANEntries {
		return fmt.Errorf("Too many SAN entries: %d (max %d)", len(ips)+1, maxSANEntries)
	}
	var addresses []net.IP
	for _, ip := range ips {
		parsed := net.ParseIP(strings.TrimSpace(ip))
		if parsed == nil {
			return fmt.Errorf("Invalid IP address '%s'", ip)
		}
		addresses = append(addresses, parsed)
	}
	logger.Info("Generating self-signed certificate for " + hostname + "...")
	certPath, err := filepath.Abs(certFile)
	if err != nil {
		return err
	}
	keyPath, err := filepath.Abs(keyFile)
	if err != nil {
		return err
	}
	key, err := rsa.GenerateKey(rand.Reader, certKeyBits)
	if err != nil {
		return err
	}
	serial, err := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 159))
	if err != nil {
		return err
	}
	keyID, err := subjectKeyID(&key.PublicKey)
	if err != nil {
		return err
	}
	now := time.Now()
	template := &x509.Certificate{
		SerialNumber:          serial,
		Subject:               pkix.Name{CommonName: hostname},
		NotBefore:             now,
		NotAfter:              now.AddDate(0, 0, certValidDays),
		SignatureAlgorithm:    x509.SHA256WithRSA,
		BasicConstraintsValid: true,
		IsCA:                  true,
		SubjectKeyId:          keyID,
		AuthorityKeyId:        keyID,
		DNSNames:              []string{hostname},
		IPAddresses:           addresses,
	}
	der, err := x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key)
	if err != nil {
		return fmt.Errorf("Error generating certificate: %w", err)
	}
	keyDER, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		return err
	}
	if err := os.WriteFile(keyPath, pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: keyDER}), 0o600); err != nil {
		return err
	}
	if err := os.WriteFile(certPath, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), 0o644); err != nil {
		return err
	}
	logger.Info("Certificate saved to " + certPath)
	logger.Info("Private key saved to " + keyPath)
	return nil
}

// subjectKeyID is the "hash" method of OpenSSL: SHA-1 of the subjectPublicKey bits.
func subjectKeyID(pub *rsa.PublicKey) ([]byte, error) {
	der, err := x509.MarshalPKIXPublicKey(pub)
	if err != nil {
		return nil, err
	}
	var info struct {
		Algorithm pkix.AlgorithmIdentifier
		PublicKey asn1.BitString
	}
	if _, err := asn1.Unmarshal(der, &info); err != nil {
		return nil, err
	}
	sum := sha1.Sum(info.PublicKey.Bytes)
	return sum[:], nil
}
