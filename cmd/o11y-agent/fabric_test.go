// Copyright (C) 2025-2026, Hanzo AI Inc. All rights reserved.
// SPDX-License-Identifier: BSD-3-Clause

package main

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net"
	"sync"
	"testing"
	"time"

	sdkzt "github.com/hanzozt/sdk-golang/zt"
	"github.com/hanzozt/sdk-golang/zt/edge"
	"hanzo.ai/fabric"
	"hanzo.ai/o11y/pkg/zaplogreceiver"
	"hanzo.ai/o11y/pkg/zapmetricreceiver"
	"hanzo.ai/o11y/pkg/zapreceiver"
	"lux.network/zap"
)

type fabricAgentEdgeConn struct {
	edge.Conn
	nc net.Conn
}

func (c fabricAgentEdgeConn) Read(p []byte) (int, error)         { return c.nc.Read(p) }
func (c fabricAgentEdgeConn) Write(p []byte) (int, error)        { return c.nc.Write(p) }
func (c fabricAgentEdgeConn) Close() error                       { return c.nc.Close() }
func (c fabricAgentEdgeConn) LocalAddr() net.Addr                { return c.nc.LocalAddr() }
func (c fabricAgentEdgeConn) RemoteAddr() net.Addr               { return c.nc.RemoteAddr() }
func (c fabricAgentEdgeConn) SetDeadline(t time.Time) error      { return c.nc.SetDeadline(t) }
func (c fabricAgentEdgeConn) SetReadDeadline(t time.Time) error  { return c.nc.SetReadDeadline(t) }
func (c fabricAgentEdgeConn) SetWriteDeadline(t time.Time) error { return c.nc.SetWriteDeadline(t) }

type fabricAgentZTX struct {
	sdkzt.Context
	mu       sync.Mutex
	dialed   []string
	backends map[string]string
}

func (f *fabricAgentZTX) Authenticate() error { return nil }
func (f *fabricAgentZTX) Close()              {}
func (f *fabricAgentZTX) Dial(service string) (edge.Conn, error) {
	return f.DialWithOptions(service, nil)
}
func (f *fabricAgentZTX) DialWithOptions(service string, _ *sdkzt.DialOptions) (edge.Conn, error) {
	f.mu.Lock()
	f.dialed = append(f.dialed, service)
	addr := f.backends[service]
	f.mu.Unlock()
	if addr == "" {
		return nil, &net.DNSError{Err: "unexpected service", Name: service}
	}
	nc, err := net.DialTimeout("tcp", addr, 3*time.Second)
	if err != nil {
		return nil, err
	}
	return fabricAgentEdgeConn{nc: nc}, nil
}

func (f *fabricAgentZTX) services() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]string, len(f.dialed))
	copy(out, f.dialed)
	return out
}

func startLocalZAPNode(t *testing.T, nodeID string, msgType uint16, onMsg func([]byte)) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := ln.Addr().String()
	_ = ln.Close()

	node := zap.NewNode(zap.NodeConfig{
		NodeID:      nodeID,
		ServiceType: "_o11y._tcp",
		Address:     addr,
		NoDiscovery: true,
		Logger:      slog.New(slog.NewTextHandler(io.Discard, nil)),
	})
	node.Handle(msgType, func(_ context.Context, _ string, msg *zap.Message) (*zap.Message, error) {
		onMsg(append([]byte(nil), msg.Root().Bytes(0)...))
		return nil, nil
	})
	if err := node.Start(); err != nil {
		t.Fatalf("start zap node %s: %v", nodeID, err)
	}
	t.Cleanup(func() { node.Stop() })
	return addr
}

