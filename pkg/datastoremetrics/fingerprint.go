// Copyright (C) 2025-2026, Hanzo AI Inc. All rights reserved.
// SPDX-License-Identifier: BSD-3-Clause

package datastoremetrics

import (
	"cmp"
	"slices"
)

// Metric-series fingerprinting — the native port of the labels-hash the
// datastore metrics schema uses to join a sample (event.metric) to its series
// metadata (event.series). It is a plain FNV-1a walk over the sorted
// (key, value) attribute pairs with a 0xFF separator, seeded by a parent
// offset so the hierarchy resource → scope → point composes: the scope hash
// seeds the point hash, which is finally salted with the metric __name__.
//
// This is the minimal, dependency-free equivalent of the histogram-fork's
// fingerprint package (which lives behind an internal/ import wall and pulls
// OTLP pdata). Reproducing the exact constants here keeps the native writer on
// upstream ch-go with NO fork dependency while still producing byte-identical
// join keys, so the existing query plane reads what this writer writes.
const (
	// initialOffset is the FNV-1a 64-bit offset basis — the seed for the
	// top-level (resource) fingerprint.
	initialOffset uint64 = 14695981039346656037
	prime64       uint64 = 1099511628211
	// separatorByte delimits key from value and pair from pair, so
	// {a=bc} and {ab=c} hash differently.
	separatorByte byte = 255
)

type kvPair struct {
	k string
	v string
}

type rankedKV struct {
	k    string
	v    string
	rank uint8
}

func hashAdd(h uint64, s string) uint64 {
	for i := 0; i < len(s); i++ {
		h ^= uint64(s[i])
		h *= prime64
	}
	return h
}

func hashAddByte(h uint64, b byte) uint64 {
	h ^= uint64(b)
	h *= prime64
	return h
}

func sortKVPairs(pairs []kvPair) {
	n := len(pairs)
	if n <= 1 {
		return
	}
	if n <= 20 {
		for i := 1; i < n; i++ {
			cur := pairs[i]
			j := i - 1
			for j >= 0 && pairs[j].k > cur.k {
				pairs[j+1] = pairs[j]
				j--
			}
			pairs[j+1] = cur
		}
		return
	}
	slices.SortFunc(pairs, func(a, b kvPair) int {
		return cmp.Compare(a.k, b.k)
	})
}

func sortRankedKV(pairs []rankedKV) {
	n := len(pairs)
	if n <= 1 {
		return
	}
	if n <= 24 {
		for i := 1; i < n; i++ {
			cur := pairs[i]
			j := i - 1
			for j >= 0 && (pairs[j].k > cur.k || (pairs[j].k == cur.k && pairs[j].rank > cur.rank)) {
				pairs[j+1] = pairs[j]
				j--
			}
			pairs[j+1] = cur
		}
		return
	}
	slices.SortFunc(pairs, func(a, b rankedKV) int {
		if c := cmp.Compare(a.k, b.k); c != 0 {
			return c
		}
		return cmp.Compare(a.rank, b.rank)
	})
}

func collectSortedPairs(dst []kvPair, attrs map[string]string) []kvPair {
	dst = dst[:0]
	for k, v := range attrs {
		dst = append(dst, kvPair{k: k, v: v})
	}
	sortKVPairs(dst)
	return dst
}

func fingerprintPairs(offset uint64, sorted []kvPair) uint64 {
	h := offset
	for i := range sorted {
		h = hashAdd(h, sorted[i].k)
		h = hashAddByte(h, separatorByte)
		h = hashAdd(h, sorted[i].v)
		h = hashAddByte(h, separatorByte)
	}
	return h
}

// fingerprint folds attrs into a hash seeded by offset. attrs is walked in
// sorted key order so the result is independent of map iteration order.
func fingerprint(offset uint64, attrs map[string]string) uint64 {
	n := len(attrs)
	if n == 0 {
		return offset
	}
	var stack [16]kvPair
	var pairs []kvPair
	if n <= len(stack) {
		pairs = stack[:0]
	} else {
		pairs = make([]kvPair, 0, n)
	}
	pairs = collectSortedPairs(pairs, attrs)
	return fingerprintPairs(offset, pairs)
}

// insertOrReplacePair inserts (k, v) into sorted dst (overwriting if k exists).
func insertOrReplacePair(dst []kvPair, k, v string) []kvPair {
	idx, found := slices.BinarySearchFunc(dst, k, func(p kvPair, target string) int {
		return cmp.Compare(p.k, target)
	})
	if found {
		dst[idx].v = v
		return dst
	}
	dst = append(dst, kvPair{})
	copy(dst[idx+1:], dst[idx:])
	dst[idx] = kvPair{k: k, v: v}
	return dst
}

// buildPointPairs merges sorted base with 1 or 2 extra key-value pairs into dst.
// Extra pairs override base on key clash, matching mergeAttrs(base, extras).
func buildPointPairs(dst, base []kvPair, k1, v1, k2, v2 string) []kvPair {
	dst = append(dst[:0], base...)
	if k1 != "" {
		dst = insertOrReplacePair(dst, k1, v1)
	}
	if k2 != "" {
		dst = insertOrReplacePair(dst, k2, v2)
	}
	return dst
}

