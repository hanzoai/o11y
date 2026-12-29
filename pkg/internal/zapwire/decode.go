// Copyright (C) 2026, Hanzo AI Inc. All rights reserved.
// SPDX-License-Identifier: BSD-3-Clause

// Package zapwire bounds allocations and detaches retained data from ZAP frames.
package zapwire

import (
	"errors"
	"lux.network/zap"
	"strings"
)

var ErrFrame = errors.New("invalid typed ZAP frame")

// Charge every logical object, pointer and string against the frame length.
// This keeps decoded allocations proportional to the wire size. Clone every
// retained string because handlers may outlive the pooled ZAP message.
type Decoder struct {
	Budget int
	Err    error
}

func (d *Decoder) Take(n int) bool {
	if n < 0 || d.Budget < n || d.Err != nil {
		d.Err = ErrFrame
		return false
	}
	d.Budget -= n
	return true
}

func (d *Decoder) Text(o zap.Object, off int) string {
	s := o.Text(off)
	if uint32(len(s)) != o.Uint32(off+4) || !d.Take(len(s)) {
		d.Err = ErrFrame
		return ""
	}
	return strings.Clone(s)
}

func (d *Decoder) List(o zap.Object, off, width int) zap.List {
	l := o.ListStride(off, 4)
	if uint32(l.Len()) != o.Uint32(off+4) || l.Len() > d.Budget/(4+width) || !d.Take(l.Len()*(4+width)) {
		d.Err = ErrFrame
		return zap.List{}
	}
	return l
}

func (d *Decoder) Row(l zap.List, i, width int) zap.Object {
	o := l.ObjectPtr(i)
	if o.IsNull() || o.Offset() > o.Message().Size()-width {
		d.Err = ErrFrame
		return zap.Object{}
	}
	return o
}

func (d *Decoder) Pairs(o zap.Object, off int) map[string]string {
	l := d.List(o, off, 16)
	if l.Len() == 0 {
		return nil
	}
	m := make(map[string]string, l.Len())
	for i := range l.Len() {
		p := d.Row(l, i, 16)
		if d.Err != nil {
			return nil
		}
		k, v := d.Text(p, 0), d.Text(p, 8)
		m[k] = v
	}
	return m
}
