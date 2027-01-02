package datastoremetrics

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"strings"

	"github.com/hanzo-ds/go/lib/driver"
	"hanzo.ai/o11y/pkg/telemetrymetrics"
	"hanzo.ai/o11y/pkg/types/authtypes"
	"hanzo.ai/o11y/pkg/zapmetricreceiver"
)

// SplitHosts separates one sender's families before buffering or durable
// delivery. The two results borrow read-only maps and samples from batch.
func SplitHosts(batch *zapmetricreceiver.MetricBatch) (hosts, other *zapmetricreceiver.MetricBatch) {
	if batch == nil || len(batch.Families) == 0 {
		return nil, nil
	}
	n := 0
	for _, family := range batch.Families {
		if telemetrymetrics.IsHostMetric(family.Name) {
			n++
		}
	}
	if n == 0 {
		return nil, batch
	}
	if n == len(batch.Families) {
		return batch, nil
	}
	a, b := *batch, *batch
	a.Families = make([]zapmetricreceiver.MetricFamily, 0, n)
	b.Families = make([]zapmetricreceiver.MetricFamily, 0, len(batch.Families)-n)
	for _, family := range batch.Families {
		if telemetrymetrics.IsHostMetric(family.Name) {
			a.Families = append(a.Families, family)
		} else {
			b.Families = append(b.Families, family)
		}
	}
	return &a, &b
}

// ValidateHosts rejects malformed batches before durable delivery and again
// before storage. Ownership always comes from the authenticated caller.
func ValidateHosts(batch *zapmetricreceiver.MetricBatch) error {
	if batch == nil || len(batch.Families) == 0 || batch.TimestampNs/1e6 <= 0 || strings.TrimSpace(batch.Resource["host.name"]) == "" {
		return fmt.Errorf("datastoremetrics: host.name, timestamp and measurements required")
	}
	for _, family := range batch.Families {
		if !telemetrymetrics.IsHostMetric(family.Name) || family.Type != "gauge" || len(family.Metrics) == 0 {
			return fmt.Errorf("datastoremetrics: expected host gauges")
		}
		for _, m := range family.Metrics {
			if m.Value == nil || math.IsNaN(*m.Value) || math.IsInf(*m.Value, 0) || *m.Value < 0 || (family.Name != telemetrymetrics.HostLoad && *m.Value > 1) {
				return fmt.Errorf("datastoremetrics: invalid host gauge %s", family.Name)
			}
			if family.Name == telemetrymetrics.HostDisk && !strings.HasPrefix(m.Labels["mountpoint"], "/") {
				return fmt.Errorf("datastoremetrics: filesystem gauge requires a mountpoint")
			}
		}
	}
	return nil
}

// A host write is one insert for a single authenticated owner. Never take
// ownership from a label, split identity across flushes, or round the time.
func (w *Writer) writeHosts(ctx context.Context, batches []*zapmetricreceiver.MetricBatch) error {
	org, err := authtypes.TenantFromContext(ctx)
	if err != nil {
		return err
	}
	for _, batch := range batches {
		if batch != nil && len(batch.Families) != 0 {
			if err := ValidateHosts(batch); err != nil {
				return err
			}
		}
	}
	if w.conn == nil {
		return fmt.Errorf("datastoremetrics: no host store")
	}
	stmt, err := w.conn.PrepareBatch(ctx, fmt.Sprintf(
		"INSERT INTO %s.%s (org, unix_milli, metric_name, labels, value) VALUES (?, ?, ?, ?, ?)",
		w.db, telemetrymetrics.HostTableName), driver.WithReleaseConnection())
	if err != nil {
		return err
	}
	defer stmt.Close()
	for _, batch := range batches {
		if batch == nil || len(batch.Families) == 0 {
			continue
		}
		stamp := batch.TimestampNs / 1e6
		resource := normalizedResource(batch)
		for _, family := range batch.Families {
			for _, m := range family.Metrics {
				attrs := mergeAttrs(m.Labels, resource)
				if family.Name == telemetrymetrics.HostDisk {
					attrs["mountpoint"] = m.Labels["mountpoint"]
				}
				delete(attrs, "org")
				delete(attrs, "org_id")
				delete(attrs, "hanzo.org")
				labels, err := json.Marshal(attrs)
				if err != nil {
					return err
				}
				if err := stmt.Append(org, stamp, family.Name, string(labels), *m.Value); err != nil {
					return err
				}
			}
		}
	}
	return stmt.Send()
}
