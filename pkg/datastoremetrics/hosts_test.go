package datastoremetrics

import (
	"context"
	"encoding/json"
	"math"
	"testing"

	datastore "github.com/hanzo-ds/go"
	"github.com/hanzo-ds/go/lib/driver"
	"github.com/stretchr/testify/require"
	"hanzo.ai/o11y/pkg/telemetrymetrics"
	"hanzo.ai/o11y/pkg/types/authtypes"
	"hanzo.ai/o11y/pkg/zapmetricreceiver"
)

type hostCapture struct {
	datastore.Conn
	statements []string
	rows       [][]any
	sent       int
}

type hostInsert struct {
	driver.Batch
	db *hostCapture
}

func (c *hostCapture) PrepareBatch(_ context.Context, q string, _ ...driver.PrepareBatchOption) (driver.Batch, error) {
	c.statements = append(c.statements, q)
	return &hostInsert{db: c}, nil
}

func (b *hostInsert) Append(v ...any) error {
	b.db.rows = append(b.db.rows, v)
	return nil
}

func (b *hostInsert) Send() error  { b.db.sent++; return nil }
func (b *hostInsert) Close() error { return nil }

func hostBatch() *zapmetricreceiver.MetricBatch {
	return &zapmetricreceiver.MetricBatch{
		TimestampNs: 1790776417000000000,
		Resource:    map[string]string{"host.name": "shared", "org": "spoof", "mountpoint": "/wrong"},
		Families: []zapmetricreceiver.MetricFamily{
			{Name: telemetrymetrics.HostDisk, Type: "gauge", Metrics: []zapmetricreceiver.Metric{{
				Value: f64(0.12), Labels: map[string]string{
					"mountpoint": "/", "host.name": "wrong", "org_id": "other", "hanzo.org": "other", "a\"b": "\u0000",
				},
			}}},
		},
	}
}

func TestOwnedHostWrites(t *testing.T) {
	db := &hostCapture{}
	w := NewWriter(db)
	a, b := hostBatch(), hostBatch()
	b.TimestampNs += 15e9
	b.Families[0].Metrics[0].Value = f64(0.31)
	require.Error(t, w.WriteMetrics(t.Context(), a))
	require.Empty(t, db.statements)
	require.NoError(t, w.WriteMetricsMany(authtypes.NewContextWithTenant(t.Context(), "east"),
		[]*zapmetricreceiver.MetricBatch{a, nil, b}))
	require.NoError(t, w.WriteMetrics(authtypes.NewContextWithTenant(t.Context(), "west"), b))
	require.Len(t, db.statements, 2)
	require.Equal(t, 2, db.sent)
	for _, q := range db.statements {
		require.Contains(t, q, "INSERT INTO event.host (org, unix_milli, metric_name, labels, value)")
	}
	require.Len(t, db.rows, 3)
	for i, org := range []string{"east", "east", "west"} {
		row := db.rows[i]
		require.Len(t, row, 5)
		require.Equal(t, org, row[0])
		want := b
		if i == 0 {
			want = a
		}
		require.Equal(t, want.TimestampNs/1e6, row[1])
		require.Equal(t, telemetrymetrics.HostDisk, row[2])
		var attrs map[string]string
		require.NoError(t, json.Unmarshal([]byte(row[3].(string)), &attrs))
		require.Equal(t, map[string]string{"host.name": "shared", "mountpoint": "/", "a\"b": "\u0000"}, attrs)
		require.Equal(t, *want.Families[0].Metrics[0].Value, row[4])
	}
	require.Equal(t, "spoof", a.Resource["org"])
}

func TestSplitHostsBeforeDelivery(t *testing.T) {
	db := &hostCapture{}
	w := NewWriter(db)
	ctx := authtypes.NewContextWithTenant(t.Context(), "east")
	b := hostBatch()
	b.Families = append(b.Families, zapmetricreceiver.MetricFamily{Name: "system.memory.usage", Type: "gauge"})
	hosts, other := SplitHosts(b)
	require.Len(t, b.Families, 2)
	require.Equal(t, b.Families[:1], hosts.Families)
	require.Equal(t, b.Families[1:], other.Families)
	require.NoError(t, ValidateHosts(hosts))
	require.Error(t, w.WriteMetrics(ctx, b))
	require.Error(t, w.WriteMetricsMany(ctx, []*zapmetricreceiver.MetricBatch{hosts, other}))
	require.Empty(t, db.statements)
	a, empty := SplitHosts(hosts)
	require.Same(t, hosts, a)
	require.Nil(t, empty)
	empty, rest := SplitHosts(other)
	require.Same(t, other, rest)
	require.Nil(t, empty)
}

func TestMalformedHostsNeverReachStorage(t *testing.T) {
	db := &hostCapture{}
	w := NewWriter(db)
	ctx := authtypes.NewContextWithTenant(t.Context(), "east")
	for _, change := range []func(*zapmetricreceiver.MetricBatch){
		func(b *zapmetricreceiver.MetricBatch) { b.Resource["host.name"] = " " },
		func(b *zapmetricreceiver.MetricBatch) { b.TimestampNs = 0 },
		func(b *zapmetricreceiver.MetricBatch) { b.Families[0].Type = "counter" },
		func(b *zapmetricreceiver.MetricBatch) { b.Families[0].Metrics = nil },
		func(b *zapmetricreceiver.MetricBatch) { b.Families[0].Metrics[0].Labels["mountpoint"] = "relative" },
		func(b *zapmetricreceiver.MetricBatch) { b.Families[0].Metrics[0].Value = nil },
		func(b *zapmetricreceiver.MetricBatch) { b.Families[0].Metrics[0].Value = f64(math.NaN()) },
		func(b *zapmetricreceiver.MetricBatch) { b.Families[0].Metrics[0].Value = f64(math.Inf(1)) },
		func(b *zapmetricreceiver.MetricBatch) { b.Families[0].Metrics[0].Value = f64(-1) },
		func(b *zapmetricreceiver.MetricBatch) { b.Families[0].Metrics[0].Value = f64(1.01) },
	} {
		b := hostBatch()
		change(b)
		require.Error(t, ValidateHosts(b))
		require.Error(t, w.WriteMetricsMany(ctx, []*zapmetricreceiver.MetricBatch{hostBatch(), b}))
	}
	require.Empty(t, db.statements)
	b := hostBatch()
	b.Families[0].Name = telemetrymetrics.HostLoad
	b.Families[0].Metrics[0].Value = f64(5.5)
	require.NoError(t, ValidateHosts(b))
}
