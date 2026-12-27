// Copyright (C) 2025-2026, Hanzo AI Inc. All rights reserved.
// SPDX-License-Identifier: BSD-3-Clause

package main

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/mldsa"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"log/slog"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"hanzo.ai/o11y/pkg/zaplogreceiver"
	"hanzo.ai/o11y/pkg/zapmetricreceiver"
	"hanzo.ai/o11y/pkg/zappqtls"
	"hanzo.ai/o11y/pkg/zapreceiver"
)

func TestDeriveServiceNameAndPodPath(t *testing.T) {
	root := "/var/log/pods"
	cases := []struct {
		path    string
		wantNS  string
		wantSvc string
	}{
		{"/var/log/pods/hanzo_hanzo-zen-6b4d9f78c-xyz12_1111/zen/0.log", "hanzo", "hanzo-zen"},
		{"/var/log/pods/hanzo_hanzo-ingress-abcde_2222/ingress/0.log", "hanzo", "hanzo-ingress"},
		{"/var/log/pods/hanzo_sql-0_3333/sql/0.log", "hanzo", "sql"},
		{"/var/log/pods/hanzo-mpc_mpc-node-2_4444/mpc-node/0.log", "hanzo-mpc", "mpc-node"},
		{"/var/log/pods/hanzo_datastore-1_5555/datastore/0.log", "hanzo", "datastore"},
	}
	for _, tc := range cases {
		meta, ok := parsePodLogPath(root, tc.path)
		if !ok {
			t.Fatalf("parsePodLogPath(%q) returned false", tc.path)
		}
		if meta.Namespace != tc.wantNS || meta.Service != tc.wantSvc {
			t.Fatalf("parsePodLogPath(%q) = %+v, want ns=%s svc=%s", tc.path, meta, tc.wantNS, tc.wantSvc)
		}
	}
}

