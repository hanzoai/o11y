// Copyright (C) 2025-2026, Hanzo AI Inc. All rights reserved.
// SPDX-License-Identifier: BSD-3-Clause

package zaplogreceiver_test

import (
	"context"
	"crypto/mldsa"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"math/big"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"hanzo.ai/o11y/pkg/zaplogreceiver"
	"hanzo.ai/o11y/pkg/zappqtls"
	"lux.network/zap"
)

func freePort(t *testing.T) int {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	p := l.Addr().(*net.TCPAddr).Port
	_ = l.Close()
	return p
}

func generatePKI(t *testing.T) (caPath, certPath, keyPath string) {
	t.Helper()
	dir := t.TempDir()
	caKey, err := mldsa.GenerateKey(mldsa.MLDSA65())
	if err != nil {
		t.Fatal(err)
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
		t.Fatal(err)
	}
	caCert, err := x509.ParseCertificate(caDER)
	if err != nil {
		t.Fatal(err)
	}
	leafKey, err := mldsa.GenerateKey(mldsa.MLDSA65())
	if err != nil {
		t.Fatal(err)
	}
	leafTmpl := &x509.Certificate{
		SerialNumber: big.NewInt(2),
		Subject:      pkix.Name{CommonName: "hanzo-pq-zap.internal"},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(24 * time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth, x509.ExtKeyUsageClientAuth},
		DNSNames:     []string{"localhost", "*.hanzo.svc.cluster.local"},
		IPAddresses:  []net.IP{net.ParseIP("127.0.0.1")},
	}
	leafDER, err := x509.CreateCertificate(rand.Reader, leafTmpl, caCert, leafKey.Public(), caKey)
	if err != nil {
		t.Fatal(err)
	}
	keyDER, err := x509.MarshalPKCS8PrivateKey(leafKey)
	if err != nil {
		t.Fatal(err)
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
	return caPath, certPath, keyPath
}

func TestReceiverPurePQMTLSAndRejectsP256(t *testing.T) {
	caPath, certPath, keyPath := generatePKI(t)
	t.Setenv(zappqtls.EnvZAPTLSCA, caPath)
	t.Setenv(zappqtls.EnvZAPTLSCert, certPath)
	t.Setenv(zappqtls.EnvZAPTLSKey, keyPath)

	var (
		mu   sync.Mutex
		got  *zaplogreceiver.LogBatch
		done = make(chan struct{}, 1)
	)
	port := freePort(t)
	rcv, err := zaplogreceiver.New(zaplogreceiver.Config{
		Listen: fmt.Sprintf("127.0.0.1:%d", port),
		OnBatch: func(_ context.Context, b *zaplogreceiver.LogBatch) error {
			mu.Lock()
			got = b
			mu.Unlock()
			select {
			case done <- struct{}{}:
			default:
			}
			return nil
		},
	})
	if err != nil {
		t.Fatalf("zaplogreceiver.New: %v", err)
	}
	defer rcv.Stop()

	cliTLS, err := zappqtls.LoadClientConfig(caPath, certPath, keyPath, "o11y-ingest.hanzo.svc.cluster.local")
	if err != nil {
		t.Fatalf("LoadClientConfig: %v", err)
	}
	cli := zap.NewNode(zap.NodeConfig{
		NodeID:      "pq-log-cli",
		ServiceType: "_o11y._tcp",
		Port:        0,
		NoDiscovery: true,
		TLS:         cliTLS,
	})
	if err := cli.Start(); err != nil {
		t.Fatalf("cli.Start: %v", err)
	}
	defer cli.Stop()

	peerID, err := cli.ConnectDirectID(fmt.Sprintf("127.0.0.1:%d", port))
	if err != nil {
		t.Fatalf("ConnectDirectID PQ-mTLS: %v", err)
	}

	payload, _ := json.Marshal(zaplogreceiver.LogBatch{
		AppName: "hanzo-zen",
		Records: []zaplogreceiver.LogRecord{{TimeUnixNs: time.Now().UnixNano(), Body: "pq-hello"}},
	})
	b := zap.NewBuilder(128 + len(payload))
	root := b.StartObject(16)
	root.SetBytes(0, payload)
	root.FinishAsRoot()
	msg, err := zap.Parse(b.FinishWithFlags(zaplogreceiver.MsgLogBatch << 8))
	if err != nil {
		t.Fatal(err)
	}
	if err := cli.Send(context.Background(), peerID, msg); err != nil {
		t.Fatalf("Send: %v", err)
	}

	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for log batch over PQ-mTLS")
	}
	mu.Lock()
	if got == nil || len(got.Records) != 1 || got.Records[0].Body != "pq-hello" {
		mu.Unlock()
		t.Fatalf("unexpected batch: %+v", got)
	}
	mu.Unlock()

	// P-256 and hybrid X25519MLKEM768 clients rejected fail-closed (Pure MLKEM1024 only).
	p256TLS := cliTLS.Clone()
	p256TLS.CurvePreferences = []tls.CurveID{tls.CurveP256}
	p256TLS.VerifyConnection = nil
	conn, err := tls.Dial("tcp", fmt.Sprintf("127.0.0.1:%d", port), p256TLS)
	if err == nil {
		_ = conn.Close()
		t.Fatal("expected P-256 client to be rejected")
	}
	if !strings.Contains(err.Error(), "handshake failure") {
		t.Fatalf("expected handshake failure (SSL alert 40), got: %v", err)
	}

	hybridTLS := cliTLS.Clone()
	hybridTLS.CurvePreferences = []tls.CurveID{tls.X25519MLKEM768}
	hybridTLS.VerifyConnection = nil
	if hConn, err := tls.Dial("tcp", fmt.Sprintf("127.0.0.1:%d", port), hybridTLS); err == nil {
		_ = hConn.Close()
		t.Fatal("expected hybrid X25519MLKEM768 client to be rejected")
	}
}

func TestLogReceiverFailClosedNonLoopbackWithoutCerts(t *testing.T) {
	t.Setenv(zappqtls.EnvZAPTLSCA, "")
	t.Setenv(zappqtls.EnvZAPTLSCert, "")
	t.Setenv(zappqtls.EnvZAPTLSKey, "")
	t.Setenv(zappqtls.EnvPQTLSDIR, "")
	t.Setenv(zappqtls.EnvZAPRequirePQ, "")

	port := freePort(t)
	if rcv, err := zaplogreceiver.New(zaplogreceiver.Config{
		Listen:  fmt.Sprintf("0.0.0.0:%d", port),
		OnBatch: func(context.Context, *zaplogreceiver.LogBatch) error { return nil },
	}); err == nil {
		rcv.Stop()
		t.Fatal("expected non-loopback zaplogreceiver without PQ mTLS certs to fail closed")
	}
}
