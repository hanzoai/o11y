// Copyright (C) 2025-2026, Lux Industries Inc. All rights reserved.
// SPDX-License-Identifier: BSD-3-Clause

package zapreceiver_test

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

	"hanzo.ai/o11y/pkg/zappqtls"
	"hanzo.ai/o11y/pkg/zapreceiver"
	"lux.network/zap"
)

// TestReceiverIngestsZAPSpanBatch sends a hand-built SpanBatch envelope
// over ZAP and asserts the receiver's Handler is called with the same
// content. End-to-end smoke for the trace transport.
func TestReceiverIngestsZAPSpanBatch(t *testing.T) {
	var (
		mu   sync.Mutex
		got  *zapreceiver.SpanBatch
		done = make(chan struct{}, 1)
	)

	port := freePort(t)
	rcv, err := zapreceiver.New(zapreceiver.Config{
		Listen: fmt.Sprintf("127.0.0.1:%d", port),
		OnBatch: func(_ context.Context, b *zapreceiver.SpanBatch) error {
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
		t.Fatalf("receiver: %v", err)
	}
	defer rcv.Stop()

	// Build a synthetic SpanBatch + ZAP envelope by hand — no luxfi/trace
	// dependency required for the test.
	batch := zapreceiver.SpanBatch{
		AppName: "test-service",
		Version: "v0.1.0",
		Resource: map[string]string{
			"service.name": "test-service",
		},
		Spans: []zapreceiver.Span{
			{
				TraceID:     "0102030405060708090a0b0c0d0e0f10",
				SpanID:      "1112131415161718",
				Name:        "test-span",
				Kind:        "internal",
				StartUnixNs: 1700000000000000000,
				EndUnixNs:   1700000000000001000,
			},
		},
	}
	payload, err := json.Marshal(&batch)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}

	b := zap.NewBuilder(128 + len(payload))
	root := b.StartObject(16)
	root.SetBytes(0, payload)
	root.FinishAsRoot()
	wire := b.FinishWithFlags(zapreceiver.MsgSpanBatch << 8)

	// Client side: connect a one-shot ZAP node, send the envelope.
	cli := zap.NewNode(zap.NodeConfig{
		NodeID:      "test-client",
		ServiceType: "_o11y._tcp",
		Port:        0,
		NoDiscovery: true,
	})
	if err := cli.Start(); err != nil {
		t.Fatalf("client start: %v", err)
	}
	defer cli.Stop()

	if err := cli.ConnectDirect(fmt.Sprintf("127.0.0.1:%d", port)); err != nil {
		t.Fatalf("connect: %v", err)
	}
	peers := cli.Peers()
	if len(peers) == 0 {
		t.Fatal("no peer after connect")
	}
	msg, err := zap.Parse(wire)
	if err != nil {
		t.Fatalf("parse outgoing: %v", err)
	}
	if err := cli.Send(context.Background(), peers[0], msg); err != nil {
		t.Fatalf("send: %v", err)
	}

	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for OnBatch")
	}

	mu.Lock()
	defer mu.Unlock()
	if got == nil {
		t.Fatal("OnBatch never called")
	}
	if got.AppName != batch.AppName || got.Version != batch.Version {
		t.Fatalf("metadata mismatch: got %+v want %+v", got, batch)
	}
	if len(got.Spans) != 1 || got.Spans[0].TraceID != batch.Spans[0].TraceID {
		t.Fatalf("span mismatch: got %+v", got.Spans)
	}

	batches, dropped := rcv.Stats()
	if batches != 1 || dropped != 0 {
		t.Fatalf("stats: batches=%d dropped=%d", batches, dropped)
	}
}

func freePort(t *testing.T) int {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	port := l.Addr().(*net.TCPAddr).Port
	if err := l.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}
	return port
}

