// Copyright (C) 2025-2026, Lux Industries Inc. All rights reserved.
// SPDX-License-Identifier: BSD-3-Clause

// Package zapmetricreceiver is the o11y-side endpoint of the ZAP-native
// metric transport defined by luxfi/metric.
//
// The receiver accepts typed v1 metric roots (0x82) and, during migration,
// legacy JSON envelopes (2). BinaryOnly disables the legacy decoder.
//
// This sits alongside pkg/zapreceiver (which serves MsgSpanBatch=1).
// Both bind the same canonical o11y ZAP port (:4317) but a single
// luxfi/zap node multiplexes by MsgType in the envelope flags upper
// byte, so one zap.Node instance can host BOTH handlers concurrently.
//
// Usage:
//
//	rcv, err := zapmetricreceiver.New(zapmetricreceiver.Config{
//	    Listen: ":4317",
//	    OnBatch: func(ctx context.Context, b *MetricBatch) error {
//	        return datastoreWriter.WriteMetrics(ctx, b)
//	    },
//	})
//	if err != nil { return err }
//	defer rcv.Stop()
package zapmetricreceiver

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strconv"
	"strings"
	"sync/atomic"

	"hanzo.ai/o11y/pkg/zappqtls"
	"lux.network/zap"
)

// MsgMetricBatch is the canonical ZAP MsgType for metric batches.
// Must match luxfi/metric.MsgMetricBatch.
const MsgMetricBatch uint16 = 2

// MetricBatch is the JSON shape decoded out of the ZAP envelope.
// Field layout mirrors luxfi/metric.MetricBatch — keep in lockstep.
type MetricBatch struct {
	AppName     string            `json:"appName,omitempty"`
	Version     string            `json:"version,omitempty"`
	Resource    map[string]string `json:"resource,omitempty"`
	TimestampNs int64             `json:"timestampNs"`
	Families    []MetricFamily    `json:"families"`
}

// MetricFamily is the JSON-stable wire shape of a metric family.
type MetricFamily struct {
	Name    string   `json:"name"`
	Help    string   `json:"help,omitempty"`
	Type    string   `json:"type"` // counter | gauge | histogram | summary
	Metrics []Metric `json:"metrics"`
}

// Metric is the JSON-stable wire shape of a single metric sample.
type Metric struct {
	Labels      map[string]string `json:"labels,omitempty"`
	Value       *float64          `json:"value,omitempty"`
	SampleCount *uint64           `json:"sampleCount,omitempty"`
	SampleSum   *float64          `json:"sampleSum,omitempty"`
	Buckets     []Bucket          `json:"buckets,omitempty"`
	Quantiles   []Quantile        `json:"quantiles,omitempty"`
}

type Bucket struct {
	UpperBound      float64 `json:"upperBound"`
	CumulativeCount uint64  `json:"cumulativeCount"`
}

type Quantile struct {
	Quantile float64 `json:"quantile"`
	Value    float64 `json:"value"`
}

// Handler ingests one MetricBatch. Implementations should write to the
// telemetry store; return error to log + drop (the sender doesn't wait
// on the response).
type Handler func(ctx context.Context, batch *MetricBatch) error

// Config drives the receiver.
type Config struct {
	// BinaryOnly rejects legacy JSON envelopes after exporter migration.
	BinaryOnly bool
	// RequirePurePQ enforces ML-DSA mTLS and ML-KEM-1024 even on loopback.
	RequirePurePQ bool
	// Listen is where the ZAP server binds. A host:port binds TCP; a path —
	// anything starting /, ./, ../ or @ — binds a unix socket, because zap
	// reads the address's form to choose the network. Empty defaults to
	// ":4319", the canonical o11y ZAP port for metrics.
	//
	// A socket is the right answer where sender and receiver share a pod: it
	// needs no port, cannot be reached from another pod, and lets the
	// filesystem's permissions say who may write telemetry. A TCP ear is
	// reachable by anything in the cluster. Shared with
	// pkg/zapreceiver (span transport); a single zap.Node serves both
	// MsgTypes when wired with both handlers.
	Listen string

	// NodeID is the server-side ZAP node identifier (sent in handshake).
	// Empty defaults to "o11y-zapmetricreceiver".
	NodeID string

	// OnBatch is the metric-ingest callback. Required.
	OnBatch Handler

	// Logger — defaults to slog.Default().
	Logger *slog.Logger

	// TLS optionally supplies a server TLS config for TCP listeners. When nil on
	// a TCP listener, HANZO_ZAP_TLS_* / HANZO_PQ_TLS_DIR are loaded fail-closed
	// via zappqtls.ServerConfigForListen (Pure-PQ TLS 1.3 mTLS; non-loopback TCP
	// refuses silent plaintext fallback).
	TLS *tls.Config
}

// Receiver hosts a luxfi/zap node that accepts MsgMetricBatch messages
// and dispatches each one through the configured Handler.
type Receiver struct {
	cfg     Config
	node    *zap.Node
	logger  *slog.Logger
	closed  atomic.Bool
	batches atomic.Uint64
	errors  atomic.Uint64
}