// mergeSortedPairs merges sorted slices a and b into dst; on equal keys, b wins.
func mergeSortedPairs(dst, a, b []kvPair) []kvPair {
	dst = dst[:0]
	i, j := 0, 0
	for i < len(a) && j < len(b) {
		if a[i].k < b[j].k {
			dst = append(dst, a[i])
			i++
		} else if a[i].k > b[j].k {
			dst = append(dst, b[j])
			j++
		} else {
			dst = append(dst, b[j])
			i++
			j++
		}
	}
	if i < len(a) {
		dst = append(dst, a[i:]...)
	}
	if j < len(b) {
		dst = append(dst, b[j:]...)
	}
	return dst
}

// hashWithName salts a series fingerprint with the metric name, matching the
// schema's __name__ dimension. This is the value stored in the `fingerprint`
// column of both event.metric and event.series.
func hashWithName(h uint64, name string) uint64 {
	sum := hashAdd(h, "__name__")
	sum = hashAddByte(sum, separatorByte)
	sum = hashAdd(sum, name)
	return sum
}

// mergeAttrs overlays maps left-to-right (later wins) into a fresh map. Used
// to compose point + scope + resource attributes for the `labels` JSON with
// the same precedence the schema expects (resource overrides point on clash).
func mergeAttrs(maps ...map[string]string) map[string]string {
	total := 0
	for _, m := range maps {
		total += len(m)
	}
	out := make(map[string]string, total)
	for _, m := range maps {
		for k, v := range m {
			out[k] = v
		}
	}
	return out
}

func appendEscapedLabelValue(b []byte, s string) []byte {
	start := 0
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c == '\\' || c == '"' || c == '\n' || c == '\r' || c == '\t' {
			if start < i {
				b = append(b, s[start:i]...)
			}
			switch c {
			case '\\', '"':
				b = append(b, '\\', c)
			case '\n':
				b = append(b, '\\', 'n')
			case '\r':
				b = append(b, '\\', 'r')
			case '\t':
				b = append(b, '\\', 't')
			}
			start = i + 1
		}
	}
	if start < len(s) {
		b = append(b, s[start:]...)
	}
	return b
}

func marshalSortedPairs(buf []byte, sorted []kvPair) (string, []byte) {
	if len(sorted) == 0 {
		return "{}", buf
	}
	size := 2
	for i := range sorted {
		size += len(sorted[i].k) + len(sorted[i].v) + 6
	}
	if cap(buf) < size {
		buf = make([]byte, 0, size)
	} else {
		buf = buf[:0]
	}
	buf = append(buf, '{')
	for i := range sorted {
		buf = append(buf, '"')
		buf = append(buf, sorted[i].k...)
		buf = append(buf, '"', ':', '"')
		buf = appendEscapedLabelValue(buf, sorted[i].v)
		buf = append(buf, '"', ',')
	}
	buf[len(buf)-1] = '}' // replace trailing comma
	return string(buf), buf
}

// marshalLabels renders attrs as the compact, key-sorted JSON object the
// datastore's JSON functions consume for the `labels` column. It is the native
// port of the schema's label marshaller: sorted keys, minimal escaping, no
// reflection. __name__ is expected to already be present in attrs.
func marshalLabels(attrs map[string]string) string {
	n := len(attrs)
	if n == 0 {
		return "{}"
	}
	var stack [24]kvPair
	var pairs []kvPair
	if n <= len(stack) {
		pairs = stack[:0]
	} else {
		pairs = make([]kvPair, 0, n)
	}
	pairs = collectSortedPairs(pairs, attrs)
	var bstack [256]byte
	s, _ := marshalSortedPairs(bstack[:0], pairs)
	return s
}

// labelsJSON builds the `labels` column value for a series: the merged
// point/scope/resource attributes plus __name__, key-sorted and JSON-encoded.
func labelsJSON(name string, point, scope, resource map[string]string) string {
	total := len(point) + len(scope) + len(resource) + 1
	var rstack [24]rankedKV
	var items []rankedKV
	if total <= len(rstack) {
		items = rstack[:0]
	} else {
		items = make([]rankedKV, 0, total)
	}
	for k, v := range point {
		items = append(items, rankedKV{k: k, v: v, rank: 0})
	}
	for k, v := range scope {
		items = append(items, rankedKV{k: k, v: v, rank: 1})
	}
	for k, v := range resource {
		items = append(items, rankedKV{k: k, v: v, rank: 2})
	}
	items = append(items, rankedKV{k: "__name__", v: name, rank: 3})
	sortRankedKV(items)

	// Collapse duplicate keys, keeping highest rank (matches left-to-right overlay).
	var pstack [24]kvPair
	var pairs []kvPair
	if len(items) <= len(pstack) {
		pairs = pstack[:0]
	} else {
		pairs = make([]kvPair, 0, len(items))
	}
	for i := 0; i < len(items); i++ {
		if i+1 < len(items) && items[i].k == items[i+1].k {
			continue
		}
		pairs = append(pairs, kvPair{k: items[i].k, v: items[i].v})
	}
	var bstack [256]byte
	s, _ := marshalSortedPairs(bstack[:0], pairs)
	return s
}