func TestTailerCRIReassemblyAndLoopExclusion(t *testing.T) {
	dir := t.TempDir()
	// Normal service pod
	zenDir := filepath.Join(dir, "hanzo_hanzo-zen-6b4d9f78c-abc12_uid1", "zen")
	if err := os.MkdirAll(zenDir, 0o755); err != nil {
		t.Fatal(err)
	}
	zenLog := filepath.Join(zenDir, "0.log")
	content := "2026-12-18T19:00:00.123456789Z stdout P {\"level\":\"error\",\"trace_id\":\"0123456789abcdef0123456789abcdef\",\n" +
		"2026-12-18T19:00:00.123456790Z stdout F \"msg\":\"partial reassembled\"}\n"
	if err := os.WriteFile(zenLog, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}

	// Excluded hanzo-cloud pod
	cloudDir := filepath.Join(dir, "hanzo_hanzo-cloud-6bf6cd969f-svsgz_uid2", "cloud")
	if err := os.MkdirAll(cloudDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(cloudDir, "0.log"), []byte("2026-12-18T19:00:01Z stdout F cloud line\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	// Datastore pod: INFO dropped (even on stderr!), ERROR forwarded
	dsDir := filepath.Join(dir, "hanzo_datastore-0_uid3", "datastore")
	if err := os.MkdirAll(dsDir, 0o755); err != nil {
		t.Fatal(err)
	}
	dsContent := "2026-12-18T19:00:01Z stderr F 2026.12.18 19:00:01 [ 825 ] {} <Information> normal query\n" +
		"2026-12-18T19:00:02Z stderr F 2026.12.18 19:00:02 [ 825 ] {} <Error> replication lag\n"
	if err := os.WriteFile(filepath.Join(dsDir, "0.log"), []byte(dsContent), 0o644); err != nil {
		t.Fatal(err)
	}

	var got []*zaplogreceiver.LogBatch
	tailer := newPodLogTailer(dir, "dgx", filepath.Join(dir, "state.json"), func(_ context.Context, b *zaplogreceiver.LogBatch) error {
		got = append(got, b)
		return nil
	}, slog.Default())
	tailer.discover()
	tailer.pollOnce(context.Background())

	bySvc := map[string][]zaplogreceiver.LogRecord{}
	for _, b := range got {
		bySvc[b.AppName] = append(bySvc[b.AppName], b.Records...)
	}
	if _, hasCloud := bySvc["hanzo-cloud"]; hasCloud {
		t.Fatalf("expected hanzo-cloud to be excluded, got %+v", bySvc["hanzo-cloud"])
	}
	if len(bySvc["hanzo-zen"]) != 1 {
		t.Fatalf("expected 1 reassembled hanzo-zen record, got %d", len(bySvc["hanzo-zen"]))
	}
	r := bySvc["hanzo-zen"][0]
	if r.SeverityText != "ERROR" || r.TraceID != "0123456789abcdef0123456789abcdef" {
		t.Fatalf("unexpected hanzo-zen record enrichment: %+v", r)
	}
	if len(bySvc["datastore"]) != 1 || bySvc["datastore"][0].SeverityText != "ERROR" {
		t.Fatalf("expected only ERROR datastore log, got %+v", bySvc["datastore"])
	}
}

func TestProcAndPSIParsing(t *testing.T) {
	some, full, hs, hf := parsePSI("some avg10=12.50 avg60=5.00 avg300=1.00 total=100\nfull avg10=2.00 avg60=0.50 avg300=0.10 total=20\n")
	if !hs || !hf || some != 12.50 || full != 2.00 {
		t.Fatalf("parsePSI mismatch: %v %v %v %v", some, full, hs, hf)
	}
	used, total, ok := parseMemInfo("MemTotal:       1000 kB\nMemFree:        100 kB\nMemAvailable:   250 kB\n")
	if !ok || total != 1000*1024 || used != 750*1024 {
		t.Fatalf("parseMemInfo mismatch: used=%d total=%d ok=%v", used, total, ok)
	}
	cpu, ok := parseProcStat("cpu  100 10 20 800 70 0 0 0 0 0\n")
	if !ok || cpu.total != 1000 || cpu.idle != 870 {
		t.Fatalf("parseProcStat mismatch: %+v ok=%v", cpu, ok)
	}
}

func freeTCPPort(t *testing.T) int {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	p := l.Addr().(*net.TCPAddr).Port
	_ = l.Close()
	return p
}

func TestOTLPToZAPEndToEndRoundtrip(t *testing.T) {
	spanPort := freeTCPPort(t)
	logPort := freeTCPPort(t)
	metricPort := freeTCPPort(t)

	var mu sync.Mutex
	var gotSpan *zapreceiver.SpanBatch
	var gotLog *zaplogreceiver.LogBatch
	var gotMetric *zapmetricreceiver.MetricBatch
	doneSpan := make(chan struct{}, 1)
	doneLog := make(chan struct{}, 1)
	doneMetric := make(chan struct{}, 1)

	spanRcv, err := zapreceiver.New(zapreceiver.Config{
		Listen: fmt.Sprintf("127.0.0.1:%d", spanPort),
		OnBatch: func(_ context.Context, b *zapreceiver.SpanBatch) error {
			mu.Lock()
			gotSpan = b
			mu.Unlock()
			select {
			case doneSpan <- struct{}{}:
			default:
			}
			return nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer spanRcv.Stop()

	logRcv, err := zaplogreceiver.New(zaplogreceiver.Config{
		Listen: fmt.Sprintf("127.0.0.1:%d", logPort),
		OnBatch: func(_ context.Context, b *zaplogreceiver.LogBatch) error {
			mu.Lock()
			gotLog = b
			mu.Unlock()
			select {
			case doneLog <- struct{}{}:
			default:
			}
			return nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer logRcv.Stop()

	metricRcv, err := zapmetricreceiver.New(zapmetricreceiver.Config{
		Listen: fmt.Sprintf("127.0.0.1:%d", metricPort),
		OnBatch: func(_ context.Context, b *zapmetricreceiver.MetricBatch) error {
			mu.Lock()
			gotMetric = b
			mu.Unlock()
			select {
			case doneMetric <- struct{}{}:
			default:
			}
			return nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer metricRcv.Stop()

	cli := newZAPClient("testnode",
		fmt.Sprintf("127.0.0.1:%d", spanPort),
		fmt.Sprintf("127.0.0.1:%d", logPort),
		fmt.Sprintf("127.0.0.1:%d", metricPort),
		nil, slog.Default(),
	)
	defer cli.Close()

	h := newOTLPHandler(cli, slog.Default())
	srv := httptest.NewServer(h)
	defer srv.Close()

	// 1. OTLP/HTTP JSON trace (gzipped)
	traceJSON := `{"resourceSpans":[{"resource":{"attributes":[{"key":"service.name","value":{"stringValue":"hanzo-zen"}}]},"scopeSpans":[{"spans":[{"traceId":"0102030405060708090a0b0c0d0e0f10","spanId":"1112131415161718","name":"zen.route","kind":2,"startTimeUnixNano":"1766084400000000000","endTimeUnixNano":"1766084400010000000"}]}]}]}`
	var gzBuf bytes.Buffer
	gz := gzip.NewWriter(&gzBuf)
	_, _ = gz.Write([]byte(traceJSON))
	_ = gz.Close()
	req, _ := http.NewRequest(http.MethodPost, srv.URL+"/v1/traces", &gzBuf)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Content-Encoding", "gzip")
	resp, err := http.DefaultClient.Do(req)
	if err != nil || resp.StatusCode != http.StatusOK {
		t.Fatalf("POST /v1/traces failed: err=%v resp=%v", err, resp)
	}

	// 2. OTLP/HTTP JSON log
	logJSON := `{"resourceLogs":[{"resource":{"attributes":[{"key":"service.name","value":{"stringValue":"hanzo-enso"}}]},"scopeLogs":[{"logRecords":[{"timeUnixNano":"1766084400000000000","severityNumber":9,"severityText":"INFO","body":{"stringValue":"enso ready"}}]}]}]}`
	resp, err = http.Post(srv.URL+"/v1/logs", "application/json", bytes.NewBufferString(logJSON))
	if err != nil || resp.StatusCode != http.StatusOK {
		t.Fatalf("POST /v1/logs failed: err=%v resp=%v", err, resp)
	}

	// 3. OTLP/HTTP JSON metric
	metricJSON := `{"resourceMetrics":[{"resource":{"attributes":[{"key":"service.name","value":{"stringValue":"pubsub"}}]},"scopeMetrics":[{"metrics":[{"name":"pubsub_messages_total","sum":{"isMonotonic":true,"dataPoints":[{"asInt":"42","timeUnixNano":"1766084400000000000"}]}}]}]}]}`
	resp, err = http.Post(srv.URL+"/v1/metrics", "application/json", bytes.NewBufferString(metricJSON))
	if err != nil || resp.StatusCode != http.StatusOK {
		t.Fatalf("POST /v1/metrics failed: err=%v resp=%v", err, resp)
	}

	// 4. Protobuf OTLP content-type must be rejected with 415 (zero protobuf).
	pbResp, err := http.Post(srv.URL+"/v1/traces", "application/x-protobuf", bytes.NewReader([]byte{0x0a, 0x00}))
	if err != nil {
		t.Fatalf("POST /v1/traces protobuf probe error: %v", err)
	}
	_ = pbResp.Body.Close()
	if pbResp.StatusCode != http.StatusUnsupportedMediaType {
		t.Fatalf("POST /v1/traces with application/x-protobuf status = %d, want 415", pbResp.StatusCode)
	}

	wait := func(ch chan struct{}, label string) {
		select {
		case <-ch:
		case <-time.After(3 * time.Second):
			t.Fatalf("timed out waiting for %s over ZAP", label)
		}
	}
	wait(doneSpan, "span")
	wait(doneLog, "log")
	wait(doneMetric, "metric")

	mu.Lock()
	defer mu.Unlock()
	if gotSpan.AppName != "hanzo-zen" || len(gotSpan.Spans) != 1 {
		t.Fatalf("unexpected span batch: %+v", gotSpan)
	}
	if gotLog.AppName != "hanzo-enso" || len(gotLog.Records) != 1 || gotLog.Records[0].Body != "enso ready" {
		t.Fatalf("unexpected log batch: %+v", gotLog)
	}
	if gotMetric.AppName != "pubsub" || len(gotMetric.Families) != 1 || gotMetric.Families[0].Name != "pubsub_messages_total" {
		t.Fatalf("unexpected metric batch: %+v", gotMetric)
	}
}

func TestTailerCheckpointsOnlyAfterAckAndRetriesOnFailure(t *testing.T) {
	dir := t.TempDir()
	podDir := filepath.Join(dir, "hanzo_hanzo-zen-6b4d9f78c-abc12_uid1", "zen")
	if err := os.MkdirAll(podDir, 0o755); err != nil {
		t.Fatal(err)
	}
	logPath := filepath.Join(podDir, "0.log")
	line1 := "2026-12-18T19:00:01.000000000Z stdout F line-one\n"
	line2 := "2026-12-18T19:00:02.000000000Z stdout F line-two\n"
	initial := line1 + line2
	if err := os.WriteFile(logPath, []byte(initial), 0o644); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(logPath)
	if err != nil {
		t.Fatal(err)
	}
	wantInode := fileInode(info)

	checkpointPath := filepath.Join(dir, "checkpoints", "offsets.json")

	// Controlled clock so exponential backoff is deterministic and fast.
	now := time.Date(2026, 12, 18, 19, 0, 10, 0, time.UTC)
	var attempts atomic.Int32
	var delivered []string
	sender := func(_ context.Context, b *zaplogreceiver.LogBatch) error {
		n := attempts.Add(1)
		if n <= 2 {
			return errors.New("transient zap disconnect")
		}
		for _, r := range b.Records {
			delivered = append(delivered, r.Body)
		}
		return nil
	}

	tailer := newPodLogTailer(dir, "dgx", checkpointPath, sender, slog.Default())
	tailer.now = func() time.Time { return now }
	tailer.jitter = func(time.Duration) time.Duration { return 0 }
	tailer.retryBase = 1 * time.Second
	tailer.retryMax = 10 * time.Second

	tailer.discover()

	// Attempt 1 fails: ackedOffset MUST stay 0, checkpoint MUST NOT advance.
	tailer.pollOnce(context.Background())
	tailer.saveState()

	if attempts.Load() != 1 {
		t.Fatalf("expected 1 send attempt, got %d", attempts.Load())
	}
	if cur := tailer.cursors[logPath]; cur.ackedOffset != 0 {
		t.Fatalf("ackedOffset advanced on failed send: got %d, want 0", cur.ackedOffset)
	}
	if cur := tailer.cursors[logPath]; cur.pending == nil {
		t.Fatal("expected unacked batch to be retained in cur.pending")
	}
	assertCheckpointOffset(t, checkpointPath, logPath, wantInode, 0)

	// Polling inside backoff window MUST NOT retry yet.
	now = now.Add(500 * time.Millisecond)
	tailer.pollOnce(context.Background())
	if attempts.Load() != 1 {
		t.Fatalf("expected backoff to defer retry, got %d attempts", attempts.Load())
	}

	// Advance past 1s backoff -> Attempt 2 fails; backoff doubles to 2s, ackedOffset STILL 0.
	now = now.Add(600 * time.Millisecond)
	tailer.pollOnce(context.Background())
	tailer.saveState()
	if attempts.Load() != 2 {
		t.Fatalf("expected 2 send attempts, got %d", attempts.Load())
	}
	if cur := tailer.cursors[logPath]; cur.ackedOffset != 0 {
		t.Fatalf("ackedOffset advanced on second failed send: got %d, want 0", cur.ackedOffset)
	}
	assertCheckpointOffset(t, checkpointPath, logPath, wantInode, 0)

	// Inside 2s backoff window -> still deferred.
	now = now.Add(1500 * time.Millisecond)
	tailer.pollOnce(context.Background())
	if attempts.Load() != 2 {
		t.Fatalf("expected doubled backoff (2s) to defer attempt 3, got %d attempts", attempts.Load())
	}

	// Past 2s backoff -> Attempt 3 succeeds: ackedOffset commits atomically to len(initial).
	now = now.Add(600 * time.Millisecond)
	tailer.pollOnce(context.Background())
	if attempts.Load() != 3 {
		t.Fatalf("expected 3 send attempts, got %d", attempts.Load())
	}
	if len(delivered) != 2 || delivered[0] != "line-one" || delivered[1] != "line-two" {
		t.Fatalf("unexpected delivered lines after retry: %v", delivered)
	}
	if cur := tailer.cursors[logPath]; cur.ackedOffset != int64(len(initial)) || cur.pending != nil {
		t.Fatalf("post-ack cursor mismatch: acked=%d pending=%v want=%d", cur.ackedOffset, cur.pending, len(initial))
	}
	assertCheckpointOffset(t, checkpointPath, logPath, wantInode, int64(len(initial)))

	// Simulate agent restart: append 2 new lines and construct a fresh podLogTailer
	// reading the persisted checkpoint. Must deliver ONLY lines 3 & 4 (zero lost,
	// zero skipped, zero duplicates).
	line3 := "2026-12-18T19:00:03.000000000Z stdout F line-three\n"
	line4 := "2026-12-18T19:00:04.000000000Z stdout F line-four\n"
	f, err := os.OpenFile(logPath, os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteString(line3 + line4); err != nil {
		_ = f.Close()
		t.Fatal(err)
	}
	_ = f.Close()

	var afterRestart []string
	restarted := newPodLogTailer(dir, "dgx", checkpointPath, func(_ context.Context, b *zaplogreceiver.LogBatch) error {
		for _, r := range b.Records {
			afterRestart = append(afterRestart, r.Body)
		}
		return nil
	}, slog.Default())
	restarted.discover()
	restarted.pollOnce(context.Background())

	if len(afterRestart) != 2 || afterRestart[0] != "line-three" || afterRestart[1] != "line-four" {
		t.Fatalf("unexpected lines after restart reload: got %v, want [line-three line-four]", afterRestart)
	}
	wantFinal := int64(len(initial) + len(line3) + len(line4))
	assertCheckpointOffset(t, checkpointPath, logPath, wantInode, wantFinal)
}

func TestTailerBoundedMemoryAndMaxRetryRewindsWithoutAdvancingAck(t *testing.T) {
	dir := t.TempDir()
	podDir := filepath.Join(dir, "hanzo_hanzo-enso-6b4d9f78c-xyz99_uid2", "enso")
	if err := os.MkdirAll(podDir, 0o755); err != nil {
		t.Fatal(err)
	}
	logPath := filepath.Join(podDir, "0.log")
	line := "2026-12-18T19:05:00.000000000Z stdout F must-never-drop\n"
	if err := os.WriteFile(logPath, []byte(line), 0o644); err != nil {
		t.Fatal(err)
	}
	checkpointPath := filepath.Join(dir, "offsets.json")

	now := time.Date(2026, 12, 18, 19, 5, 1, 0, time.UTC)
	fail := true
	var got []string
	tailer := newPodLogTailer(dir, "dgx", checkpointPath, func(_ context.Context, b *zaplogreceiver.LogBatch) error {
		if fail {
			return errors.New("receiver unavailable")
		}
		for _, r := range b.Records {
			got = append(got, r.Body)
		}
		return nil
	}, slog.Default())
	tailer.now = func() time.Time { return now }
	tailer.jitter = func(time.Duration) time.Duration { return 0 }
	tailer.retryBase = time.Second
	tailer.retryMax = 4 * time.Second
	tailer.maxRetryAttempts = 3

	tailer.discover()

	// Exhaust maxRetryAttempts (3 failures): pending buffer is evicted to keep
	// memory bounded, readOffset rewinds to 0, and ackedOffset MUST stay 0.
	for i := 0; i < 3; i++ {
		tailer.pollOnce(context.Background())
		now = now.Add(5 * time.Second)
	}
	cur := tailer.cursors[logPath]
	if cur.ackedOffset != 0 {
		t.Fatalf("ackedOffset advanced after max retry eviction: got %d, want 0", cur.ackedOffset)
	}
	if cur.readOffset != 0 {
		t.Fatalf("readOffset did not rewind after eviction: got %d, want 0", cur.readOffset)
	}
	if cur.pending != nil || tailer.pendingBytes != 0 {
		t.Fatalf("expected pending buffer evicted, got pending=%v pendingBytes=%d", cur.pending, tailer.pendingBytes)
	}

	// Receiver recovers: after cooldown, line is re-read from disk and delivered cleanly.
	fail = false
	tailer.pollOnce(context.Background())
	if len(got) != 1 || got[0] != "must-never-drop" {
		t.Fatalf("expected recovery delivery after rewind, got %v", got)
	}
	if cur.ackedOffset != int64(len(line)) {
		t.Fatalf("ackedOffset after recovery = %d, want %d", cur.ackedOffset, len(line))
	}
}

func assertCheckpointOffset(t *testing.T, checkpointPath, logPath string, wantInode uint64, wantOffset int64) {
	t.Helper()
	raw, err := os.ReadFile(checkpointPath)
	if err != nil {
		t.Fatalf("read checkpoint %s: %v", checkpointPath, err)
	}
	var saved map[string]savedOffset
	if err := json.Unmarshal(raw, &saved); err != nil {
		t.Fatalf("unmarshal checkpoint: %v", err)
	}
	got, ok := saved[logPath]
	if !ok {
		t.Fatalf("checkpoint missing entry for %s: %+v", logPath, saved)
	}
	if got.Inode != wantInode || got.Offset != wantOffset {
		t.Fatalf("checkpoint[%s] = {inode:%d offset:%d}, want {inode:%d offset:%d}",
			logPath, got.Inode, got.Offset, wantInode, wantOffset)
	}
}

func generateTestMLDSA65PKI(t *testing.T) (caPath, certPath, keyPath string) {
	t.Helper()
	dir := t.TempDir()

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
	return caPath, certPath, keyPath
}

func TestZAPClientFailClosedAndPurePQMTLS(t *testing.T) {
	// 1. Fail-closed when CA/cert/key are omitted (ZERO silent plaintext fallback).
	t.Setenv(zappqtls.EnvZAPTLSCA, "")
	t.Setenv(zappqtls.EnvZAPTLSCert, "")
	t.Setenv(zappqtls.EnvZAPTLSKey, "")
	t.Setenv(zappqtls.EnvPQTLSDIR, "")
	t.Setenv(zappqtls.EnvZAPRequirePQ, "")

	if _, err := loadClientPQTLS(tlsClientOptions{
		ServerName:  "o11y-ingest.hanzo.svc.cluster.local",
		TargetAddrs: []string{"o11y-ingest.hanzo.svc.cluster.local:4318"},
	}); err == nil {
		t.Fatal("expected loadClientPQTLS to fail closed when TLS CA/cert/key are absent")
	}

	// 2. O11Y_ALLOW_PLAINTEXT_LOOPBACK refuses non-loopback targets and allows loopback.
	if _, err := loadClientPQTLS(tlsClientOptions{
		TargetAddrs:            []string{"o11y-ingest.hanzo.svc.cluster.local:4318"},
		AllowPlaintextLoopback: true,
	}); err == nil {
		t.Fatal("expected AllowPlaintextLoopback to refuse non-loopback target")
	}
	if cfg, err := loadClientPQTLS(tlsClientOptions{
		TargetAddrs:            []string{"127.0.0.1:4317", "localhost:4318", "[::1]:4319"},
		AllowPlaintextLoopback: true,
	}); err != nil || cfg != nil {
		t.Fatalf("expected AllowPlaintextLoopback to succeed for loopback targets, got cfg=%v err=%v", cfg, err)
	}

	// 3. Full end-to-end Pure-PQ mTLS (MLKEM1024/X25519MLKEM768 + ML-DSA-65)
	// across all 3 o11y ZAP receivers reading HANZO_ZAP_TLS_* from env.
	caPath, certPath, keyPath := generateTestMLDSA65PKI(t)
	t.Setenv(zappqtls.EnvZAPTLSCA, caPath)
	t.Setenv(zappqtls.EnvZAPTLSCert, certPath)
	t.Setenv(zappqtls.EnvZAPTLSKey, keyPath)

	spanPort := freeTCPPort(t)
	logPort := freeTCPPort(t)
	metricPort := freeTCPPort(t)

	gotSpan := make(chan struct{}, 1)
	gotLog := make(chan struct{}, 1)
	gotMetric := make(chan struct{}, 1)

	spanRcv, err := zapreceiver.New(zapreceiver.Config{
		Listen: fmt.Sprintf("127.0.0.1:%d", spanPort),
		OnBatch: func(_ context.Context, _ *zapreceiver.SpanBatch) error {
			select {
			case gotSpan <- struct{}{}:
			default:
			}
			return nil
		},
	})
	if err != nil {
		t.Fatalf("zapreceiver PQ-mTLS start: %v", err)
	}
	defer spanRcv.Stop()

	logRcv, err := zaplogreceiver.New(zaplogreceiver.Config{
		Listen: fmt.Sprintf("127.0.0.1:%d", logPort),
		OnBatch: func(_ context.Context, _ *zaplogreceiver.LogBatch) error {
			select {
			case gotLog <- struct{}{}:
			default:
			}
			return nil
		},
	})
	if err != nil {
		t.Fatalf("zaplogreceiver PQ-mTLS start: %v", err)
	}
	defer logRcv.Stop()

	metricRcv, err := zapmetricreceiver.New(zapmetricreceiver.Config{
		Listen: fmt.Sprintf("127.0.0.1:%d", metricPort),
		OnBatch: func(_ context.Context, _ *zapmetricreceiver.MetricBatch) error {
			select {
			case gotMetric <- struct{}{}:
			default:
			}
			return nil
		},
	})
	if err != nil {
		t.Fatalf("zapmetricreceiver PQ-mTLS start: %v", err)
	}
	defer metricRcv.Stop()

	cliTLS, err := loadClientPQTLS(tlsClientOptions{
		ServerName:  "o11y-ingest.hanzo.svc.cluster.local",
		TargetAddrs: []string{fmt.Sprintf("127.0.0.1:%d", logPort)},
	})
	if err != nil || cliTLS == nil {
		t.Fatalf("loadClientPQTLS failed: cfg=%v err=%v", cliTLS, err)
	}

	cli := newZAPClient("pqnode",
		fmt.Sprintf("127.0.0.1:%d", spanPort),
		fmt.Sprintf("127.0.0.1:%d", logPort),
		fmt.Sprintf("127.0.0.1:%d", metricPort),
		cliTLS, slog.Default(),
	)
	defer cli.Close()

	if err := cli.SendSpans(context.Background(), &zapreceiver.SpanBatch{
		AppName: "pq-test",
		Spans:   []zapreceiver.Span{{TraceID: "0102030405060708090a0b0c0d0e0f10", SpanID: "1112131415161718", Name: "pq.span"}},
	}); err != nil {
		t.Fatalf("SendSpans over PQ-mTLS: %v", err)
	}
	if err := cli.SendLogs(context.Background(), &zaplogreceiver.LogBatch{
		AppName: "pq-test",
		Records: []zaplogreceiver.LogRecord{{TimeUnixNs: time.Now().UnixNano(), Body: "pq-log"}},
	}); err != nil {
		t.Fatalf("SendLogs over PQ-mTLS: %v", err)
	}
	v := 1.0
	if err := cli.SendMetrics(context.Background(), &zapmetricreceiver.MetricBatch{
		AppName:     "pq-test",
		TimestampNs: time.Now().UnixNano(),
		Families:    []zapmetricreceiver.MetricFamily{{Name: "pq_ok", Type: "gauge", Metrics: []zapmetricreceiver.Metric{{Value: &v}}}},
	}); err != nil {
		t.Fatalf("SendMetrics over PQ-mTLS: %v", err)
	}

	for name, ch := range map[string]chan struct{}{"span": gotSpan, "log": gotLog, "metric": gotMetric} {
		select {
		case <-ch:
		case <-time.After(3 * time.Second):
			t.Fatalf("timed out waiting for %s over Pure-PQ mTLS", name)
		}
	}

	// 4. Classical P-256 client MUST be rejected by receiver with TLS alert 40 (handshake failure).
	p256TLS := cliTLS.Clone()
	p256TLS.CurvePreferences = []tls.CurveID{tls.CurveP256}
	p256TLS.VerifyConnection = nil
	p256Conn, err := tls.Dial("tcp", fmt.Sprintf("127.0.0.1:%d", logPort), p256TLS)
	if err == nil {
		_ = p256Conn.Close()
		t.Fatal("expected P-256 client dialing PQ-mTLS zaplogreceiver to be rejected")
	}
	if !strings.Contains(err.Error(), "handshake failure") {
		t.Fatalf("expected TLS alert 40 handshake failure for P-256 client, got: %v", err)
	}

	// 5. Plaintext client dialing PQ-mTLS receiver MUST fail.
	plainCli := newZAPClient("plainnode", "", fmt.Sprintf("127.0.0.1:%d", logPort), "", nil, slog.Default())
	defer plainCli.Close()
	if err := plainCli.SendLogs(context.Background(), &zaplogreceiver.LogBatch{
		AppName: "plain-test",
		Records: []zaplogreceiver.LogRecord{{TimeUnixNs: time.Now().UnixNano(), Body: "must-fail"}},
	}); err == nil {
		t.Fatal("expected plaintext ZAP client dialing PQ-mTLS receiver to fail")
	}
}
