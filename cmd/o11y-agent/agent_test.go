// Copyright (C) 2025-2026, Hanzo AI Inc. All rights reserved.
// SPDX-License-Identifier: BSD-3-Clause

package main

import (
	"bytes"
	"compress/gzip"
	"context"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"hanzo.ai/o11y/pkg/zaplogreceiver"
	"hanzo.ai/o11y/pkg/zapmetricreceiver"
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