// New constructs and starts the receiver. Returns when the listener is
// bound; failure to bind returns an error and no goroutine is started.
func New(cfg Config) (*Receiver, error) {
	if cfg.OnBatch == nil {
		return nil, errors.New("zapmetricreceiver: OnBatch handler is required")
	}
	if cfg.Listen == "" {
		cfg.Listen = ":4319"
	}
	if cfg.NodeID == "" {
		cfg.NodeID = "o11y-zapmetricreceiver"
	}
	if cfg.Logger == nil {
		cfg.Logger = slog.Default()
	}

	// Listen is passed to zap WHOLE. zap.Network reads its form to choose the
	// network — a leading /, ./, ../ or @ is a unix socket, anything else is
	// TCP — so a path here binds a socket with no other change. This used to
	// narrow the address through parsePort into NodeConfig.Port, which threw
	// the host away and made a socket path unrepresentable: the receiver could
	// only ever bind a TCP port, while both emit sides already spoke either.
	//
	// A socket is what the in-pod hop wants. ~110 plugin processes and the o11y
	// process share a pod and a run directory, so their telemetry crosses
	// loopback TCP today for no reason, unauthenticated on 0.0.0.0. Over a
	// socket the filesystem's own permissions decide who may write, which is
	// the discipline the rest of the plane already keeps (0700 dir, 0600 sock).
	tlsCfg := cfg.TLS
	if zap.Network(cfg.Listen) == "tcp" {
		if _, err := portOf(cfg.Listen); err != nil {
			return nil, fmt.Errorf("zapmetricreceiver: invalid Listen %q: %w", cfg.Listen, err)
		}
		if tlsCfg == nil {
			var err error
			tlsCfg, err = zappqtls.ServerConfigForListen(cfg.Listen)
			if err != nil {
				return nil, fmt.Errorf("zapmetricreceiver: pq-mtls config: %w", err)
			}
		}
	}

	if cfg.RequirePurePQ {
		var err error
		tlsCfg, err = zappqtls.StrictServerTLS(tlsCfg)
		if err != nil {
			return nil, err
		}
	}
	r := &Receiver{
		cfg:    cfg,
		logger: cfg.Logger,
	}
	r.node = zap.NewNode(zap.NodeConfig{
		NodeID:      cfg.NodeID,
		ServiceType: "_o11y._tcp",
		Address:     cfg.Listen,
		TLS:         tlsCfg,
		Logger:      cfg.Logger,
		NoDiscovery: true,
	})
	r.node.Handle(MsgMetricBatch, r.handle)
	r.node.Handle(MsgMetricBatchBinary, r.handle)
	if err := r.node.Start(); err != nil {
		return nil, fmt.Errorf("zapmetricreceiver: start node: %w", err)
	}
	cfg.Logger.Info("o11y zap metric receiver listening",
		"listen", cfg.Listen, "nodeID", cfg.NodeID, "msgType", MsgMetricBatch, "pq_mtls", tlsCfg != nil)
	return r, nil
}

// Stop closes the listener and drains in-flight handlers. Safe to call
// multiple times.
func (r *Receiver) Stop() {
	if r.closed.Swap(true) {
		return
	}
	if r.node != nil {
		r.node.Stop()
	}
}

// Stats returns the running counters (batches processed, decode errors).
// Cheap; intended for /healthz and Prometheus scrape.
func (r *Receiver) Stats() (batches, errors uint64) {
	return r.batches.Load(), r.errors.Load()
}

func (r *Receiver) handle(ctx context.Context, peerID string, msg *zap.Message) (*zap.Message, error) {
	var batch MetricBatch
	var err error
	switch msg.Flags() >> 8 {
	case MsgMetricBatchBinary:
		batch, err = decodeBinary(msg)
	case MsgMetricBatch:
		if r.cfg.BinaryOnly {
			err = errors.New("legacy metric batch disabled")
		} else {
			err = json.Unmarshal(msg.Root().Bytes(0), &batch)
		}
	default:
		err = errors.New("unexpected metric message type")
	}
	if err != nil {
		r.errors.Add(1)
		r.logger.Warn("zapmetricreceiver: decode batch",
			"peerID", peerID, "size", msg.Size(), "err", err)
		return nil, nil
	}
	if err := r.cfg.OnBatch(ctx, &batch); err != nil {
		r.errors.Add(1)
		r.logger.Warn("zapmetricreceiver: handler returned error",
			"peerID", peerID, "appName", batch.AppName, "err", err)
		return nil, nil
	}
	r.batches.Add(1)
	return nil, nil
}

// portOf parses a host:port string into the numeric port (host part
// ignored — luxfi/zap binds 0.0.0.0 by default).
func portOf(listen string) (int, error) {
	listen = strings.TrimSpace(listen)
	if listen == "" {
		return 4319, nil
	}
	// Accept ":4317", "0.0.0.0:4317", "[::]:4317"
	idx := strings.LastIndex(listen, ":")
	if idx < 0 {
		// Bare port like "4317"
		return strconv.Atoi(listen)
	}
	return strconv.Atoi(listen[idx+1:])
}
