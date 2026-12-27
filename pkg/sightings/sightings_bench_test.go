// Copyright (C) 2025-2026, Hanzo AI Inc. All rights reserved.
// SPDX-License-Identifier: BSD-3-Clause

package sightings

import (
	"fmt"
	"testing"
)

func BenchmarkWrite_SteadyStateRepeat(b *testing.B) {
	s := New[row](0)
	rows := make([]row, 64)
	for i := range rows {
		rows[i] = row{bucket: 1_700_000_000, name: fmt.Sprintf("attr_%d", i)}
	}
	noop := func([]row) error { return nil }
	_ = Write(s, rows, id, noop)

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if err := Write(s, rows, id, noop); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkWrite_SteadyStateRepeatParallel(b *testing.B) {
	s := New[row](0)
	rows := make([]row, 64)
	for i := range rows {
		rows[i] = row{bucket: 1_700_000_000, name: fmt.Sprintf("attr_%d", i)}
	}
	noop := func([]row) error { return nil }
	_ = Write(s, rows, id, noop)

	b.ReportAllocs()
	b.ResetTimer()
	b.RunParallel(func(pb *testing.PB) {
		for pb.Next() {
			if err := Write(s, rows, id, noop); err != nil {
				b.Fatal(err)
			}
		}
	})
}
