// Copyright (C) 2026, Hanzo AI Inc. All rights reserved.
// SPDX-License-Identifier: BSD-3-Clause

//go:build tracewire

package zapreceiver_test

import (
	"context"
	"fmt"
	"path/filepath"
	"testing"
	"time"

	"go.opentelemetry.io/otel/attribute"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	"hanzo.ai/o11y/pkg/zappqtls"
	"hanzo.ai/o11y/pkg/zapreceiver"
	"lux.network/trace"
)

func TestRealTraceExporter(t *testing.T) {
	for _, network := range []string{"unix", "pure-pq", "dual"} {
		t.Run(network, func(t *testing.T) {
			got := make(chan *zapreceiver.SpanBatch, 1)
			rc := zapreceiver.Config{BinaryOnly: network != "dual", OnBatch: func(_ context.Context, b *zapreceiver.SpanBatch) error { got <- b; return nil }}
			ec := trace.ExporterConfig{Binary: true}
			if network == "unix" {
				rc.Listen = filepath.Join(t.TempDir(), "traces.sock")
			} else {
				ca, cert, key := generateSpanMLDSAPKI(t)
				var err error
				rc.Listen = fmt.Sprintf("127.0.0.1:%d", freePort(t))
				rc.TLS, err = zappqtls.LoadServerConfig(cert, key, ca)
				if err != nil {
					t.Fatal(err)
				}
				ec.TLS, err = zappqtls.LoadClientConfig(ca, cert, key, "localhost")
				if err != nil {
					t.Fatal(err)
				}
			}
			r, err := zapreceiver.New(rc)
			if err != nil {
				t.Fatal(err)
			}
			defer r.Stop()
			ec.Endpoint = rc.Listen
			e, err := trace.NewZAPExporter(ec, "worker", "1")
			if err != nil {
				t.Fatal(err)
			}
			defer e.Shutdown(context.Background())
			stub := tracetest.SpanStub{Name: "predict", StartTime: time.Now(), EndTime: time.Now(), Attributes: []attribute.KeyValue{attribute.Int64("count", 1<<56+3)}}
			if err := e.ExportSpans(t.Context(), []sdktrace.ReadOnlySpan{stub.Snapshot()}); err != nil {
				t.Fatal(err)
			}
			select {
			case b := <-got:
				if b.AppName != "worker" || b.Spans[0].Attributes["count"] != int64(1<<56+3) {
					t.Fatalf("batch %+v", b)
				}
			case <-time.After(3 * time.Second):
				t.Fatal("missing typed batch")
			}
		})
	}
}
