// Copyright 2026 Hanzo AI Inc. All Rights Reserved.
// SPDX-License-Identifier: BSD-3-Clause

package datastoretelemetrystore

import (
	"context"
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

	datastore "github.com/hanzo-ds/go"
	"hanzo.ai/o11y/pkg/zappqtls"
)

func isolateTLSEnv(t *testing.T) {
	t.Helper()
	origO11y, origDef := probeO11yTLSDir, probeDefaultTLSDir
	probeO11yTLSDir = ""
	probeDefaultTLSDir = ""
	t.Cleanup(func() {
		probeO11yTLSDir = origO11y
		probeDefaultTLSDir = origDef
		RegisterZTDialer(nil)
	})
	for _, k := range []string{
		envDatastoreTLS,
		envO11yDatastoreTLSDir, envO11yDatastoreTLSCert, envO11yDatastoreTLSKey, envO11yDatastoreTLSCA, envO11yDatastoreTLSServerName,
		envDatastoreTLSDir, envDatastoreTLSCert, envDatastoreTLSKey, envDatastoreTLSCA, envDatastoreTLSServerName,
		envZAPTLSServerName,
		zappqtls.EnvZAPTLSCA, zappqtls.EnvZAPTLSCert, zappqtls.EnvZAPTLSKey, zappqtls.EnvPQTLSDIR, zappqtls.EnvZAPRequirePQ,
	} {
		t.Setenv(k, "")
	}
}

func generateTestMLDSAPKI(t *testing.T, cn string, dnsNames []string) (dir, caPath, certPath, keyPath string) {
	t.Helper()
	dir = t.TempDir()

	caKey, err := mldsa.GenerateKey(mldsa.MLDSA65())
	if err != nil {
		t.Fatalf("generate ML-DSA-65 CA key: %v", err)
	}
	caTmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "Hanzo Test Pure-PQ CA"},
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
		Subject:      pkix.Name{CommonName: cn},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(24 * time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth, x509.ExtKeyUsageClientAuth},
		DNSNames:     dnsNames,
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

func generateTestP256PKI(t *testing.T) (dir string) {
	t.Helper()
	dir = t.TempDir()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "o11y"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(time.Hour),
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageDigitalSignature,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth, x509.ExtKeyUsageClientAuth},
		BasicConstraintsValid: true,
		IsCA:                  true,
		DNSNames:              []string{"datastore.hanzo.svc.cluster.local", "datastore.zt"},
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
	certPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
	if err := os.WriteFile(filepath.Join(dir, "ca.crt"), certPEM, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "tls.crt"), certPEM, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "tls.key"), pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: keyDER}), 0o600); err != nil {
		t.Fatal(err)
	}
	return dir
}

