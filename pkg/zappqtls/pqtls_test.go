// Copyright (C) 2025-2026, Hanzo AI Inc. All rights reserved.
// SPDX-License-Identifier: BSD-3-Clause

package zappqtls

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/mldsa"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"math/big"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func generateMLDSA65PKI(t *testing.T) (dir, caPath, certPath, keyPath string) {
	t.Helper()
	dir = t.TempDir()

	caKey, err := mldsa.GenerateKey(mldsa.MLDSA65())
	if err != nil {
		t.Fatalf("generate ML-DSA-65 CA key: %v", err)
	}
	caTmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "Hanzo Internal Pure-PQ ML-DSA-65 CA"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(24 * time.Hour),
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageCRLSign,
		BasicConstraintsValid: true,
		IsCA:                  true,
	}
	caDER, err := x509.CreateCertificate(rand.Reader, caTmpl, caTmpl, caKey.Public(), caKey)
	if err != nil {
		t.Fatalf("create CA cert: %v", err)
	}
	caCert, err := x509.ParseCertificate(caDER)
	if err != nil {
		t.Fatalf("parse CA cert: %v", err)
	}

	leafKey, err := mldsa.GenerateKey(mldsa.MLDSA65())
	if err != nil {
		t.Fatalf("generate ML-DSA-65 leaf key: %v", err)
	}
	leafTmpl := &x509.Certificate{
		SerialNumber: big.NewInt(2),
		Subject:      pkix.Name{CommonName: "hanzo-pq-zap.internal"},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(24 * time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth, x509.ExtKeyUsageClientAuth},
		DNSNames:     []string{"localhost", "hanzo-pq-zap.internal", "*.hanzo.svc.cluster.local"},
		IPAddresses:  []net.IP{net.ParseIP("127.0.0.1")},
	}
	leafDER, err := x509.CreateCertificate(rand.Reader, leafTmpl, caCert, leafKey.Public(), caKey)
	if err != nil {
		t.Fatalf("create leaf cert: %v", err)
	}
	keyDER, err := x509.MarshalPKCS8PrivateKey(leafKey)
	if err != nil {
		t.Fatalf("marshal leaf key: %v", err)
	}

	caPath = filepath.Join(dir, "ca.crt")
	certPath = filepath.Join(dir, "tls.crt")
	keyPath = filepath.Join(dir, "tls.key")
	if err := os.WriteFile(caPath, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: caDER}), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(certPath, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: leafDER}), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(keyPath, pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: keyDER}), 0o600); err != nil {
		t.Fatal(err)
	}
	return dir, caPath, certPath, keyPath
}

func generateP256Cert(t *testing.T) (caPath, certPath, keyPath string) {
	t.Helper()
	dir := t.TempDir()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "p256-test"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(time.Hour),
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageDigitalSignature,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth, x509.ExtKeyUsageClientAuth},
		BasicConstraintsValid: true,
		IsCA:                  true,
		DNSNames:              []string{"localhost"},
		IPAddresses:           []net.IP{net.ParseIP("127.0.0.1")},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, key.Public(), key)
	if err != nil {
		t.Fatal(err)
	}
	keyDER, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	caPath = filepath.Join(dir, "ca.crt")
	certPath = filepath.Join(dir, "tls.crt")
	keyPath = filepath.Join(dir, "tls.key")
	certPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
	if err := os.WriteFile(caPath, certPEM, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(certPath, certPEM, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(keyPath, pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: keyDER}), 0o600); err != nil {
		t.Fatal(err)
	}
	return caPath, certPath, keyPath
}

