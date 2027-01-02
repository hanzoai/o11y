// Copyright (C) 2026, Hanzo AI Inc. All rights reserved.
// SPDX-License-Identifier: BSD-3-Clause

package batch

import (
	"context"
	"errors"
	"slices"
	"sync"
	"testing"
	"time"
)

// sink records every insert attempt and fails the first `fail` of them.
type sink struct {
	mu    sync.Mutex
	calls [][]int
	fail  int
}

func (s *sink) write(_ context.Context, rows []int) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.calls = append(s.calls, slices.Clone(rows))
	if s.fail > 0 {
		s.fail--
		return errors.New("refused")
	}
	return nil
}

func (s *sink) attempts() [][]int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.calls)
}

func within(t *testing.T, d time.Duration) context.Context {
	ctx, cancel := context.WithTimeout(context.Background(), d)
	t.Cleanup(cancel)
	return ctx
}

func add(t *testing.T, b *Buffer[int], rows ...int) *Flush {
	t.Helper()
	f, err := b.Add(within(t, 5*time.Second), rows...)
	if err != nil {
		t.Fatalf("add: %v", err)
	}
	return f
}

func TestManyRowsOneInsertByTime(t *testing.T) {
	s := &sink{}
	b := New(s.write, 200*time.Millisecond, 1000)
	defer b.Close(within(t, time.Second))

	var last *Flush
	for i := range 100 {
		last = add(t, b, i)
	}
	if err := last.Wait(within(t, 5*time.Second)); err != nil {
		t.Fatalf("wait: %v", err)
	}
	if got := s.attempts(); len(got) != 1 || len(got[0]) != 100 {
		t.Fatalf("got %d inserts, want one of 100 rows", len(got))
	}
}

func TestInsertBySize(t *testing.T) {
	s := &sink{}
	b := New(s.write, time.Hour, 10)
	defer b.Close(within(t, time.Second))

	var f *Flush
	for i := range 10 {
		f = add(t, b, i)
	}
	if err := f.Wait(within(t, 5*time.Second)); err != nil {
		t.Fatalf("wait: %v", err)
	}
	if got := s.attempts(); len(got) != 1 || len(got[0]) != 10 {
		t.Fatalf("got %v, want one insert of 10 rows", got)
	}
}

func TestFailedInsertIsRepeatedBeforeItIsConfirmed(t *testing.T) {
	s := &sink{fail: 2}
	b := New(s.write, time.Hour, 3)
	defer b.Close(within(t, time.Second))

	f := add(t, b, 1, 2, 3)
	// The first pause is retryMin, so nothing can be confirmed this early.
	if err := f.Wait(within(t, retryMin/2)); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("confirmed while the datastore refused: %v", err)
	}
	if err := f.Wait(within(t, 5*time.Second)); err != nil {
		t.Fatalf("wait: %v", err)
	}
	got := s.attempts()
	if len(got) != 3 {
		t.Fatalf("got %d attempts, want 3", len(got))
	}
	for _, rows := range got {
		if !slices.Equal(rows, []int{1, 2, 3}) {
			t.Fatalf("a repeat changed the rows: %v", got)
		}
	}
}

func TestCloseDrains(t *testing.T) {
	s := &sink{}
	b := New(s.write, time.Hour, 1000)
	f := add(t, b, 1, 2)
	if err := b.Close(within(t, 5*time.Second)); err != nil {
		t.Fatalf("close: %v", err)
	}
	if err := f.Wait(within(t, time.Second)); err != nil {
		t.Fatalf("wait: %v", err)
	}
	if got := s.attempts(); len(got) != 1 || len(got[0]) != 2 {
		t.Fatalf("got %v, want one insert of 2 rows", got)
	}
	if _, err := b.Add(context.Background(), 3); !errors.Is(err, ErrClosed) {
		t.Fatalf("add after close: %v", err)
	}
}

func TestCloseReportsWhatItCouldNotWrite(t *testing.T) {
	s := &sink{fail: 1 << 30}
	b := New(s.write, time.Hour, 1000)
	f := add(t, b, 1, 2)
	if err := b.Close(within(t, 300*time.Millisecond)); err == nil {
		t.Fatal("close reported success for rows that were never written")
	}
	if err := f.Wait(within(t, time.Second)); err == nil {
		t.Fatal("rows that were never written were confirmed")
	}
}

func TestFullBufferPushesBack(t *testing.T) {
	started := make(chan struct{}, 8)
	gate := make(chan struct{})
	b := New(func(ctx context.Context, _ []int) error {
		started <- struct{}{}
		select {
		case <-gate:
			return nil
		case <-ctx.Done():
			return ctx.Err()
		}
	}, time.Hour, 2)

	add(t, b, 1, 2) // taken by the insert
	<-started
	add(t, b, 3, 4) // waiting

	if _, err := b.Add(within(t, 100*time.Millisecond), 5); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("a full buffer took more: %v", err)
	}
	blocked := make(chan error, 1)
	go func() {
		_, err := b.Add(context.Background(), 5)
		blocked <- err
	}()
	close(gate)
	select {
	case err := <-blocked:
		if err != nil {
			t.Fatalf("add after room: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("add stayed blocked after the insert finished")
	}
	if err := b.Close(within(t, 5*time.Second)); err != nil {
		t.Fatalf("close: %v", err)
	}
}
