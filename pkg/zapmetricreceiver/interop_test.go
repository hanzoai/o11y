// Copyright (C) 2026, Hanzo AI Inc. All rights reserved.
// SPDX-License-Identifier: BSD-3-Clause

//go:build metricwire

package zapmetricreceiver

import (
	"context"
	"fmt"
	"testing"
	"time"

	"hanzo.ai/o11y/pkg/zappqtls"
	"lux.network/metric"
)

// Run with the matching typed lux.network/metric module. This opt-in test
// spans two repos so the dual decoder can land before the exporter release.
func TestBinaryExporterPurePQRoundTrip(t *testing.T) {
	ca, cert, key := generateMetricMLDSAPKI(t)
	st, err := zappqtls.LoadServerConfig(cert, key, ca)
	if err != nil {
		t.Fatal(err)
	}
	ct, err := zappqtls.LoadClientConfig(ca, cert, key, "localhost")
	if err != nil {
		t.Fatal(err)
	}
	addr := fmt.Sprintf("127.0.0.1:%d", freePort(t))
	got := make(chan *MetricBatch, 1)
	r, err := New(Config{Listen: addr, TLS: st, BinaryOnly: true, RequirePurePQ: true, OnBatch: func(_ context.Context, b *MetricBatch) error { got <- b; return nil }})
	if err != nil {
		t.Fatal(err)
	}
	defer r.Stop()
	exp, err := metric.NewZAPExporter(metric.ZAPExporterConfig{Endpoint: addr, AppName: "test-pod", TLS: ct, RequirePurePQ: true, Binary: true, Resource: map[string]string{"service.instance.id": "pod-1"}})
	if err != nil {
		t.Fatal(err)
	}
	defer exp.Shutdown(context.Background())
	err = exp.Export(t.Context(), []*metric.MetricFamily{{Name: "requests", Type: metric.MetricTypeCounter, Metrics: []metric.Metric{{Labels: []metric.LabelPair{{Name: "class", Value: "200"}}, Value: metric.MetricValue{Value: 42}}}}})
	if err != nil {
		t.Fatal(err)
	}
	select {
	case b := <-got:
		m := b.Families[0].Metrics[0]
		if b.AppName != "test-pod" || b.Resource["service.instance.id"] != "pod-1" || m.Labels["class"] != "200" || *m.Value != 42 {
			t.Fatalf("unexpected batch %+v", b)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("missing typed batch")
	}
}
