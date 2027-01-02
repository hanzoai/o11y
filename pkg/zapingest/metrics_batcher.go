// Copyright (C) 2025-2026, Hanzo AI Inc. All rights reserved.
// SPDX-License-Identifier: BSD-3-Clause

package zapingest

import (
	"context"
	"errors"
	"log/slog"
	"sync"
	"time"

	"hanzo.ai/o11y/pkg/zapmetricreceiver"
)

const (
	defaultMetricBatchSize     = 128
	defaultMetricFlushInterval = 250 * time.Millisecond
	defaultMetricQueueCap      = 512
	metricBatchWriteTimeout    = 30 * time.Second
	metricBatchDrainTimeout    = 5 * time.Second
)

// metricBatcher coalesces per-resource MetricBatches arriving on the ZAP metric
// receiver into bounded multi-batch WriteMetricsMany inserts so high-cardinality
// collector fleets do not flood event.metric / rollup materialized views with
// one tiny part per resource.
type metricBatcher struct {
	writeMany     func(ctx context.Context, batches []*zapmetricreceiver.MetricBatch) error
	logger        *slog.Logger
	maxBatch      int
	maxPending    int
	flushInterval time.Duration

	mu       sync.Mutex
	pending  []*zapmetricreceiver.MetricBatch
	stopped  bool
	flushCh  chan struct{}
	stopCh   chan struct{}
	doneCh   chan struct{}
	stopOnce sync.Once
}

func newMetricBatcher(
	writeMany func(ctx context.Context, batches []*zapmetricreceiver.MetricBatch) error,
	logger *slog.Logger,
) *metricBatcher {
	if logger == nil {
		logger = slog.Default()
	}
	b := &metricBatcher{
		writeMany:     writeMany,
		logger:        logger,
		maxBatch:      defaultMetricBatchSize,
		maxPending:    defaultMetricQueueCap,
		flushInterval: defaultMetricFlushInterval,
		pending:       make([]*zapmetricreceiver.MetricBatch, 0, defaultMetricBatchSize),
		flushCh:       make(chan struct{}, 1),
		stopCh:        make(chan struct{}),
		doneCh:        make(chan struct{}),
	}
	go b.run()
	return b
}

// Handle implements zapmetricreceiver.Handler. Under normal load batches are
// buffered and coalesced into WriteMetricsMany; if the bounded queue is full,
// Handle applies synchronous backpressure rather than growing unboundedly or
// silently dropping telemetry.
func (b *metricBatcher) Handle(ctx context.Context, batch *zapmetricreceiver.MetricBatch) error {
	if batch == nil || len(batch.Families) == 0 {
		return nil
	}

	b.mu.Lock()
	if b.stopped {
		b.mu.Unlock()
		return errors.New("zapingest: metric batcher stopped")
	}
	if len(b.pending) >= b.maxPending {
		b.mu.Unlock()
		return b.writeMany(ctx, []*zapmetricreceiver.MetricBatch{batch})
	}
	b.pending = append(b.pending, batch)
	shouldFlush := len(b.pending) >= b.maxBatch
	b.mu.Unlock()

	if shouldFlush {
		select {
		case b.flushCh <- struct{}{}:
		default:
		}
	}
	return nil
}

// Stop stops accepting new batches and flushes all buffered batches before returning.
func (b *metricBatcher) Stop() {
	b.stopOnce.Do(func() {
		b.mu.Lock()
		b.stopped = true
		b.mu.Unlock()
		close(b.stopCh)
	})
	<-b.doneCh
}

func (b *metricBatcher) run() {
	defer close(b.doneCh)
	ticker := time.NewTicker(b.flushInterval)
	defer ticker.Stop()

	for {
		select {
		case <-b.flushCh:
			b.flushAll(metricBatchWriteTimeout)
		case <-ticker.C:
			b.flushAll(metricBatchWriteTimeout)
		case <-b.stopCh:
			b.flushAll(metricBatchDrainTimeout)
			return
		}
	}
}

func (b *metricBatcher) drainChunk() []*zapmetricreceiver.MetricBatch {
	b.mu.Lock()
	defer b.mu.Unlock()
	if len(b.pending) == 0 {
		return nil
	}
	n := min(len(b.pending), b.maxBatch)
	chunk := make([]*zapmetricreceiver.MetricBatch, n)
	copy(chunk, b.pending[:n])
	remaining := copy(b.pending, b.pending[n:])
	clear(b.pending[remaining:])
	b.pending = b.pending[:remaining]
	return chunk
}

func (b *metricBatcher) flushAll(timeout time.Duration) {
	for {
		chunk := b.drainChunk()
		if len(chunk) == 0 {
			return
		}
		ctx, cancel := context.WithTimeout(context.Background(), timeout)
		err := b.writeMany(ctx, chunk)
		cancel()
		if err != nil {
			b.logger.Warn("zapingest: coalesced metric batch write failed",
				slog.Int("batches", len(chunk)),
				slog.Any("error", err))
		}
	}
}
