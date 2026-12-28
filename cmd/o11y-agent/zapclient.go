// Copyright (C) 2025-2026, Hanzo AI Inc. All rights reserved.
// SPDX-License-Identifier: BSD-3-Clause

package main

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"os"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"hanzo.ai/fabric"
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
	tunnel *ztTunnel

	sent   atomic.Uint64
	errors atomic.Uint64
}

// ztTunnel bridges a single lux.network/zap TCP socket over a hanzo.ai/fabric
// zero-trust stream so *.zt and zt:// o11y-ingest targets dial via OpenZiti
// with zero CoreDNS lookup while keeping Pure-PQ mTLS 1.3 end-to-end.
type ztTunnel struct {
	addr   string
	ln     net.Listener
	remote net.Conn
	local  net.Conn
	mu     sync.Mutex
	done   chan struct{}
	once   sync.Once
}

func openZTTunnel(ctx context.Context, service string) (*ztTunnel, error) {
	dialCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	remote, err := fabric.DialContext(dialCtx, service)
	if err != nil {
		return nil, fmt.Errorf("fabric dial %q: %w", service, err)
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		_ = remote.Close()
		return nil, fmt.Errorf("fabric loopback listen: %w", err)
	}
	t := &ztTunnel{
		addr:   ln.Addr().String(),
		ln:     ln,
		remote: remote,
		done:   make(chan struct{}),
	}
	go t.serve()
	return t, nil
}

func (t *ztTunnel) serve() {
	defer close(t.done)
	defer func() { _ = t.ln.Close() }()
	defer func() { _ = t.remote.Close() }()

	local, err := t.ln.Accept()
	if err != nil {
		return
	}
	_ = t.ln.Close()

	t.mu.Lock()
	t.local = local
	t.mu.Unlock()
	defer func() { _ = local.Close() }()

	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		_, _ = io.Copy(t.remote, local)
		_ = t.remote.Close()
	}()
	go func() {
		defer wg.Done()
		_, _ = io.Copy(local, t.remote)
		_ = local.Close()
	}()
	wg.Wait()
}

func (t *ztTunnel) Close() {
	if t == nil {
		return
	}
	t.once.Do(func() {
		_ = t.ln.Close()
		_ = t.remote.Close()
		t.mu.Lock()
		local := t.local
		t.mu.Unlock()
		if local != nil {
			_ = local.Close()
		}
		<-t.done
	})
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
	if s.tunnel != nil {
		s.tunnel.Close()
		s.tunnel = nil
	}

	dialAddr := s.addr
	tlsCfg := s.tlsCfg
	var tun *ztTunnel
	if svc, ok := fabric.ServiceName(s.addr); ok {
		var err error
		tun, err = openZTTunnel(context.Background(), svc)
		if err != nil {
			return fmt.Errorf("zap connect %s: %w", s.addr, err)
		}
		dialAddr = tun.addr
		if tlsCfg != nil {
			cloned := tlsCfg.Clone()
			if (cloned.ServerName == "" || fabric.IsHost(cloned.ServerName)) && len(cloned.Certificates) > 0 {
				host := cloned.ServerName
				if host == "" {
					host = svc + ".zt"
				}
				cloned.ServerName = fabric.MeshServerName(host, cloned.Certificates[0])
			}
			tlsCfg = cloned
		}
	}

	node := zap.NewNode(zap.NodeConfig{
		NodeID:      s.nodeID,
		ServiceType: "_o11y._tcp",
		Port:        0,
		NoDiscovery: true,
		TLS:         tlsCfg,
		Logger:      s.logger,
	})
	if err := node.Start(); err != nil {
		tun.Close()
		return fmt.Errorf("zap start: %w", err)
	}
	peerID, err := node.ConnectDirectID(dialAddr)
	if err != nil {
		node.Stop()
		tun.Close()
		return fmt.Errorf("zap connect %s: %w", s.addr, err)
	}
	s.node = node
	s.peerID = peerID
	s.tunnel = tun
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
	if s.tunnel != nil {
		s.tunnel.Close()
		s.tunnel = nil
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
	CAPath                 string
	CertPath               string
	KeyPath                string
	ServerName             string
	TargetAddrs            []string
	AllowPlaintextLoopback bool
	InsecurePlaintext      bool
	Logger                 *slog.Logger
}

// loadClientPQTLS enforces fail-closed Pure-PQ TLS 1.3 mTLS (MLKEM1024 +
// ML-DSA-65 client & server certs, zero hybrid X25519MLKEM768, zero P-256).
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
