// Copyright (C) 2025-2026, Hanzo AI Inc. All rights reserved.
// SPDX-License-Identifier: BSD-3-Clause

package main

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"hanzo.ai/o11y/pkg/zaplogreceiver"
	"hanzo.ai/o11y/pkg/zapmetricreceiver"
	"hanzo.ai/o11y/pkg/zappqtls"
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
	pqTLS   bool
}

func newZAPClient(nodeName, spansAddr, logsAddr, metricsAddr string, tlsCfg *tls.Config, logger *slog.Logger) *zapClient {
	return &zapClient{
		spans:   newZAPSender(spansAddr, zapreceiver.MsgSpanBatch, "o11y-agent-spans-"+nodeName, tlsCfg, logger),
		logs:    newZAPSender(logsAddr, zaplogreceiver.MsgLogBatch, "o11y-agent-logs-"+nodeName, tlsCfg, logger),
		metrics: newZAPSender(metricsAddr, zapmetricreceiver.MsgMetricBatch, "o11y-agent-metrics-"+nodeName, tlsCfg, logger),
		pqTLS:   tlsCfg != nil,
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

type tlsClientOptions struct {
	CAPath                  string
	CertPath                string
	KeyPath                 string
	ServerName              string
	TargetAddrs             []string
	AllowPlaintextLoopback  bool
	InsecurePlaintext       bool
	Logger                  *slog.Logger
}

// loadClientPQTLS enforces fail-closed Pure-PQ TLS 1.3 mTLS (MLKEM1024 /
// X25519MLKEM768 + ML-DSA-65 client & server certs, zero P-256).
//
// There is ZERO silent plaintext fallback: if CA/cert/key are missing or
// invalid, startup fails closed unless explicitly opted-in via:
//   - O11Y_ALLOW_PLAINTEXT_LOOPBACK=true (loopback targets only), or
//   - O11Y_INSECURE_PLAINTEXT=true (explicit migration override; validates any
//     mounted PQ cert bundle on startup and logs a warning).
func loadClientPQTLS(opts tlsClientOptions) (*tls.Config, error) {
	caPath, certPath, keyPath, configured := zappqtls.ResolveEnvPaths(opts.CAPath, opts.CertPath, opts.KeyPath)

	if opts.InsecurePlaintext {
		// Validate mounted PQ bundle if present so cutover readiness is verified.
		if configured {
			if _, err := zappqtls.LoadClientConfig(caPath, certPath, keyPath, opts.ServerName); err != nil {
				return nil, fmt.Errorf("mounted PQ ZAP TLS bundle failed validation under O11Y_INSECURE_PLAINTEXT: %w", err)
			}
		}
		if opts.Logger != nil {
			opts.Logger.Warn("o11y-agent: O11Y_INSECURE_PLAINTEXT=true enabled; dialing plaintext ZAP (remove once o11y-ingest rolls Pure-PQ mTLS)",
				"pq_bundle_verified", configured,
			)
		}
		return nil, nil
	}

	if opts.AllowPlaintextLoopback && !configured {
		for _, addr := range opts.TargetAddrs {
			if !zappqtls.IsLoopbackAddr(addr) {
				return nil, fmt.Errorf("o11y-agent: O11Y_ALLOW_PLAINTEXT_LOOPBACK=true refuses non-loopback ZAP target %q (configure Pure-PQ mTLS via HANZO_ZAP_TLS_* / O11Y_TLS_*)", addr)
			}
		}
		if opts.Logger != nil {
			opts.Logger.Warn("o11y-agent: O11Y_ALLOW_PLAINTEXT_LOOPBACK=true enabled for loopback targets")
		}
		return nil, nil
	}

	if caPath == "" || certPath == "" || keyPath == "" {
		return nil, errors.New("o11y-agent: Pure-PQ mTLS is required (set O11Y_TLS_CA/CERT/KEY or HANZO_ZAP_TLS_CA/CERT/KEY or HANZO_PQ_TLS_DIR; silent plaintext fallback is forbidden)")
	}
	return zappqtls.LoadClientConfig(caPath, certPath, keyPath, opts.ServerName)
}

func envBool(k string) bool {
	v := strings.TrimSpace(os.Getenv(k))
	if v == "" {
		return false
	}
	b, err := strconv.ParseBool(v)
	return err == nil && b
}
