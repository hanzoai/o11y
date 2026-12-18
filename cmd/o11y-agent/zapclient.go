// Copyright (C) 2025-2026, Hanzo AI Inc. All rights reserved.
// SPDX-License-Identifier: BSD-3-Clause

package main

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"sync"
	"sync/atomic"
	"time"

	"hanzo.ai/o11y/pkg/zaplogreceiver"
	"hanzo.ai/o11y/pkg/zapmetricreceiver"
	"hanzo.ai/o11y/pkg/zapreceiver"
	"lux.network/zap"
)

// zapSender maintains a single auto-reconnecting ZAP connection to one o11y
// ingest port (spans :4317, logs :4318, or metrics :4319).
type zapSender struct {
	addr    string
	msgType uint16
	nodeID  string
	tlsCfg  *tls.Config
	logger  *slog.Logger

	mu     sync.Mutex
	node   *zap.Node
	peerID string

	sent   atomic.Uint64
	errors atomic.Uint64
}

func newZAPSender(addr string, msgType uint16, nodeID string, tlsCfg *tls.Config, logger *slog.Logger) *zapSender {
	return &zapSender{
		addr:    addr,
		msgType: msgType,
		nodeID:  nodeID,
		tlsCfg:  tlsCfg,
		logger:  logger,
	}
}

func (s *zapSender) connectLocked() error {
	if s.node != nil {
		s.node.Stop()
		s.node = nil
		s.peerID = ""
	}
	node := zap.NewNode(zap.NodeConfig{
		NodeID:      s.nodeID,
		ServiceType: "_o11y._tcp",
		Port:        0,
		NoDiscovery: true,
		TLS:         s.tlsCfg,
		Logger:      s.logger,
	})
	if err := node.Start(); err != nil {
		return fmt.Errorf("zap start: %w", err)
	}
	peerID, err := node.ConnectDirectID(s.addr)
	if err != nil {
		node.Stop()
		return fmt.Errorf("zap connect %s: %w", s.addr, err)
	}
	s.node = node
	s.peerID = peerID
	return nil
}

func (s *zapSender) sendJSON(ctx context.Context, v any, count uint64) error {
	if s.addr == "" {
		return nil
	}
	payload, err := json.Marshal(v)
	if err != nil {
		s.errors.Add(1)
		return err
	}
	b := zap.NewBuilder(128 + len(payload))
	root := b.StartObject(16)
	root.SetBytes(0, payload)
	root.FinishAsRoot()
	wire := b.FinishWithFlags(s.msgType << 8)
	msg, err := zap.Parse(wire)
	if err != nil {
		s.errors.Add(1)
		return err
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	if s.node == nil || s.peerID == "" {
		if err := s.connectLocked(); err != nil {
			s.errors.Add(1)
			return err
		}
	}

	sendCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	if err := s.node.Send(sendCtx, s.peerID, msg); err != nil {
		// One reconnect retry so rolling hanzo-cloud pods transition seamlessly.
		if cerr := s.connectLocked(); cerr != nil {
			s.errors.Add(1)
			return fmt.Errorf("send failed (%v); reconnect failed: %w", err, cerr)
		}
		retryCtx, retryCancel := context.WithTimeout(ctx, 5*time.Second)
		defer retryCancel()
		if rerr := s.node.Send(retryCtx, s.peerID, msg); rerr != nil {
			s.errors.Add(1)
			return rerr
		}
	}
	s.sent.Add(count)
	return nil
}

func (s *zapSender) Close() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.node != nil {
		s.node.Stop()
		s.node = nil
		s.peerID = ""
	}
}

type zapClient struct {
	spans   *zapSender
	logs    *zapSender
	metrics *zapSender
}

func newZAPClient(nodeName, spansAddr, logsAddr, metricsAddr string, tlsCfg *tls.Config, logger *slog.Logger) *zapClient {
	return &zapClient{
		spans:   newZAPSender(spansAddr, zapreceiver.MsgSpanBatch, "o11y-agent-spans-"+nodeName, tlsCfg, logger),
		logs:    newZAPSender(logsAddr, zaplogreceiver.MsgLogBatch, "o11y-agent-logs-"+nodeName, tlsCfg, logger),
		metrics: newZAPSender(metricsAddr, zapmetricreceiver.MsgMetricBatch, "o11y-agent-metrics-"+nodeName, tlsCfg, logger),
	}
}

func (c *zapClient) SendSpans(ctx context.Context, b *zapreceiver.SpanBatch) error {
	if b == nil || len(b.Spans) == 0 {
		return nil
	}
	return c.spans.sendJSON(ctx, b, uint64(len(b.Spans)))
}

func (c *zapClient) SendLogs(ctx context.Context, b *zaplogreceiver.LogBatch) error {
	if b == nil || len(b.Records) == 0 {
		return nil
	}
	return c.logs.sendJSON(ctx, b, uint64(len(b.Records)))
}

func (c *zapClient) SendMetrics(ctx context.Context, b *zapmetricreceiver.MetricBatch) error {
	if b == nil || len(b.Families) == 0 {
		return nil
	}
	var count uint64
	for _, f := range b.Families {
		count += uint64(len(f.Metrics))
	}
	return c.metrics.sendJSON(ctx, b, count)
}

func (c *zapClient) Close() {
	c.spans.Close()
	c.logs.Close()
	c.metrics.Close()
}

// loadOptionalPQTLS loads a PQ TLS 1.3 client config (X25519MLKEM768, zero P-256)
// when HANZO_ZAP_TLS_CA is set; returns nil (plaintext ZAP) when unset.
func loadOptionalPQTLS(caPath, certPath, keyPath, serverName string) (*tls.Config, error) {
	if caPath == "" {
		return nil, nil
	}
	caPEM, err := os.ReadFile(caPath)
	if err != nil {
		return nil, fmt.Errorf("read ZAP TLS CA: %w", err)
	}
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(caPEM) {
		return nil, errors.New("parse ZAP TLS CA: no certificates found")
	}
	cfg := &tls.Config{
		MinVersion:       tls.VersionTLS13,
		RootCAs:          pool,
		ServerName:       serverName,
		CurvePreferences: []tls.CurveID{tls.X25519MLKEM768},
	}
	if certPath != "" && keyPath != "" {
		cert, err := tls.LoadX509KeyPair(certPath, keyPath)
		if err != nil {
			return nil, fmt.Errorf("load ZAP TLS client cert: %w", err)
		}
		cfg.Certificates = []tls.Certificate{cert}
	}
	return cfg, nil
}
