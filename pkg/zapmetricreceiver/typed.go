// Copyright (C) 2026, Hanzo AI Inc. All rights reserved.
// SPDX-License-Identifier: BSD-3-Clause

package zapmetricreceiver

import (
	"hanzo.ai/o11y/pkg/internal/zapwire"
	"lux.network/zap"
)

// MsgMetricBatchBinary matches lux.network/metric.MsgMetricBatchBinary.
const MsgMetricBatchBinary uint16 = 0x82

func decodeBinary(msg *zap.Message) (MetricBatch, error) {
	root := msg.Root()
	if root.IsNull() || root.Offset() > msg.Size()-48 || root.Uint32(0) != 1 {
		return MetricBatch{}, zapwire.ErrFrame
	}
	d := zapwire.Decoder{Budget: msg.Size() - zap.HeaderSize - 48}
	out := MetricBatch{TimestampNs: root.Int64(8), AppName: d.Text(root, 16), Version: d.Text(root, 24), Resource: d.Pairs(root, 32)}
	families := d.List(root, 40, 32)
	out.Families = make([]MetricFamily, families.Len())
	for i := range out.Families {
		f := d.Row(families, i, 32)
		if d.Err != nil {
			return MetricBatch{}, d.Err
		}
		family := &out.Families[i]
		family.Name = d.Text(f, 0)
		family.Help = d.Text(f, 8)
		family.Type = d.Text(f, 16)
		switch family.Type {
		case "gauge", "counter", "summary", "histogram", "untyped":
		default:
			return MetricBatch{}, zapwire.ErrFrame
		}
		samples := d.List(f, 24, 40)
		family.Metrics = make([]Metric, samples.Len())
		for j := range family.Metrics {
			s := d.Row(samples, j, 40)
			if d.Err != nil {
				return MetricBatch{}, d.Err
			}
			m := &family.Metrics[j]
			m.Labels = d.Pairs(s, 0)
			points := d.List(s, 32, 16)
			switch family.Type {
			case "counter", "gauge", "untyped":
				if points.Len() != 0 {
					return MetricBatch{}, zapwire.ErrFrame
				}
				v := s.Float64(8)
				m.Value = &v
			case "histogram", "summary":
				count, sum := s.Uint64(16), s.Float64(24)
				m.SampleCount = &count
				m.SampleSum = &sum
				if points.Len() == 0 {
					continue
				}
				if family.Type == "histogram" {
					m.Buckets = make([]Bucket, points.Len())
				} else {
					m.Quantiles = make([]Quantile, points.Len())
				}
				for k := range points.Len() {
					p := d.Row(points, k, 16)
					if d.Err != nil {
						return MetricBatch{}, d.Err
					}
					if family.Type == "histogram" {
						m.Buckets[k] = Bucket{UpperBound: p.Float64(0), CumulativeCount: p.Uint64(8)}
					} else {
						m.Quantiles[k] = Quantile{Quantile: p.Float64(0), Value: p.Float64(8)}
					}
				}
			}
		}
	}
	if d.Err != nil {
		return MetricBatch{}, d.Err
	}
	return out, nil
}
