package zaplogreceiver

import (
	"context"
	"log/slog"
	"math"
	"testing"

	"lux.network/zap"
)

func testFrame(t testing.TB, version, kind, key uint32) *zap.Message {
	t.Helper()
	b := zap.NewBuilder(512)
	a := b.StartObject(24)
	a.SetUint32(8, kind)
	a.SetUint32(12, key)
	a.SetInt64(16, math.MaxInt64)
	p := a.Finish()
	attrs := b.StartList(4)
	attrs.AddObjectPtr(p)
	off, n := attrs.Finish()
	row := b.StartObject(72)
	row.SetInt64(0, 1798500000000000001)
	row.SetText(32, "request")
	row.SetList(64, off, n)
	p = row.Finish()
	rows := b.StartList(4)
	rows.AddObjectPtr(p)
	off, n = rows.Finish()
	root := b.StartObject(40)
	root.SetUint32(0, version)
	root.SetList(32, off, n)
	root.FinishAsRoot()
	m, err := zap.Parse(b.FinishWithFlags(MsgLogBatchBinary << 8))
	if err != nil {
		t.Fatal(err)
	}
	return m
}
func TestTypedLogDecoder(t *testing.T) {
	msg := testFrame(t, 1, 3, 9)
	batch, err := decodeBinary(msg)
	if err != nil {
		t.Fatal(err)
	}
	clear(msg.Bytes())
	if len(batch.Records) != 1 || batch.Records[0].Attributes["duration_ms"] != int64(math.MaxInt64) || batch.Records[0].Body != "request" || batch.Records[0].TimeUnixNs != 1798500000000000001 {
		t.Fatalf("lost data: %+v", batch)
	}
	for _, bad := range []*zap.Message{testFrame(t, 2, 3, 9), testFrame(t, 1, 99, 9), testFrame(t, 1, 3, 11), testFrame(t, 1, 2, 9)} {
		if _, err := decodeBinary(bad); err == nil {
			t.Fatal("accepted invalid batch")
		}
	}
}
func TestBinaryOnlyRejectsJSON(t *testing.T) {
	r := Receiver{cfg: Config{Logger: slog.New(slog.DiscardHandler), BinaryOnly: true, OnBatch: func(context.Context, *LogBatch) error { t.Fatal("unexpected dispatch"); return nil }}}
	b := zap.NewBuilder(128)
	root := b.StartObject(16)
	root.SetText(0, "{}")
	root.FinishAsRoot()
	msg, err := zap.Parse(b.FinishWithFlags(MsgLogBatch << 8))
	if err != nil {
		t.Fatal(err)
	}
	_, _ = r.handle(context.Background(), "local", msg)
	if ok, bad := r.Stats(); ok != 0 || bad != 1 {
		t.Fatal("bad accounting")
	}
}
func BenchmarkDecodeTypedLog(b *testing.B) {
	msg := testFrame(b, 1, 3, 9)
	b.ReportAllocs()
	for b.Loop() {
		if _, err := decodeBinary(msg); err != nil {
			b.Fatal(err)
		}
	}
}

func TestTypedLogTCPRequiresPurePQEvenOnLoopback(t *testing.T) {
	for _, key := range []string{"HANZO_ZAP_TLS_CA", "HANZO_ZAP_TLS_CERT", "HANZO_ZAP_TLS_KEY", "HANZO_PQ_TLS_DIR"} {
		t.Setenv(key, "")
	}
	t.Setenv("HANZO_ZAP_REQUIRE_PQ", "false")
	for _, binaryOnly := range []bool{false, true} {
		r, err := New(Config{Listen: "127.0.0.1:0", RequirePurePQ: !binaryOnly, BinaryOnly: binaryOnly, OnBatch: func(context.Context, *LogBatch) error { return nil }})
		if err == nil {
			r.Stop()
			t.Fatal("allowed plaintext TCP with strict logs")
		}
	}
}
