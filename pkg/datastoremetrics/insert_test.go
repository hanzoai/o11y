// Copyright (C) 2026, Hanzo AI Inc. All rights reserved.
// SPDX-License-Identifier: BSD-3-Clause

package datastoremetrics

import (
	"context"
	"errors"
	"strings"
	"testing"

	datastore "github.com/hanzo-ds/go"
	"github.com/hanzo-ds/go/lib/driver"
	"hanzo.ai/o11y/pkg/zapmetricreceiver"
)

// fakeConn counts the rows of each insert, by table, and can refuse the next one.
type fakeConn struct {
	datastore.Conn
	series, samples []int
	refuse          bool
}

func (c *fakeConn) PrepareBatch(_ context.Context, query string, _ ...driver.PrepareBatchOption) (driver.Batch, error) {
	return &fakeBatch{conn: c, series: strings.Contains(query, ".series ")}, nil
}

type fakeBatch struct {
	driver.Batch
	conn   *fakeConn
	series bool
	rows   int
}

func (b *fakeBatch) Append(...any) error { b.rows++; return nil }
func (b *fakeBatch) Close() error        { return nil }
func (b *fakeBatch) Send() error {
	if b.conn.refuse {
		b.conn.refuse = false
		return errors.New("refused")
	}
	if b.series {
		b.conn.series = append(b.conn.series, b.rows)
	} else {
		b.conn.samples = append(b.conn.samples, b.rows)
	}
	return nil
}

func TestSeriesWrittenOncePerHourAfterSuccess(t *testing.T) {
	const hour = 3_600_000 * 1_000_000 // ns
	at := func(ns int64) []*zapmetricreceiver.MetricBatch {
		return []*zapmetricreceiver.MetricBatch{{
			TimestampNs: ns,
			Families: []zapmetricreceiver.MetricFamily{{
				Name: "up", Type: "gauge",
				Metrics: []zapmetricreceiver.Metric{{Value: f64(1)}},
			}},
		}}
	}
	conn := &fakeConn{refuse: true}
	w := NewWriter(conn)
	ctx := context.Background()

	if err := w.WriteMetricsMany(ctx, at(hour)); err == nil {
		t.Fatal("a refused insert must be reported")
	}
	for _, ns := range []int64{hour, hour + 1e9, 2 * hour} {
		if err := w.WriteMetricsMany(ctx, at(ns)); err != nil {
			t.Fatalf("write: %v", err)
		}
	}
	if len(conn.series) != 2 {
		t.Fatalf("series inserts = %v, want one for each of two hours", conn.series)
	}
	if len(conn.samples) != 3 {
		t.Fatalf("sample inserts = %v, want 3", conn.samples)
	}
}