func TestZAPClient_FabricDialZeroDNS(t *testing.T) {
	var (
		mu          sync.Mutex
		gotSpans    int
		gotLogs     int
		gotMetrics  int
		spansDone   = make(chan struct{}, 1)
		logsDone    = make(chan struct{}, 1)
		metricsDone = make(chan struct{}, 1)
	)

	spansAddr := startLocalZAPNode(t, "o11y-ingest-spans", zapreceiver.MsgSpanBatch, func(b []byte) {
		var batch zapreceiver.SpanBatch
		if err := json.Unmarshal(b, &batch); err == nil {
			mu.Lock()
			gotSpans += len(batch.Spans)
			mu.Unlock()
			select {
			case spansDone <- struct{}{}:
			default:
			}
		}
	})
	logsAddr := startLocalZAPNode(t, "o11y-ingest-logs", zaplogreceiver.MsgLogBatch, func(b []byte) {
		var batch zaplogreceiver.LogBatch
		if err := json.Unmarshal(b, &batch); err == nil {
			mu.Lock()
			gotLogs += len(batch.Records)
			mu.Unlock()
			select {
			case logsDone <- struct{}{}:
			default:
			}
		}
	})
	metricsAddr := startLocalZAPNode(t, "o11y-ingest-metrics", zapmetricreceiver.MsgMetricBatch, func(b []byte) {
		var batch zapmetricreceiver.MetricBatch
		if err := json.Unmarshal(b, &batch); err == nil {
			mu.Lock()
			gotMetrics += len(batch.Families)
			mu.Unlock()
			select {
			case metricsDone <- struct{}{}:
			default:
			}
		}
	})

	ztx := &fabricAgentZTX{
		backends: map[string]string{
			"o11y-ingest":         spansAddr,
			"o11y-ingest-logs":    logsAddr,
			"o11y-ingest-metrics": metricsAddr,
		},
	}
	restore := fabric.SetOpenerForTest(func() (sdkzt.Context, error) {
		return ztx, nil
	})
	t.Cleanup(restore)

	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	client := newZAPClient(
		"node-fabric-test",
		"o11y-ingest.zt:4317",
		"zt://o11y-ingest-logs",
		"o11y-ingest-metrics.zt:4319",
		nil,
		logger,
	)
	t.Cleanup(client.Close)

	ctx := context.Background()
	if err := client.SendSpans(ctx, &zapreceiver.SpanBatch{
		AppName: "fabric-test",
		Spans:   []zapreceiver.Span{{TraceID: "t1", SpanID: "s1", Name: "op"}},
	}); err != nil {
		t.Fatalf("SendSpans via o11y-ingest.zt: %v", err)
	}
	if err := client.SendLogs(ctx, &zaplogreceiver.LogBatch{
		AppName: "fabric-test",
		Records: []zaplogreceiver.LogRecord{{Body: "hello fabric"}},
	}); err != nil {
		t.Fatalf("SendLogs via zt://o11y-ingest-logs: %v", err)
	}
	val := 42.0
	if err := client.SendMetrics(ctx, &zapmetricreceiver.MetricBatch{
		AppName: "fabric-test",
		Families: []zapmetricreceiver.MetricFamily{{
			Name:    "fabric_up",
			Type:    "gauge",
			Metrics: []zapmetricreceiver.Metric{{Value: &val}},
		}},
	}); err != nil {
		t.Fatalf("SendMetrics via o11y-ingest-metrics.zt: %v", err)
	}

	for name, ch := range map[string]chan struct{}{
		"spans":   spansDone,
		"logs":    logsDone,
		"metrics": metricsDone,
	} {
		select {
		case <-ch:
		case <-time.After(5 * time.Second):
			t.Fatalf("timed out waiting for %s over fabric", name)
		}
	}

	mu.Lock()
	if gotSpans != 1 || gotLogs != 1 || gotMetrics != 1 {
		t.Fatalf("received spans=%d logs=%d metrics=%d, want 1/1/1", gotSpans, gotLogs, gotMetrics)
	}
	mu.Unlock()

	seen := map[string]bool{}
	for _, s := range ztx.services() {
		seen[s] = true
	}
	for _, want := range []string{"o11y-ingest", "o11y-ingest-logs", "o11y-ingest-metrics"} {
		if !seen[want] {
			t.Fatalf("expected fabric dial for %q, got %v", want, ztx.services())
		}
	}
}
