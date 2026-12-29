// Copyright (C) 2026, Hanzo AI Inc. All rights reserved.
// SPDX-License-Identifier: BSD-3-Clause

package zapmetricreceiver

import (
	"crypto/tls"
	"errors"
	"strings"

	"hanzo.ai/o11y/pkg/zappqtls"
	"lux.network/zap"
)

// MsgMetricBatchBinary matches lux.network/metric.MsgMetricBatchBinary.
const MsgMetricBatchBinary uint16 = 0x82

func strictServerTLS(in *tls.Config) (*tls.Config, error) {
	if in == nil || in.ClientCAs == nil || len(in.Certificates) == 0 || in.GetConfigForClient != nil || in.GetCertificate != nil {
		return nil, errors.New("zapmetricreceiver: Pure-PQ requires trust roots and explicit server identity")
	}
	c := in.Clone()
	for _, cert := range c.Certificates {
		if len(cert.Certificate) == 0 || cert.PrivateKey == nil {
			return nil, errors.New("zapmetricreceiver: missing server identity")
		}
		cert.Leaf = nil
		if err := zappqtls.ValidateMLDSACertificate(cert); err != nil {
			return nil, err
		}
	}
	c.MinVersion = tls.VersionTLS13
	c.MaxVersion = tls.VersionTLS13
	c.ClientAuth = tls.RequireAndVerifyClientCert
	c.CurvePreferences = []tls.CurveID{tls.MLKEM1024}
	c.SessionTicketsDisabled = true
	prior := c.VerifyConnection
	c.VerifyConnection = func(s tls.ConnectionState) error {
		if err := zappqtls.VerifyPQConnection(s); err != nil {
			return err
		}
		if prior != nil {
			return prior(s)
		}
		return nil
	}
	return c, nil
}

var errBatch = errors.New("invalid typed ZAP metric batch")

// Charge every logical object, pointer and string against the frame length.
// This keeps decoded allocations proportional to the wire size. Clone every
// retained string because handlers may outlive the pooled ZAP message.
type decoder struct {
	budget int
	err    error
}

func (d *decoder) take(n int) bool {
	if n < 0 || d.budget < n || d.err != nil {
		d.err = errBatch
		return false
	}
	d.budget -= n
	return true
}

func (d *decoder) text(o zap.Object, off int) string {
	s := o.Text(off)
	if uint32(len(s)) != o.Uint32(off+4) || !d.take(len(s)) {
		d.err = errBatch
		return ""
	}
	return strings.Clone(s)
}

func (d *decoder) list(o zap.Object, off, width int) zap.List {
	l := o.ListStride(off, 4)
	if uint32(l.Len()) != o.Uint32(off+4) || l.Len() > d.budget/(4+width) || !d.take(l.Len()*(4+width)) {
		d.err = errBatch
		return zap.List{}
	}
	return l
}

func (d *decoder) row(l zap.List, i, width int) zap.Object {
	o := l.ObjectPtr(i)
	if o.IsNull() || o.Offset() > o.Message().Size()-width {
		d.err = errBatch
		return zap.Object{}
	}
	return o
}

func (d *decoder) pairs(o zap.Object, off int) map[string]string {
	l := d.list(o, off, 16)
	if l.Len() == 0 {
		return nil
	}
	m := make(map[string]string, l.Len())
	for i := range l.Len() {
		p := d.row(l, i, 16)
		if d.err != nil {
			return nil
		}
		k, v := d.text(p, 0), d.text(p, 8)
		m[k] = v
	}
	return m
}

func decodeBinary(msg *zap.Message) (MetricBatch, error) {
	root := msg.Root()
	if root.IsNull() || root.Offset() > msg.Size()-48 || root.Uint32(0) != 1 {
		return MetricBatch{}, errBatch
	}
	d := decoder{budget: msg.Size() - zap.HeaderSize - 48}
	out := MetricBatch{TimestampNs: root.Int64(8), AppName: d.text(root, 16), Version: d.text(root, 24), Resource: d.pairs(root, 32)}
	families := d.list(root, 40, 32)
	out.Families = make([]MetricFamily, families.Len())
	for i := range out.Families {
		f := d.row(families, i, 32)
		if d.err != nil {
			return MetricBatch{}, d.err
		}
		family := &out.Families[i]
		family.Name = d.text(f, 0)
		family.Help = d.text(f, 8)
		family.Type = d.text(f, 16)
		switch family.Type {
		case "gauge", "counter", "summary", "histogram", "untyped":
		default:
			return MetricBatch{}, errBatch
		}
		samples := d.list(f, 24, 40)
		family.Metrics = make([]Metric, samples.Len())
		for j := range family.Metrics {
			s := d.row(samples, j, 40)
			if d.err != nil {
				return MetricBatch{}, d.err
			}
			m := &family.Metrics[j]
			m.Labels = d.pairs(s, 0)
			points := d.list(s, 32, 16)
			switch family.Type {
			case "counter", "gauge", "untyped":
				if points.Len() != 0 {
					return MetricBatch{}, errBatch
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
					p := d.row(points, k, 16)
					if d.err != nil {
						return MetricBatch{}, d.err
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
	if d.err != nil {
		return MetricBatch{}, d.err
	}
	return out, nil
}
