// Copyright (C) 2025-2026, Hanzo AI Inc. All rights reserved.
// SPDX-License-Identifier: BSD-3-Clause

package datastoretraces

import (
	"fmt"
	"testing"

	"hanzo.ai/o11y/pkg/zapreceiver"
)

func makeBenchSpanBatch(n int) *zapreceiver.SpanBatch {
	spans := make([]zapreceiver.Span, n)
	for i := range spans {
		spans[i] = zapreceiver.Span{
			TraceID:      fmt.Sprintf("0123456789abcdef0123456789ab%04x", i/4),
			SpanID:       fmt.Sprintf("0123456789ab%04x", i),
			ParentSpanID: fmt.Sprintf("0123456789ab%04x", i/4),
			Name:         fmt.Sprintf("POST /v1/op/%d", i%8),
			Kind:         "SPAN_KIND_SERVER",
			StartUnixNs:  1_700_000_000_000_000_000 + int64(i)*1_000_000,
			EndUnixNs:    1_700_000_000_000_000_000 + int64(i)*1_000_000 + 25_000_000,
			Attributes: map[string]any{
				"http.url":         "https://api.hanzo.ai/v1/chat/completions",
				"url.path":         "/v1/chat/completions",
				"http.method":      "POST",
				"http.status_code": float64(200),
				"latency_ms":       float64(25.0),
				"cached":           i%2 == 0,
				"tenant.tier":      "enterprise",
			},
			StatusCode: "STATUS_CODE_OK",
		}
	}
	return &zapreceiver.SpanBatch{
		AppName: "gateway",
		Version: "1.5.111",
		Resource: map[string]string{
			"deployment.environment": "prod",
			"product":                "ai",
			"host.name":              "dgx-01",
		},
		Spans: spans,
	}
}

func BenchmarkBuildRows_200Spans(b *testing.B) {
	batch := makeBenchSpanBatch(200)
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		r := buildRows(batch, "hanzo", testNow)
		if len(r.spans) != 200 {
			b.Fatalf("got %d spans", len(r.spans))
		}
	}
}