func TestParseDSNWithPurePQTLSAndZTDialer(t *testing.T) {
	isolateTLSEnv(t)
	dir, caPath, certPath, keyPath := generateTestMLDSAPKI(t, "o11y", []string{
		"datastore.hanzo.svc.cluster.local",
		"datastore.zt",
		"hanzo-pq-zap.internal",
		"localhost",
	})

	// 1. tcps://:9440 loads Pure-PQ mTLS from O11Y_DATASTORE_TLS_DIR and reconciles CN auth.
	t.Setenv(envO11yDatastoreTLSDir, dir)
	opts, err := parseDSNWithZT("tcps://datastore.hanzo.svc.cluster.local:9440")
	if err != nil {
		t.Fatalf("parseDSNWithZT tcps: %v", err)
	}
	if opts.Protocol != datastore.Native {
		t.Fatalf("Protocol = %v, want Native", opts.Protocol)
	}
	if opts.TLS == nil || opts.TLS.MinVersion != tls.VersionTLS13 || opts.TLS.MaxVersion != tls.VersionTLS13 {
		t.Fatalf("expected TLS 1.3 Pure-PQ config, got %+v", opts.TLS)
	}
	if opts.Auth.Username != "o11y" || opts.Auth.Password != "" {
		t.Fatalf("CN auth = (%q, %q), want (o11y, '')", opts.Auth.Username, opts.Auth.Password)
	}

	// 2. Explicit username matching CN clears password (ClickHouse ssl_certificates requirement).
	opts2, err := parseDSNWithZT("clickhouses://o11y:secret@datastore.hanzo.svc.cluster.local:9440?tls_dir=" + dir)
	if err != nil {
		t.Fatalf("parseDSNWithZT clickhouses: %v", err)
	}
	if opts2.Auth.Username != "o11y" || opts2.Auth.Password != "" {
		t.Fatalf("matching CN auth = (%q, %q), want (o11y, '')", opts2.Auth.Username, opts2.Auth.Password)
	}
	if _, leaked := opts2.Settings["tls_dir"]; leaked {
		t.Fatal("tls_dir query param leaked into ClickHouse settings")
	}

	// 3. tcps+zt://datastore wraps ZT DialContext with a live Pure-PQ TLS 1.3 mTLS handshake!
	srvTLS, err := zappqtls.LoadServerConfig(certPath, keyPath, caPath)
	if err != nil {
		t.Fatalf("LoadServerConfig: %v", err)
	}
	ln, err := tls.Listen("tcp", "127.0.0.1:0", srvTLS)
	if err != nil {
		t.Fatalf("tls.Listen: %v", err)
	}
	defer func() { _ = ln.Close() }()

	serverErrCh := make(chan error, 1)
	go func() {
		conn, err := ln.Accept()
		if err != nil {
			serverErrCh <- err
			return
		}
		defer func() { _ = conn.Close() }()
		serverErrCh <- conn.(*tls.Conn).Handshake()
	}()

	RegisterZTDialer(func(ctx context.Context, service string) (net.Conn, error) {
		if service != "datastore" {
			t.Errorf("unexpected ZT service %q, want datastore", service)
		}
		return (&net.Dialer{}).DialContext(ctx, "tcp", ln.Addr().String())
	})

	ztOpts, err := parseDSNWithZT("tcps+zt://datastore?tls_server_name=datastore.zt")
	if err != nil {
		t.Fatalf("parseDSNWithZT tcps+zt: %v", err)
	}
	if len(ztOpts.Addr) != 1 || ztOpts.Addr[0] != "datastore.zt:9440" {
		t.Fatalf("Addr = %v, want [datastore.zt:9440]", ztOpts.Addr)
	}
	if ztOpts.DialContext == nil {
		t.Fatal("expected wrapped ZT DialContext")
	}
	c, err := ztOpts.DialContext(context.Background(), "datastore.zt:9440")
	if err != nil {
		t.Fatalf("Pure-PQ mTLS over ZT DialContext failed: %v", err)
	}
	tlsConn, ok := c.(*tls.Conn)
	if !ok {
		_ = c.Close()
		t.Fatalf("expected *tls.Conn from ZT DialContext, got %T", c)
	}
	cs := tlsConn.ConnectionState()
	_ = c.Close()
	if err := <-serverErrCh; err != nil {
		t.Fatalf("server Pure-PQ handshake failed: %v", err)
	}
	if cs.Version != tls.VersionTLS13 || !zappqtls.IsPQCurve(cs.CurveID) {
		t.Fatalf("negotiated TLS=0x%04x curve=%v, want TLS 1.3 + PQ KEM", cs.Version, cs.CurveID)
	}
}

func TestParseDSNWithPurePQTLSFailClosed(t *testing.T) {
	isolateTLSEnv(t)

	// 1. HANZO_ZAP_REQUIRE_PQ=true refuses plaintext :9010 and http://:8123.
	t.Setenv(zappqtls.EnvZAPRequirePQ, "true")
	for _, raw := range []string{
		"tcp://datastore.hanzo.svc.cluster.local:9010?username=hanzo",
		"http://datastore.hanzo.svc.cluster.local:8123",
	} {
		if _, err := parseDSNWithZT(raw); err == nil {
			t.Fatalf("expected HANZO_ZAP_REQUIRE_PQ=true to refuse plaintext DSN %q", raw)
		}
	}

	// 2. Secure DSN without certs fails closed.
	t.Setenv(zappqtls.EnvZAPRequirePQ, "")
	if _, err := parseDSNWithZT("tcps://datastore.hanzo.svc.cluster.local:9440"); err == nil {
		t.Fatal("expected secure DSN without certs to fail closed")
	}

	// 3. Classical P-256 certificate fails closed.
	p256Dir := generateTestP256PKI(t)
	t.Setenv(envO11yDatastoreTLSDir, p256Dir)
	_, err := parseDSNWithZT("tcps://datastore.hanzo.svc.cluster.local:9440")
	if err == nil || !strings.Contains(err.Error(), "mldsa.PublicKey") {
		t.Fatalf("expected P-256 cert rejection, got: %v", err)
	}
}
