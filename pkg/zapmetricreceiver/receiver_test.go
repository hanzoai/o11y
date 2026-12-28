// Copyright (C) 2025-2026, Lux Industries Inc. All rights reserved.
// SPDX-License-Identifier: BSD-3-Clause

package zapmetricreceiver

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
	"lux.network/zap"
)

func freePort(t *testing.T) int {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	port := l.Addr().(*net.TCPAddr).Port
	_ = l.Close()
	return port
}

// TestReceiver_DecodesBatch pins the contract: a client that ships a
// MsgMetricBatch ZAP envelope with a JSON MetricBatch payload triggers
// the OnBatch handler exactly once with the decoded batch.
func TestReceiver_DecodesBatch(t *testing.T) {
	var (
		mu   sync.Mutex
		got  *MetricBatch
		done = make(chan struct{}, 1)
	)

	port := freePort(t)
	rcv, err := New(Config{
		Listen: fmt.Sprintf("127.0.0.1:%d", port),
		NodeID: "test-rcv",
		OnBatch: func(_ context.Context, b *MetricBatch) error {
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
		t.Fatalf("new receiver: %v", err)
	}
	defer rcv.Stop()

	// Build a client and ship a hand-rolled batch.
	cli := zap.NewNode(zap.NodeConfig{
		NodeID:      "test-cli",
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

	v := 7.0
	c := uint64(3)
	s := 1.5
	want := MetricBatch{
		AppName:     "test-app",
		Version:     "v1.2.3",
		Resource:    map[string]string{"env": "test"},
		TimestampNs: 12345,
		Families: []MetricFamily{
			{Name: "reqs", Help: "Total reqs", Type: "counter",
				Metrics: []Metric{{Value: &v, Labels: map[string]string{"path": "/"}}}},
			{Name: "lat", Help: "Latency", Type: "histogram",
				Metrics: []Metric{{
					SampleCount: &c, SampleSum: &s,
					Buckets: []Bucket{{UpperBound: 0.1, CumulativeCount: 2}},
				}}},
		},
	}
	payload, err := json.Marshal(want)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}

	const envelopeSize = 16
	b := zap.NewBuilder(envelopeSize + 64 + len(payload))
	root := b.StartObject(envelopeSize)
	root.SetBytes(0, payload)
	root.FinishAsRoot()
	wire := b.FinishWithFlags(MsgMetricBatch << 8)
	msg, err := zap.Parse(wire)
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	peers := cli.Peers()
	if len(peers) == 0 {
		t.Fatal("no peers")
	}
	if err := cli.Send(context.Background(), peers[0], msg); err != nil {
		t.Fatalf("send: %v", err)
	}

	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for batch")
	}

	mu.Lock()
	defer mu.Unlock()

	if got.AppName != want.AppName || got.TimestampNs != want.TimestampNs {
		t.Errorf("meta mismatch: got %+v want %+v", got, want)
	}
	if len(got.Families) != 2 {
		t.Fatalf("families: got %d want 2", len(got.Families))
	}
	if got.Families[0].Type != "counter" || got.Families[0].Metrics[0].Value == nil || *got.Families[0].Metrics[0].Value != 7 {
		t.Errorf("counter family wrong: %+v", got.Families[0])
	}
	if got.Families[1].Type != "histogram" || len(got.Families[1].Metrics[0].Buckets) != 1 {
		t.Errorf("histogram family wrong: %+v", got.Families[1])
	}

	batches, errs := rcv.Stats()
	if batches != 1 || errs != 0 {
		t.Errorf("stats: got batches=%d errors=%d want 1/0", batches, errs)
	}
}

// TestReceiver_DecodeError increments the error counter and skips the
// handler when the payload isn't valid JSON.
func TestReceiver_DecodeError(t *testing.T) {
	var called bool
	port := freePort(t)
	rcv, err := New(Config{
		Listen: fmt.Sprintf("127.0.0.1:%d", port),
		NodeID: "test-rcv-err",
		OnBatch: func(_ context.Context, _ *MetricBatch) error {
			called = true
			return nil
		},
	})
	if err != nil {
		t.Fatalf("new receiver: %v", err)
	}
	defer rcv.Stop()

	cli := zap.NewNode(zap.NodeConfig{
		NodeID:      "test-cli-err",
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

	const envelopeSize = 16
	payload := []byte("not-json")
	b := zap.NewBuilder(envelopeSize + 64 + len(payload))
	root := b.StartObject(envelopeSize)
	root.SetBytes(0, payload)
	root.FinishAsRoot()
	msg, _ := zap.Parse(b.FinishWithFlags(MsgMetricBatch << 8))
	peers := cli.Peers()
	if err := cli.Send(context.Background(), peers[0], msg); err != nil {
		t.Fatalf("send: %v", err)
	}

	// Allow some time for the receiver loop to process.
	time.Sleep(300 * time.Millisecond)

	if called {
		t.Error("OnBatch fired despite decode error")
	}
	batches, errs := rcv.Stats()
	if batches != 0 || errs != 1 {
		t.Errorf("stats: got batches=%d errors=%d want 0/1", batches, errs)
	}
}

// TestReceiver_MsgTypeStable pins the wire ID with luxfi/metric.
func TestReceiver_MsgTypeStable(t *testing.T) {
	if MsgMetricBatch != 2 {
		t.Fatalf("MsgMetricBatch drift: got %d want 2", MsgMetricBatch)
	}
	if p, err := portOf(""); err != nil || p != 4319 {
		t.Fatalf("portOf(\"\") = (%d, %v), want (4319, nil)", p, err)
	}
}

func generateMetricMLDSAPKI(t *testing.T) (caPath, certPath, keyPath string) {
	t.Helper()
	dir := t.TempDir()
	caKey, err := mldsa.GenerateKey(mldsa.MLDSA65())
	if err != nil {
		t.Fatal(err)
	}
	caTmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "Hanzo Metric Receiver Pure-PQ CA"},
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
	caPath, certPath, keyPath := generateMetricMLDSAPKI(t)
	t.Setenv(zappqtls.EnvZAPTLSCA, caPath)
	t.Setenv(zappqtls.EnvZAPTLSCert, certPath)
	t.Setenv(zappqtls.EnvZAPTLSKey, keyPath)

	var (
		mu   sync.Mutex
		got  *MetricBatch
		done = make(chan struct{}, 1)
	)
	port := freePort(t)
	rcv, err := New(Config{
		Listen: fmt.Sprintf("127.0.0.1:%d", port),
		OnBatch: func(_ context.Context, b *MetricBatch) error {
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
		t.Fatalf("New: %v", err)
	}
	defer rcv.Stop()

	cliTLS, err := zappqtls.LoadClientConfig(caPath, certPath, keyPath, "o11y-ingest.hanzo.svc.cluster.local")
	if err != nil {
		t.Fatalf("LoadClientConfig: %v", err)
	}
	cli := zap.NewNode(zap.NodeConfig{
		NodeID:      "pq-metric-cli",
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
	v := 42.0
	payload, _ := json.Marshal(MetricBatch{
		AppName:     "hanzo-cloud",
		TimestampNs: time.Now().UnixNano(),
		Families: []MetricFamily{{
			Name:    "pq_metric_up",
			Type:    "gauge",
			Metrics: []Metric{{Value: &v}},
		}},
	})
	b := zap.NewBuilder(128 + len(payload))
	root := b.StartObject(16)
	root.SetBytes(0, payload)
	root.FinishAsRoot()
	msg, err := zap.Parse(b.FinishWithFlags(MsgMetricBatch << 8))
	if err != nil {
		t.Fatal(err)
	}
	if err := cli.Send(context.Background(), peerID, msg); err != nil {
		t.Fatalf("Send: %v", err)
	}

	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for metric batch over PQ-mTLS")
	}
	mu.Lock()
	if got == nil || len(got.Families) != 1 || got.Families[0].Name != "pq_metric_up" {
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
		t.Fatal("expected hybrid X25519MLKEM768 client to be rejected")
	}
}

func TestMetricReceiverFailClosedNonLoopbackWithoutCerts(t *testing.T) {
	t.Setenv(zappqtls.EnvZAPTLSCA, "")
	t.Setenv(zappqtls.EnvZAPTLSCert, "")
	t.Setenv(zappqtls.EnvZAPTLSKey, "")
	t.Setenv(zappqtls.EnvPQTLSDIR, "")
	t.Setenv(zappqtls.EnvZAPRequirePQ, "")

	port := freePort(t)
	if rcv, err := New(Config{
		Listen:  fmt.Sprintf("0.0.0.0:%d", port),
		OnBatch: func(context.Context, *MetricBatch) error { return nil },
	}); err == nil {
		rcv.Stop()
		t.Fatal("expected non-loopback zapmetricreceiver without PQ mTLS certs to fail closed")
	}
}
