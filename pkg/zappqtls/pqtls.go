// Copyright (C) 2025-2026, Hanzo AI Inc. All rights reserved.
// SPDX-License-Identifier: BSD-3-Clause

// Package zappqtls provides fail-closed Pure-PQ TLS 1.3 mTLS configuration for
// Hanzo O11y ZAP receivers (:4317/:4318/:4319) and clients (cmd/o11y-agent).
//
// Policy:
//   - TLS 1.3 only (MinVersion == MaxVersion == tls.VersionTLS13)
//   - Pure post-quantum key exchange only: MLKEM1024 only (zero hybrid
//     X25519MLKEM768, zero P-256 / classical fallback)
//   - Mutual authentication (tls.RequireAndVerifyClientCert) with ML-DSA
//     certificates (FIPS 204 ML-DSA-65/87; zero classical ECDSA/RSA leaf certs)
package zappqtls

import (
	"crypto/mldsa"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

const (
	EnvZAPTLSCert   = "HANZO_ZAP_TLS_CERT"
	EnvZAPTLSKey    = "HANZO_ZAP_TLS_KEY"
	EnvZAPTLSCA     = "HANZO_ZAP_TLS_CA"
	EnvPQTLSDIR     = "HANZO_PQ_TLS_DIR"
	EnvZAPRequirePQ = "HANZO_ZAP_REQUIRE_PQ"

	// DefaultPQTLSDIR is the standard cluster-mounted Pure-PQ ZAP TLS directory.
	DefaultPQTLSDIR = "/etc/hanzo/pq-zap-tls"
)

// Overridable in tests so host filesystems never leak into test runs.
var probePQTLSDir = DefaultPQTLSDIR

// PQCurves restricts TLS 1.3 key exchange to Pure-PQ FIPS 203 ML-KEM-1024 only
// (zero hybrid X25519MLKEM768, zero classical X25519/P-256 fallback).
var PQCurves = []tls.CurveID{
	tls.MLKEM1024,
}

// IsPQCurve reports whether c is the approved Pure-PQ TLS 1.3 key exchange (MLKEM1024).
func IsPQCurve(c tls.CurveID) bool {
	return c == tls.MLKEM1024
}

// VerifyPQConnection enforces TLS 1.3, Pure-PQ ML-KEM-1024 key exchange, and
// an ML-DSA peer certificate on every completed handshake.
func VerifyPQConnection(cs tls.ConnectionState) error {
	if cs.Version != tls.VersionTLS13 {
		return fmt.Errorf("zappqtls: negotiated TLS version 0x%04x, want TLS 1.3", cs.Version)
	}
	if !IsPQCurve(cs.CurveID) {
		return fmt.Errorf("zappqtls: negotiated non-PQ key exchange %v, want MLKEM1024", cs.CurveID)
	}
	if len(cs.PeerCertificates) == 0 {
		return errors.New("zappqtls: peer presented no certificate")
	}
	if _, ok := cs.PeerCertificates[0].PublicKey.(*mldsa.PublicKey); !ok {
		return fmt.Errorf("zappqtls: peer leaf certificate public key is %T, want *mldsa.PublicKey (zero classical P-256/RSA)", cs.PeerCertificates[0].PublicKey)
	}
	return nil
}

// ValidateMLDSACertificate verifies that cert carries a FIPS 204 ML-DSA leaf
// certificate and refuses classical P-256/ECDSA/RSA certificates fail-closed.
func ValidateMLDSACertificate(cert tls.Certificate) error {
	leaf := cert.Leaf
	if leaf == nil {
		if len(cert.Certificate) == 0 {
			return errors.New("zappqtls: empty certificate chain")
		}
		var err error
		leaf, err = x509.ParseCertificate(cert.Certificate[0])
		if err != nil {
			return fmt.Errorf("zappqtls: parse leaf certificate: %w", err)
		}
	}
	if _, ok := leaf.PublicKey.(*mldsa.PublicKey); !ok {
		return fmt.Errorf("zappqtls: certificate leaf public key is %T, want *mldsa.PublicKey (zero P-256/classical)", leaf.PublicKey)
	}
	return nil
}

func loadCAPool(caPath string) (*x509.CertPool, error) {
	if strings.TrimSpace(caPath) == "" {
		return nil, errors.New("zappqtls: CA certificate path is required")
	}
	caPEM, err := os.ReadFile(caPath)
	if err != nil {
		return nil, fmt.Errorf("zappqtls: read CA %s: %w", caPath, err)
	}
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(caPEM) {
		return nil, fmt.Errorf("zappqtls: no certificates parsed from CA %s", caPath)
	}
	return pool, nil
}

func loadMLDSAKeyPair(certPath, keyPath string) (tls.Certificate, error) {
	if strings.TrimSpace(certPath) == "" || strings.TrimSpace(keyPath) == "" {
		return tls.Certificate{}, fmt.Errorf("zappqtls: both cert and key paths are required (cert=%t key=%t)", certPath != "", keyPath != "")
	}
	cert, err := tls.LoadX509KeyPair(certPath, keyPath)
	if err != nil {
		return tls.Certificate{}, fmt.Errorf("zappqtls: load keypair (%s, %s): %w", certPath, keyPath, err)
	}
	if cert.Leaf == nil && len(cert.Certificate) > 0 {
		leaf, err := x509.ParseCertificate(cert.Certificate[0])
		if err != nil {
			return tls.Certificate{}, fmt.Errorf("zappqtls: parse leaf certificate: %w", err)
		}
		cert.Leaf = leaf
	}
	if err := ValidateMLDSACertificate(cert); err != nil {
		return tls.Certificate{}, err
	}
	return cert, nil
}

// LoadServerConfig builds a fail-closed Pure-PQ TLS 1.3 mTLS server config
// requiring verified ML-DSA client certificates and MLKEM1024 only.
func LoadServerConfig(certPath, keyPath, caPath string) (*tls.Config, error) {
	cert, err := loadMLDSAKeyPair(certPath, keyPath)
	if err != nil {
		return nil, err
	}
	caPool, err := loadCAPool(caPath)
	if err != nil {
		return nil, err
	}
	return &tls.Config{
		Certificates:           []tls.Certificate{cert},
		ClientCAs:              caPool,
		ClientAuth:             tls.RequireAndVerifyClientCert,
		MinVersion:             tls.VersionTLS13,
		MaxVersion:             tls.VersionTLS13,
		SessionTicketsDisabled: true,
		CurvePreferences:       append([]tls.CurveID(nil), PQCurves...),
		VerifyConnection:       VerifyPQConnection,
	}, nil
}

// LoadClientConfig builds a fail-closed Pure-PQ TLS 1.3 mTLS client config
// authenticating with an ML-DSA client certificate and verifying the server
// against caPath with MLKEM1024 only.
func LoadClientConfig(caPath, certPath, keyPath, serverName string) (*tls.Config, error) {
	caPool, err := loadCAPool(caPath)
	if err != nil {
		return nil, err
	}
	cert, err := loadMLDSAKeyPair(certPath, keyPath)
	if err != nil {
		return nil, err
	}
	return &tls.Config{
		RootCAs:                caPool,
		Certificates:           []tls.Certificate{cert},
		ServerName:             strings.TrimSpace(serverName),
		MinVersion:             tls.VersionTLS13,
		MaxVersion:             tls.VersionTLS13,
		SessionTicketsDisabled: true,
		CurvePreferences:       append([]tls.CurveID(nil), PQCurves...),
		VerifyConnection:       VerifyPQConnection,
	}, nil
}

// ResolveEnvPaths resolves CA, cert, and key paths from explicit overrides,
// HANZO_ZAP_TLS_*, HANZO_PQ_TLS_DIR, or a mounted DefaultPQTLSDIR bundle.
// anyConfigured is true whenever any TLS path, directory, mounted bundle, or a
// non-false HANZO_ZAP_REQUIRE_PQ setting is present.
func ResolveEnvPaths(caOverride, certOverride, keyOverride string) (caPath, certPath, keyPath string, anyConfigured bool) {
	caPath = firstNonEmpty(caOverride, os.Getenv(EnvZAPTLSCA))
	certPath = firstNonEmpty(certOverride, os.Getenv(EnvZAPTLSCert))
	keyPath = firstNonEmpty(keyOverride, os.Getenv(EnvZAPTLSKey))
	dir := strings.TrimSpace(os.Getenv(EnvPQTLSDIR))
	if dir == "" && caPath == "" && certPath == "" && keyPath == "" && probePQTLSDir != "" {
		if _, err := os.Stat(probePQTLSDir); err == nil {
			dir = probePQTLSDir
		}
	}
	requireSet, requirePQ, reqErr := requirePQConfig()

	anyConfigured = caPath != "" || certPath != "" || keyPath != "" || dir != "" || (requireSet && requirePQ) || reqErr != nil
	if dir != "" {
		if caPath == "" {
			caPath = filepath.Join(dir, "ca.crt")
		}
		if certPath == "" {
			certPath = filepath.Join(dir, "tls.crt")
		}
		if keyPath == "" {
			keyPath = filepath.Join(dir, "tls.key")
		}
	}
	return caPath, certPath, keyPath, anyConfigured
}

// ServerConfigFromEnv loads a fail-closed Pure-PQ mTLS server config from
// HANZO_ZAP_TLS_*, HANZO_PQ_TLS_DIR, or /etc/hanzo/pq-zap-tls.
//
// Silent plaintext TCP fallback is forbidden: when PQ TLS is enabled or
// expected (including unset HANZO_ZAP_REQUIRE_PQ without certificates, partial
// TLS configuration, invalid HANZO_ZAP_REQUIRE_PQ, or mounted invalid certs), it
// returns an error rather than (nil, nil). Plaintext (nil, nil) is returned ONLY
// when HANZO_ZAP_REQUIRE_PQ is explicitly set to "false" with no TLS paths.
func ServerConfigFromEnv() (*tls.Config, error) {
	requireSet, requirePQ, reqErr := requirePQConfig()
	if reqErr != nil {
		return nil, reqErr
	}
	caPath, certPath, keyPath, configured := ResolveEnvPaths("", "", "")
	if !configured {
		if requireSet && !requirePQ {
			return nil, nil
		}
		return nil, fmt.Errorf("zappqtls: Pure-PQ mTLS is required (set %s/%s/%s, %s, or mount %s; set %s=false only for explicit plaintext dev)",
			EnvZAPTLSCA, EnvZAPTLSCert, EnvZAPTLSKey, EnvPQTLSDIR, DefaultPQTLSDIR, EnvZAPRequirePQ)
	}
	return LoadServerConfig(certPath, keyPath, caPath)
}

// ServerConfigForListen loads a fail-closed Pure-PQ mTLS server config for a
// TCP ZAP listener. Any configured TLS env/dir/bundle, HANZO_ZAP_REQUIRE_PQ=true
// (or invalid), or non-loopback listen address fails closed unless valid Pure-PQ
// ML-DSA mTLS certificates load (or HANZO_ZAP_REQUIRE_PQ is explicitly "false"
// with zero partial TLS config). Loopback-only listeners (127.0.0.1/localhost/::1)
// return (nil, nil) when unconfigured so in-process loopback tests stay self-contained.
func ServerConfigForListen(listen string) (*tls.Config, error) {
	requireSet, requirePQ, reqErr := requirePQConfig()
	if reqErr != nil {
		return nil, reqErr
	}
	caPath, certPath, keyPath, configured := ResolveEnvPaths("", "", "")
	if configured {
		return LoadServerConfig(certPath, keyPath, caPath)
	}
	if requireSet && !requirePQ {
		return nil, nil
	}
	if strings.TrimSpace(listen) == "" || !IsLoopbackAddr(listen) {
		return nil, fmt.Errorf("zappqtls: non-loopback ZAP TCP listener %q requires Pure-PQ mTLS (set %s/%s/%s or %s; silent plaintext fallback is forbidden)",
			listen, EnvZAPTLSCA, EnvZAPTLSCert, EnvZAPTLSKey, EnvPQTLSDIR)
	}
	return nil, nil
}

// IsLoopbackAddr reports whether addr (host:port or bare host) refers to a
// loopback interface (localhost, 127.0.0.0/8, or ::1).
func IsLoopbackAddr(addr string) bool {
	addr = strings.TrimSpace(addr)
	if addr == "" {
		return true
	}
	host := addr
	if h, _, err := net.SplitHostPort(addr); err == nil {
		host = h
	}
	host = strings.Trim(host, "[]")
	if strings.EqualFold(host, "localhost") {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if s := strings.TrimSpace(v); s != "" {
			return s
		}
	}
	return ""
}

func requirePQConfig() (set bool, required bool, err error) {
	v := strings.TrimSpace(os.Getenv(EnvZAPRequirePQ))
	if v == "" {
		return false, false, nil
	}
	b, err := strconv.ParseBool(v)
	if err != nil {
		return true, true, fmt.Errorf("zappqtls: invalid %s=%q: %w", EnvZAPRequirePQ, v, err)
	}
	return true, b, nil
}