func TestPurePQMTLSHandshakeAndRejectsP256(t *testing.T) {
	_, caPath, certPath, keyPath := generateMLDSA65PKI(t)

	srvCfg, err := LoadServerConfig(certPath, keyPath, caPath)
	if err != nil {
		t.Fatalf("LoadServerConfig: %v", err)
	}
	cliCfg, err := LoadClientConfig(caPath, certPath, keyPath, "o11y-ingest.hanzo.svc.cluster.local")
	if err != nil {
		t.Fatalf("LoadClientConfig: %v", err)
	}

	ln, err := tls.Listen("tcp", "127.0.0.1:0", srvCfg)
	if err != nil {
		t.Fatalf("tls.Listen: %v", err)
	}
	defer ln.Close()

	done := make(chan struct{})
	go func() {
		defer close(done)
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func(conn net.Conn) {
				defer conn.Close()
				_ = conn.(*tls.Conn).Handshake()
			}(c)
		}
	}()

	// 1. Valid Pure-PQ mTLS handshake succeeds with approved PQ KEM + ML-DSA-65.
	conn, err := tls.Dial("tcp", ln.Addr().String(), cliCfg)
	if err != nil {
		t.Fatalf("Pure-PQ mTLS dial failed: %v", err)
	}
	cs := conn.ConnectionState()
	_ = conn.Close()
	if cs.Version != tls.VersionTLS13 {
		t.Fatalf("TLS version = 0x%04x, want TLS 1.3", cs.Version)
	}
	if !IsPQCurve(cs.CurveID) || cs.CurveID != tls.MLKEM1024 {
		t.Fatalf("CurveID = %v, want pure MLKEM1024", cs.CurveID)
	}

	// 1b. Hybrid X25519MLKEM768-only client MUST be rejected fail-closed (Pure MLKEM1024 only).
	hybridCli := cliCfg.Clone()
	hybridCli.CurvePreferences = []tls.CurveID{tls.X25519MLKEM768}
	hybridCli.VerifyConnection = nil
	if hConn, err := tls.Dial("tcp", ln.Addr().String(), hybridCli); err == nil {
		_ = hConn.Close()
		t.Fatal("expected hybrid X25519MLKEM768 client to be rejected fail-closed")
	}

	// 2. Classical P-256 client MUST be rejected with TLS handshake failure (alert 40).
	p256Cli := cliCfg.Clone()
	p256Cli.CurvePreferences = []tls.CurveID{tls.CurveP256}
	p256Cli.VerifyConnection = nil
	badConn, err := tls.Dial("tcp", ln.Addr().String(), p256Cli)
	if err == nil {
		_ = badConn.Close()
		t.Fatal("expected P-256 client to be rejected fail-closed")
	}
	if !strings.Contains(err.Error(), "handshake failure") {
		t.Fatalf("expected TLS alert 40 handshake failure for P-256 client, got: %v", err)
	}

	// 3. Client without client certificate MUST be rejected by RequireAndVerifyClientCert.
	noCertCli := cliCfg.Clone()
	noCertCli.Certificates = nil
	noCertConn, err := tls.Dial("tcp", ln.Addr().String(), noCertCli)
	if err == nil {
		// In TLS 1.3 client cert alert arrives on first Read after Handshake.
		buf := make([]byte, 1)
		_ = noCertConn.SetReadDeadline(time.Now().Add(2 * time.Second))
		_, err = noCertConn.Read(buf)
		_ = noCertConn.Close()
	}
	if err == nil {
		t.Fatal("expected client without mTLS certificate to be rejected")
	}

	_ = ln.Close()
	<-done
}

