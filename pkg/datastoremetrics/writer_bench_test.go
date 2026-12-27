// Copyright (C) 2025-2026, Hanzo AI Inc. All rights reserved.
// SPDX-License-Identifier: BSD-3-Clause

package datastoremetrics

import (
	"fmt"
	"testing"

	"hanzo.ai/o11y/pkg/zapmetricreceiver"
)

func makeBenchMetricBatch(numCounters, numHistograms int) *zapmetricreceiver.MetricBatch {
	counters := make([]zapmetricreceiver.Metric, numCounters)
	for i := range counters {
		v := float64(i + 1)
		counters[i] = zapmetricreceiver.Metric{
			Labels: map[string]string{
				"method":   "POST",
				"route":    fmt.Sprintf("/v1/chat/%d", i%10),
				"status":   "200",
				"instance": fmt.Sprintf("pod-%d", i),
			},
			Value: &v,
		}
	}

	histograms := make([]zapmetricreceiver.Metric, numHistograms)
	bounds := []float64{0.005, 0.01, 0.025, 0.05, 0.1, 0.25, 0.5, 1, 2.5, 5, 10}
	for i := range histograms {
		cnt := uint64(100 + i)
		sum := 12.34 + float64(i)
		buckets := make([]zapmetricreceiver.Bucket, len(bounds))
		for j, ub := range bounds {
			buckets[j] = zapmetricreceiver.Bucket{
				UpperBound:      ub,
				CumulativeCount: uint64((j + 1) * 9),
			}
		}
		histograms[i] = zapmetricreceiver.Metric{
			Labels: map[string]string{
				"method":   "POST",
				"route":    fmt.Sprintf("/v1/completions/%d", i%5),
				"instance": fmt.Sprintf("pod-%d", i),
			},
			SampleCount: &cnt,
			SampleSum:   &sum,
			Buckets:     buckets,
		}
	}

	return &zapmetricreceiver.MetricBatch{
		AppName: "gateway",
		Version: "1.5.111",
		Resource: map[string]string{
			"deployment.environment": "prod",
			"k8s.cluster.name":       "hanzo-us-east",
			"k8s.namespace.name":     "o11y",
			"host.name":              "dgx-01",
		},
		TimestampNs: 1_700_000_000_000 * 1e6,
		Families: []zapmetricreceiver.MetricFamily{
			{Name: "http_requests_total", Help: "Total HTTP requests", Type: "counter", Metrics: counters},
			{Name: "http_request_duration_seconds", Help: "Request duration", Type: "histogram", Metrics: histograms},
		},
	}
}

func BenchmarkBuildRows_Mixed(b *testing.B) {
	batch := makeBenchMetricBatch(50, 10)
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		ts, samples := buildRows(batch)
		if len(ts) == 0 || len(samples) == 0 {
			b.Fatal("empty rows")
		}
	}
}

func BenchmarkBuildRowsMany_20Batches(b *testing.B) {
	batches := make([]*zapmetricreceiver.MetricBatch, 20)
	for i := range batches {
		batches[i] = makeBenchMetricBatch(10, 4)
	}
	w := &Writer{nowMilli: func() int64 { return 1_700_000_000_000 }}
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		ts, samples := w.buildRowsMany(batches)
		if len(ts) == 0 || len(samples) == 0 {
			b.Fatal("empty rows")
		}
	}
}

func BenchmarkLabelsJSON(b *testing.B) {
	point := map[string]string{"method": "POST", "route": "/v1/chat", "status": "200", "le": "0.25", "__temporality__": "Cumulative"}
	scope := map[string]string{}
	resource := map[string]string{"service.name": "gateway", "service.version": "1.5.111", "deployment.environment": "prod", "host.name": "dgx-01"}
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		s := labelsJSON("http_request_duration_seconds.bucket", point, scope, resource)
		if len(s) == 0 {
			b.Fatal("empty")
		}
	}
}
