// Copyright (C) 2025-2026, Hanzo AI Inc. All rights reserved.
// SPDX-License-Identifier: BSD-3-Clause

package metrics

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
	"testing"
	"time"

	"hanzo.ai/o11y/pkg/zappqtls"
	luxlog "lux.network/log"
	metric "lux.network/metric"
	zap "lux.network/zap"
)

func freeTCPPort(t *testing.T) int {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := ln.Addr().(*net.TCPAddr).Port
	_ = ln.Close()
	return port
}

func generateMetricsMLDSAPKI(t *testing.T) (caPath, certPath, keyPath string) {
	t.Helper()
	dir := t.TempDir()
	caKey, err := mldsa.GenerateKey(mldsa.MLDSA65())
	if err != nil {
		t.Fatal(err)
	}
	caTmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "Hanzo Metrics Test Pure-PQ CA"},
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
		DNSNames:     []string{"localhost", "o11y-ingest.hanzo.svc.cluster.local"},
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

func TestStartZAPReceiverPurePQMTLSAndRejectsP256(t *testing.T) {
	caPath, certPath, keyPath := generateMetricsMLDSAPKI(t)
	t.Setenv(zappqtls.EnvZAPTLSCA, caPath)
	t.Setenv(zappqtls.EnvZAPTLSCert, certPath)
	t.Setenv(zappqtls.EnvZAPTLSKey, keyPath)
	t.Setenv(zappqtls.EnvPQTLSDIR, "")
	t.Setenv(zappqtls.EnvZAPRequirePQ, "true")

	reg = NewRegistry(t.TempDir())
	brand = "hanzo"

	port := freeTCPPort(t)
	rcv, err := startZAPReceiver(port, "metrics-pq-srv", luxlog.NewNoOpLogger())
	if err != nil {
		t.Fatalf("startZAPReceiver PQ-mTLS: %v", err)
	}
	defer rcv.node.Stop()

	cliTLS, err := zappqtls.LoadClientConfig(caPath, certPath, keyPath, "o11y-ingest.hanzo.svc.cluster.local")
	if err != nil {
		t.Fatalf("LoadClientConfig: %v", err)
	}
	cli := zap.NewNode(zap.NodeConfig{
		NodeID:      "metrics-pq-cli",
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

	val := 99.0
	payload, _ := json.Marshal(metric.MetricBatch{
		Resource:    map[string]string{"org": "acme"},
		TimestampNs: 1000,
		Families: []metric.MetricFamilyWire{{
			Name:    "pq_zap_test_total",
			Type:    "counter",
			Metrics: []metric.MetricWire{{Value: &val}},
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

	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if res := reg.For("acme").Metrics.Query("pq_zap_test_total", nil, 0, 0); len(res) == 1 {
			goto checkP256
		}
		time.Sleep(25 * time.Millisecond)
	}
	t.Fatal("timed out waiting for Pure-PQ ZAP metric batch ingestion")

checkP256:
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

func TestStartZAPReceiverFailClosedWhenUnconfiguredOrRequiredWithoutCerts(t *testing.T) {
	t.Setenv(zappqtls.EnvZAPTLSCA, "")
	t.Setenv(zappqtls.EnvZAPTLSCert, "")
	t.Setenv(zappqtls.EnvZAPTLSKey, "")
	t.Setenv(zappqtls.EnvPQTLSDIR, "")
	t.Setenv(zappqtls.EnvZAPRequirePQ, "")

	port := freeTCPPort(t)
	if rcv, err := startZAPReceiver(port, "metrics-pq-unset", luxlog.NewNoOpLogger()); err == nil {
		if rcv != nil {
			rcv.node.Stop()
		}
		t.Fatal("expected fail-closed error when env is unset (no silent plaintext TCP fallback)")
	}

	t.Setenv(zappqtls.EnvZAPRequirePQ, "true")
	if rcv, err := startZAPReceiver(port, "metrics-pq-fail", luxlog.NewNoOpLogger()); err == nil {
		if rcv != nil {
			rcv.node.Stop()
		}
		t.Fatal("expected fail-closed error when HANZO_ZAP_REQUIRE_PQ=true without certs")
	}
}
