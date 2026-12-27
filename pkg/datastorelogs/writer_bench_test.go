// Copyright (C) 2025-2026, Hanzo AI Inc. All rights reserved.
// SPDX-License-Identifier: BSD-3-Clause

package datastorelogs

import (
	"fmt"
	"testing"

	"hanzo.ai/o11y/pkg/zaplogreceiver"
)

func makeBenchLogBatch(n int) *zaplogreceiver.LogBatch {
	records := make([]zaplogreceiver.LogRecord, n)
	for i := range records {
		records[i] = zaplogreceiver.LogRecord{
			TimeUnixNs:   1_700_000_000_000_000_000 + int64(i)*1_000_000,
			Severity:     9,
			SeverityText: "INFO",
			Body:         fmt.Sprintf("request completed path=/v1/chat/completions status=200 req=%d", i),
			Attributes: map[string]any{
				"http.url":         "https://api.hanzo.ai/v1/chat/completions",
				"url.path":         "/v1/chat/completions",
				"http.method":      "POST",
				"http.status_code": float64(200),
				"latency_ms":       float64(12.5 + float64(i%10)*0.25),
				"cached":           i%2 == 0,
				"request.id":       fmt.Sprintf("req-%06d", i),
			},
			TraceID:   fmt.Sprintf("0123456789abcdef0123456789ab%04x", i),
			SpanID:    fmt.Sprintf("0123456789ab%04x", i),
			EventName: "http.request",
		}
	}
	return &zaplogreceiver.LogBatch{
		AppName: "gateway",
		Version: "1.5.111",
		Resource: map[string]string{
			"deployment.environment": "prod",
			"product":                "ai",
			"host.name":              "dgx-01",
		},
		Records: records,
	}
}

func BenchmarkBuildRows_200Logs(b *testing.B) {
	batch := makeBenchLogBatch(200)
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		r := buildRows(batch, "hanzo", testNow)
		if len(r.logs) != 200 {
			b.Fatalf("got %d logs", len(r.logs))
		}
	}
}