func TestRejectsP256CertAndPartialEnv(t *testing.T) {
	caPath, certPath, keyPath := generateP256Cert(t)
	if _, err := LoadServerConfig(certPath, keyPath, caPath); err == nil {
		t.Fatal("expected LoadServerConfig to reject classical P-256 certificate")
	}
	if _, err := LoadClientConfig(caPath, certPath, keyPath, "localhost"); err == nil {
		t.Fatal("expected LoadClientConfig to reject classical P-256 certificate")
	}

	origProbe := probePQTLSDir
	probePQTLSDir = ""
	t.Cleanup(func() { probePQTLSDir = origProbe })

	// Partial env fails closed.
	t.Setenv(EnvZAPTLSCA, caPath)
	t.Setenv(EnvZAPTLSCert, "")
	t.Setenv(EnvZAPTLSKey, "")
	t.Setenv(EnvPQTLSDIR, "")
	t.Setenv(EnvZAPRequirePQ, "")
	if _, err := ServerConfigFromEnv(); err == nil {
		t.Fatal("expected ServerConfigFromEnv to fail closed on partial env")
	}

	// Even with HANZO_ZAP_REQUIRE_PQ=false, partial TLS env MUST still fail closed.
	t.Setenv(EnvZAPRequirePQ, "false")
	if _, err := ServerConfigFromEnv(); err == nil {
		t.Fatal("expected ServerConfigFromEnv to fail closed on partial env even when HANZO_ZAP_REQUIRE_PQ=false")
	}

	// HANZO_ZAP_REQUIRE_PQ=true without certs fails closed.
	t.Setenv(EnvZAPTLSCA, "")
	t.Setenv(EnvZAPRequirePQ, "true")
	if _, err := ServerConfigFromEnv(); err == nil {
		t.Fatal("expected ServerConfigFromEnv to fail closed when HANZO_ZAP_REQUIRE_PQ=true without certs")
	}

	// Invalid HANZO_ZAP_REQUIRE_PQ fails closed.
	t.Setenv(EnvZAPRequirePQ, "maybe")
	if _, err := ServerConfigFromEnv(); err == nil {
		t.Fatal("expected ServerConfigFromEnv to fail closed on invalid HANZO_ZAP_REQUIRE_PQ")
	}

	// Unset env fails closed (ZERO silent plaintext TCP fallback).
	t.Setenv(EnvZAPRequirePQ, "")
	if cfg, err := ServerConfigFromEnv(); err == nil || cfg != nil {
		t.Fatalf("expected ServerConfigFromEnv to fail closed on empty env, got (%v, %v)", cfg, err)
	}

	// Mounted default PQ TLS dir with missing files fails closed even when env is unset.
	probePQTLSDir = t.TempDir()
	if _, err := ServerConfigFromEnv(); err == nil {
		t.Fatal("expected ServerConfigFromEnv to fail closed when mounted default PQ dir lacks certs")
	}
	probePQTLSDir = ""

	// Non-loopback listener fails closed when unconfigured, while loopback returns (nil, nil).
	for _, nonLoop := range []string{"", ":4317", "0.0.0.0:4319", "[::]:4318"} {
		if _, err := ServerConfigForListen(nonLoop); err == nil {
			t.Fatalf("expected ServerConfigForListen(%q) to fail closed when unconfigured", nonLoop)
		}
	}
	cfg, err := ServerConfigForListen("127.0.0.1:4317")
	if err != nil || cfg != nil {
		t.Fatalf("expected loopback ServerConfigForListen to return (nil, nil) when unconfigured, got (%v, %v)", cfg, err)
	}

	// Explicit HANZO_ZAP_REQUIRE_PQ=false with zero TLS paths returns (nil, nil).
	t.Setenv(EnvZAPRequirePQ, "false")
	cfg, err = ServerConfigFromEnv()
	if err != nil || cfg != nil {
		t.Fatalf("expected (nil, nil) when HANZO_ZAP_REQUIRE_PQ=false explicitly, got (%v, %v)", cfg, err)
	}
}

func TestIsLoopbackAddr(t *testing.T) {
	for _, addr := range []string{"127.0.0.1:4318", "localhost:4317", "[::1]:4319", "127.0.0.1", "::1", ""} {
		if !IsLoopbackAddr(addr) {
			t.Errorf("IsLoopbackAddr(%q) = false, want true", addr)
		}
	}
	for _, addr := range []string{"o11y-ingest.hanzo.svc.cluster.local:4318", "10.0.0.19:4317", "0.0.0.0:4318", ":4317", "[::]:4318", "cloud:4319"} {
		if IsLoopbackAddr(addr) {
			t.Errorf("IsLoopbackAddr(%q) = true, want false", addr)
		}
	}
}
