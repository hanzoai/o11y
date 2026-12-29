// Copyright (C) 2026, Hanzo AI Inc. All rights reserved.
// SPDX-License-Identifier: BSD-3-Clause

package zapreceiver

import (
	"context"
	"encoding/binary"
	"io"
	"log/slog"
	"os"
	"reflect"
	"testing"

	"go.opentelemetry.io/otel/attribute"
	"lux.network/zap"
)

func traceFrame(t testing.TB) *zap.Message {
	t.Helper()
	raw, err := os.ReadFile("testdata/spans_v1.zap")
	if err != nil {
		t.Fatal(err)
	}
	msg, err := zap.Parse(raw)
	if err != nil {
		t.Fatal(err)
	}
	return msg
}
func TestSpanFixture(t *testing.T) {
	m := traceFrame(t)
	if m.Flags()>>8 != MsgSpanBatchBinary {
		t.Fatal("unexpected message")
	}
	b, err := decodeSpans(m)
	if err != nil {
		t.Fatal(err)
	}
	clear(m.Bytes())
	if b.AppName != "cloud" || b.Version != "v1" || b.Resource["service.instance.id"] != "worker-1" || b.Resource["ordinal"] != "7" || b.ResourceAttributes["ordinal"] != int64(7) || len(b.Spans) != 1 {
		t.Fatalf("metadata %+v", b)
	}
	s := b.Spans[0]
	if s.TraceID != "01020300000000000000000000000000" || s.SpanID != "0200000000000000" || s.ParentSpanID != "0100000000000000" || s.Name != "render" || s.Kind != "server" || s.StartUnixNs != 1790000000123456789 || s.EndUnixNs != s.StartUnixNs+74 || s.StatusCode != "error" || s.StatusMsg != "timeout" {
		t.Fatalf("span %+v", s)
	}
	if len(s.Events) != 1 || s.Events[0].Name != "wait" || s.Events[0].TimeUnixNs != s.StartUnixNs+1 || s.Events[0].Attributes["worker"] != "evo" {
		t.Fatalf("events %+v", s.Events)
	}
	expected := map[string]any{"none": nil, "ok": true, "count": int64(1<<55 + 1), "ratio": .5, "name": "a\x00b", "flags": []bool{true, false}, "ints": []int64{-1, 1<<56 + 3}, "floats": []float64{.25, -3}, "tags": []string{"z", "λ"}, "bytes": []byte{0, 255}, "mixed": []attribute.Value{attribute.Int64Value(-2), attribute.SliceValue(attribute.StringValue("nested"))}}
	if !reflect.DeepEqual(s.Attributes, expected) {
		t.Fatalf("attributes %#v", s.Attributes)
	}
}
func TestBadTypedSpans(t *testing.T) {
	for _, field := range []string{"version", "list", "kind", "string"} {
		m := traceFrame(t)
		root := m.Root()
		attr := root.List(32).ObjectPtr(0).List(64).ObjectPtr(0)
		off := map[string]int{"version": root.Offset(), "list": root.Offset() + 36, "kind": attr.Offset() + 8, "string": attr.Offset() + 4}[field]
		binary.LittleEndian.PutUint32(m.Bytes()[off:], ^uint32(0))
		if _, err := decodeSpans(m); err == nil {
			t.Fatalf("accepted corrupt %s", field)
		}
	}
}
func BenchmarkTypedSpanDecode(b *testing.B) {
	m := traceFrame(b)
	b.ReportAllocs()
	for b.Loop() {
		if _, err := decodeSpans(m); err != nil {
			b.Fatal(err)
		}
	}
}

func TestBinaryOnlyDropsLegacyEnvelope(t *testing.T) {
	b := zap.NewBuilder(64)
	root := b.StartObject(16)
	root.SetBytes(0, []byte("{}"))
	root.FinishAsRoot()
	msg, err := zap.Parse(b.FinishWithFlags(MsgSpanBatch << 8))
	if err != nil {
		t.Fatal(err)
	}
	r := Receiver{cfg: Config{BinaryOnly: true, Logger: slog.New(slog.NewTextHandler(io.Discard, nil)), OnBatch: func(context.Context, *SpanBatch) error { t.Fatal("legacy callback"); return nil }}}
	_, _ = r.handle(t.Context(), "test", msg)
	if n, dropped := r.Stats(); n != 0 || dropped != 1 {
		t.Fatalf("stats %d %d", n, dropped)
	}
}
