// Copyright (C) 2026, Hanzo AI Inc. All rights reserved.
// SPDX-License-Identifier: BSD-3-Clause

package zapreceiver

import (
	"encoding/hex"
	"go.opentelemetry.io/otel/attribute"
	"hanzo.ai/o11y/pkg/internal/zapwire"
	"lux.network/zap"
	"math"
)

// MsgSpanBatchBinary is the v1 typed batch from lux.network/trace.
const MsgSpanBatchBinary uint16 = 0x81

type spanDecoder struct{ zapwire.Decoder }

func (d *spanDecoder) vector(o zap.Object, stride int) zap.List {
	l := o.ListStride(16, uint32(stride))
	if uint32(l.Len()) != o.Uint32(20) || l.Len() > d.Budget/stride || !d.Take(l.Len()*stride) {
		d.Err = zapwire.ErrFrame
		return zap.List{}
	}
	return l
}

func (d *spanDecoder) value(o zap.Object, depth int) attribute.Value {
	if depth > 16 || d.Err != nil {
		d.Err = zapwire.ErrFrame
		return attribute.Value{}
	}
	switch attribute.Type(o.Uint8(8)) {
	case attribute.EMPTY:
		return attribute.Value{}
	case attribute.BOOL:
		if o.Uint8(16) > 1 {
			d.Err = zapwire.ErrFrame
		}
		return attribute.BoolValue(o.Bool(16))
	case attribute.INT64:
		return attribute.Int64Value(o.Int64(16))
	case attribute.FLOAT64:
		return attribute.Float64Value(o.Float64(16))
	case attribute.STRING:
		return attribute.StringValue(d.Text(o, 16))
	case attribute.BYTESLICE:
		data := o.Bytes(16)
		if uint32(len(data)) != o.Uint32(20) || !d.Take(len(data)) {
			d.Err = zapwire.ErrFrame
			return attribute.Value{}
		}
		return attribute.ByteSliceValue(data)
	case attribute.BOOLSLICE:
		l := d.vector(o, 1)
		v := make([]bool, l.Len())
		for i := range v {
			b := l.Uint8(i)
			if b > 1 {
				d.Err = zapwire.ErrFrame
				return attribute.Value{}
			}
			v[i] = b == 1
		}
		return attribute.BoolSliceValue(v)
	case attribute.INT64SLICE:
		l := d.vector(o, 8)
		v := make([]int64, l.Len())
		for i := range v {
			v[i] = int64(l.Uint64(i))
		}
		return attribute.Int64SliceValue(v)
	case attribute.FLOAT64SLICE:
		l := d.vector(o, 8)
		v := make([]float64, l.Len())
		for i := range v {
			v[i] = math.Float64frombits(l.Uint64(i))
		}
		return attribute.Float64SliceValue(v)
	case attribute.STRINGSLICE:
		l := d.List(o, 16, 8)
		v := make([]string, l.Len())
		for i := range v {
			row := d.Row(l, i, 8)
			if d.Err != nil {
				return attribute.Value{}
			}
			v[i] = d.Text(row, 0)
		}
		return attribute.StringSliceValue(v)
	case attribute.SLICE:
		l := d.List(o, 16, 24)
		v := make([]attribute.Value, l.Len())
		for i := range v {
			row := d.Row(l, i, 24)
			if d.Err != nil {
				return attribute.Value{}
			}
			v[i] = d.value(row, depth+1)
		}
		return attribute.SliceValue(v...)
	default:
		d.Err = zapwire.ErrFrame
		return attribute.Value{}
	}
}

func (d *spanDecoder) attrs(o zap.Object, off int, resource map[string]string) map[string]any {
	l := d.List(o, off, 24)
	if l.Len() == 0 {
		return nil
	}
	out := make(map[string]any, l.Len())
	for i := range l.Len() {
		row := d.Row(l, i, 24)
		if d.Err != nil {
			return nil
		}
		k := d.Text(row, 0)
		v := d.value(row, 0)
		if d.Err != nil {
			return nil
		}
		out[k] = v.AsInterface()
		if resource != nil {
			resource[k] = v.Emit()
		}
	}
	return out
}

func decodeSpans(m *zap.Message) (SpanBatch, error) {
	root := m.Root()
	if root.IsNull() || root.Offset() > m.Size()-40 || root.Uint32(0) != 1 {
		return SpanBatch{}, zapwire.ErrFrame
	}
	d := spanDecoder{zapwire.Decoder{Budget: m.Size() - zap.HeaderSize - 40}}
	b := SpanBatch{AppName: d.Text(root, 8), Version: d.Text(root, 16), Resource: map[string]string{}}
	b.ResourceAttributes = d.attrs(root, 24, b.Resource)
	spans := d.List(root, 32, 96)
	b.Spans = make([]Span, spans.Len())
	for i := range b.Spans {
		row := d.Row(spans, i, 96)
		if d.Err != nil {
			return SpanBatch{}, d.Err
		}
		s := &b.Spans[i]
		s.TraceID = hex.EncodeToString(row.BytesFixedSlice(0, 16))
		s.SpanID = hex.EncodeToString(row.BytesFixedSlice(16, 8))
		if row.Uint64(24) != 0 {
			s.ParentSpanID = hex.EncodeToString(row.BytesFixedSlice(24, 8))
		}
		s.StartUnixNs = row.Int64(32)
		s.EndUnixNs = row.Int64(40)
		s.Name = d.Text(row, 48)
		s.Kind = d.Text(row, 56)
		s.Attributes = d.attrs(row, 64, nil)
		s.StatusCode = d.Text(row, 80)
		s.StatusMsg = d.Text(row, 88)
		events := d.List(row, 72, 24)
		if events.Len() != 0 {
			s.Events = make([]SpanEvent, events.Len())
		}
		for j := range s.Events {
			e := d.Row(events, j, 24)
			if d.Err != nil {
				return SpanBatch{}, d.Err
			}
			s.Events[j] = SpanEvent{Name: d.Text(e, 0), TimeUnixNs: e.Int64(8), Attributes: d.attrs(e, 16, nil)}
		}
	}
	if d.Err != nil {
		return SpanBatch{}, d.Err
	}
	return b, nil
}