func generateSpanMLDSAPKI(t *testing.T) (caPath, certPath, keyPath string) {
	t.Helper()
	dir := t.TempDir()
	caKey, err := mldsa.GenerateKey(mldsa.MLDSA65())
	if err != nil {
		t.Fatal(err)
	}
	caTmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "Hanzo Span Receiver Pure-PQ CA"},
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
	caPath, certPath, keyPath := generateSpanMLDSAPKI(t)
	t.Setenv(zappqtls.EnvZAPTLSCA, caPath)
	t.Setenv(zappqtls.EnvZAPTLSCert, certPath)
	t.Setenv(zappqtls.EnvZAPTLSKey, keyPath)

	var (
		mu   sync.Mutex
		got  *zapreceiver.SpanBatch
		done = make(chan struct{}, 1)
	)
	port := freePort(t)
	rcv, err := zapreceiver.New(zapreceiver.Config{
		Listen: fmt.Sprintf("127.0.0.1:%d", port),
		OnBatch: func(_ context.Context, b *zapreceiver.SpanBatch) error {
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
		t.Fatalf("zapreceiver.New: %v", err)
	}
	defer rcv.Stop()

	cliTLS, err := zappqtls.LoadClientConfig(caPath, certPath, keyPath, "o11y-ingest.hanzo.svc.cluster.local")
	if err != nil {
		t.Fatalf("LoadClientConfig: %v", err)
	}
	cli := zap.NewNode(zap.NodeConfig{
		NodeID:      "pq-span-cli",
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
	payload, _ := json.Marshal(zapreceiver.SpanBatch{
		AppName: "hanzo-cloud",
		Spans:   []zapreceiver.Span{{TraceID: "0102030405060708090a0b0c0d0e0f10", SpanID: "1112131415161718", Name: "pq-op", StartUnixNs: 1, EndUnixNs: 2}},
	})
	b := zap.NewBuilder(128 + len(payload))
	root := b.StartObject(16)
	root.SetBytes(0, payload)
	root.FinishAsRoot()
	msg, err := zap.Parse(b.FinishWithFlags(zapreceiver.MsgSpanBatch << 8))
	if err != nil {
		t.Fatal(err)
	}
	if err := cli.Send(context.Background(), peerID, msg); err != nil {
		t.Fatalf("Send: %v", err)
	}

	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for span batch over PQ-mTLS")
	}
	mu.Lock()
	if got == nil || len(got.Spans) != 1 || got.Spans[0].Name != "pq-op" {
		mu.Unlock()
		t.Fatalf("unexpected batch: %+v", got)
	}
	mu.Unlock()

	p256TLS := cliTLS.Clone()
	p256TLS.CurvePreferences = []tls.CurveID{tls.CurveP256}
	p256TLS.VerifyConnection = nil
	conn, err := tls.Dial("tcp", fmt.Sprintf("127.0.0.1:%d", port), p256TLS)
	if err == nil {
		_ = conn.Close()
		t.Fatal("expected P-256 client to be rejected")
	}
	if !strings.Contains(err.Error(), "handshake failure") {
		t.Fatalf("expected handshake failure (alert 40), got: %v", err)
	}

	hybridTLS := cliTLS.Clone()
	hybridTLS.CurvePreferences = []tls.CurveID{tls.X25519MLKEM768}
	hybridTLS.VerifyConnection = nil
	if hConn, err := tls.Dial("tcp", fmt.Sprintf("127.0.0.1:%d", port), hybridTLS); err == nil {
		_ = hConn.Close()
		t.Fatal("expected hybrid X25519MLKEM768 client to be rejected (Pure MLKEM1024 only)")
	}
}

func TestReceiverFailClosedNonLoopbackWithoutCerts(t *testing.T) {
	t.Setenv(zappqtls.EnvZAPTLSCA, "")
	t.Setenv(zappqtls.EnvZAPTLSCert, "")
	t.Setenv(zappqtls.EnvZAPTLSKey, "")
	t.Setenv(zappqtls.EnvPQTLSDIR, "")
	t.Setenv(zappqtls.EnvZAPRequirePQ, "")

	port := freePort(t)
	if rcv, err := zapreceiver.New(zapreceiver.Config{
		Listen:  fmt.Sprintf("0.0.0.0:%d", port),
		OnBatch: func(context.Context, *zapreceiver.SpanBatch) error { return nil },
	}); err == nil {
		rcv.Stop()
		t.Fatal("expected non-loopback zapreceiver without PQ mTLS certs to fail closed")
	}
}
