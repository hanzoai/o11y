// Copyright (C) 2026, Hanzo AI Inc. All rights reserved.
// SPDX-License-Identifier: BSD-3-Clause

package zapmetricreceiver

import (
	"context"
	"crypto/tls"
	"encoding/binary"
	"io"
	"log/slog"
	"os"
	"testing"

	"hanzo.ai/o11y/pkg/zappqtls"
	"lux.network/zap"
)

func typedFixture(t testing.TB) []byte {
	t.Helper()
	data, err := os.ReadFile("testdata/metrics_v1.zap")
	if err != nil {
		t.Fatal(err)
	}
	return data
}

func TestTypedMetricFixture(t *testing.T) {
	raw := typedFixture(t)
	msg, err := zap.Parse(raw)
	if err != nil {
		t.Fatal(err)
	}
	if msg.Flags()>>8 != MsgMetricBatchBinary {
		t.Fatal("unexpected message type")
	}
	b, err := decodeBinary(msg)
	if err != nil {
		t.Fatal(err)
	}
	clear(raw) // The receiver releases its frame before queued handlers run.
	if b.AppName != "cloud" || b.Version != "one" || b.Resource["service.instance.id"] != "pod-2" || b.TimestampNs != 1790776417000000000 || len(b.Families) != 4 {
		t.Fatalf("invalid metadata %+v", b)
	}
	f := b.Families
	if f[0].Name != "ready" || f[0].Help != "workers" || f[0].Metrics[0].Labels["zone"] != "east" || *f[0].Metrics[0].Value != 0 || *f[1].Metrics[0].Value != 123.25 {
		t.Fatal("invalid scalar")
	}
	h, s := f[2].Metrics[0], f[3].Metrics[0]
	if *h.SampleCount != 1<<54+7 || *h.SampleSum != 9.5 || len(h.Buckets) != 1 || h.Buckets[0] != (Bucket{1, 2}) || *s.SampleCount != 7 || s.Quantiles[0] != (Quantile{.9, 8.5}) {
		t.Fatal("invalid distribution")
	}
}

func TestTypedRejectsBadRootOrList(t *testing.T) {
	for _, off := range []int{0, 20, 44} {
		raw := typedFixture(t)
		msg, err := zap.Parse(raw)
		if err != nil {
			t.Fatal(err)
		}
		binary.LittleEndian.PutUint32(raw[msg.Root().Offset()+off:], ^uint32(0))
		if _, err := decodeBinary(msg); err == nil {
			t.Fatalf("accepted malformed field %d", off)
		}
	}
}
func TestBinaryOnlyRejectsLegacy(t *testing.T) {
	b := zap.NewBuilder(128)
	root := b.StartObject(16)
	root.SetBytes(0, []byte("{}"))
	root.FinishAsRoot()
	msg, err := zap.Parse(b.FinishWithFlags(MsgMetricBatch << 8))
	if err != nil {
		t.Fatal(err)
	}
	r := Receiver{cfg: Config{BinaryOnly: true, OnBatch: func(context.Context, *MetricBatch) error { t.Fatal("legacy callback"); return nil }}, logger: slog.New(slog.NewTextHandler(io.Discard, nil))}
	_, _ = r.handle(t.Context(), "test", msg)
	if n, e := r.Stats(); n != 0 || e != 1 {
		t.Fatalf("stats %d %d", n, e)
	}
}
func TestStrictServerRejectsIncompleteTLS(t *testing.T) {
	for _, cfg := range []*tls.Config{nil, {}} {
		if _, err := zappqtls.StrictServerTLS(cfg); err == nil {
			t.Fatal("accepted incomplete TLS")
		}
	}
}
func BenchmarkTypedMetricDecode(b *testing.B) {
	msg, err := zap.Parse(typedFixture(b))
	if err != nil {
		b.Fatal(err)
	}
	b.ReportAllocs()
	for b.Loop() {
		if _, err := decodeBinary(msg); err != nil {
			b.Fatal(err)
		}
	}
}
