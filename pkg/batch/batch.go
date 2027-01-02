// Copyright (C) 2026, Hanzo AI Inc. All rights reserved.
// SPDX-License-Identifier: BSD-3-Clause

// Package batch collects rows from many callers into one datastore insert.
//
// An insert costs the same on the server whether it carries one row or
// thousands, so a sender adds its rows to a Buffer and the Buffer inserts all
// of them together when the oldest has waited long enough or enough are held.
//
// A failed insert is repeated with the same rows and the same deduplication
// token, so the datastore drops a repeat of one that had in fact landed. Rows
// are held in memory until then: a process that is killed loses them, one that
// calls Close writes them first.
package batch

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"time"

	datastore "github.com/hanzo-ds/go"
)

const (
	// insertTimeout bounds one attempt, so a stalled datastore is retried
	// rather than waited on.
	insertTimeout = 15 * time.Second
	// The pause between attempts doubles from retryMin up to retryMax.
	retryMin = 100 * time.Millisecond
	retryMax = 10 * time.Second
)

// ErrClosed is returned by Add after Close.
var ErrClosed = errors.New("batch: closed")

// Flush is one insert. The rows of one Add always go in the same one.
type Flush struct {
	done chan struct{}
	err  error
}

// Wait returns nil once the datastore has confirmed the insert. Whoever must
// acknowledge a sender does it only after that. A nil Flush holds nothing.
func (f *Flush) Wait(ctx context.Context) error {
	if f == nil {
		return nil
	}
	select {
	case <-f.done:
		return f.err
	case <-ctx.Done():
		return ctx.Err()
	}
}

// Buffer collects items for one writer. It is safe for concurrent use.
//
// It holds at most max items waiting and max being inserted; Add blocks beyond
// that.
type Buffer[T any] struct {
	write func(context.Context, []T) error
	every time.Duration
	max   int

	// ctx ends when Close runs out of time.
	ctx    context.Context
	cancel context.CancelFunc
	wake   chan struct{}
	done   chan struct{}

	mu     sync.Mutex
	items  []T
	next   *Flush
	since  time.Time     // when the oldest held item arrived
	due    bool          // insert now, without waiting out every
	room   chan struct{} // closed when Add should look again
	closed bool
	lost   int
	cause  error
}

// New returns a Buffer that calls write once for all the items it holds, when
// the oldest is every old or max are held, whichever is first. write makes one
// insert per table and must use the context it is given, which carries the
// insert's settings.
func New[T any](write func(context.Context, []T) error, every time.Duration, max int) *Buffer[T] {
	ctx, cancel := context.WithCancel(context.Background())
	b := &Buffer[T]{
		write: write, every: every, max: max,
		ctx: ctx, cancel: cancel,
		wake: make(chan struct{}, 1),
		done: make(chan struct{}),
		next: &Flush{done: make(chan struct{})},
		room: make(chan struct{}),
	}
	go b.run()
	return b
}

// Add holds items for the next insert. When the buffer is full it blocks until
// there is room or ctx ends, and then holds none of them. More than max items
// are taken in one piece by an empty buffer.
func (b *Buffer[T]) Add(ctx context.Context, items ...T) (*Flush, error) {
	if len(items) == 0 {
		return nil, nil
	}
	for {
		b.mu.Lock()
		if b.closed {
			b.mu.Unlock()
			return nil, ErrClosed
		}
		if len(b.items) == 0 || len(b.items)+len(items) <= b.max {
			first := len(b.items) == 0
			if first {
				b.since = time.Now()
			}
			b.items = append(b.items, items...)
			b.due = b.due || len(b.items) >= b.max
			f, wake := b.next, first || b.due
			b.mu.Unlock()
			if wake {
				b.signal()
			}
			return f, nil
		}
		b.due = true
		room := b.room
		b.mu.Unlock()
		b.signal()
		select {
		case <-room:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
}

// Close inserts what is held and stops the buffer. If ctx ends first it gives
// up and reports how many items were not written. Call it before closing the
// connection write uses.
func (b *Buffer[T]) Close(ctx context.Context) error {
	b.mu.Lock()
	if !b.closed {
		b.closed = true
		b.release()
	}
	b.mu.Unlock()
	b.signal()

	select {
	case <-b.done:
	case <-ctx.Done():
		b.cancel()
		<-b.done
	}
	b.cancel()

	b.mu.Lock()
	defer b.mu.Unlock()
	if b.lost > 0 {
		return fmt.Errorf("batch: %d items not written: %w", b.lost, b.cause)
	}
	return nil
}

func (b *Buffer[T]) signal() {
	select {
	case b.wake <- struct{}{}:
	default:
	}
}

// release wakes every blocked Add. The caller holds mu.
func (b *Buffer[T]) release() {
	close(b.room)
	b.room = make(chan struct{})
}

// run sleeps until there is something to insert. An empty buffer has no timer.
func (b *Buffer[T]) run() {
	defer close(b.done)
	for {
		b.mu.Lock()
		held, due, closed, wait := len(b.items), b.due, b.closed, time.Until(b.since.Add(b.every))
		b.mu.Unlock()
		switch {
		case held == 0 && closed:
			return
		case held == 0:
			<-b.wake
		case due || closed || wait <= 0:
			b.insert()
		default:
			select {
			case <-b.wake:
			case <-time.After(wait):
			}
		}
	}
}

// insert takes what is held and writes it until the datastore accepts it or
// Close gives up.
func (b *Buffer[T]) insert() {
	b.mu.Lock()
	items, f := b.items, b.next
	b.items, b.next, b.due = nil, &Flush{done: make(chan struct{})}, false
	b.release()
	b.mu.Unlock()
	defer close(f.done)

	// One token for every attempt. The server's own async insert is off: the
	// rows are already collected, and its queue would not honor the token.
	ctx := datastore.Context(b.ctx, datastore.WithSettings(datastore.Settings{
		"async_insert":               0,
		"insert_deduplication_token": rand.Text(),
		"deduplicate_blocks_in_dependent_materialized_views": 1,
	}))
	var err error
	for pause := retryMin; b.ctx.Err() == nil; pause = min(2*pause, retryMax) {
		attempt, cancel := context.WithTimeout(ctx, insertTimeout)
		err = b.write(attempt, items)
		cancel()
		if err == nil {
			return
		}
		slog.Warn("batch: insert failed, will repeat", "items", len(items), "pause", pause, "err", err)
		select {
		case <-time.After(pause):
		case <-b.ctx.Done():
		}
	}

	// Close ran out of time.
	if err == nil {
		err = b.ctx.Err()
	}
	f.err = err
	b.mu.Lock()
	defer b.mu.Unlock()
	b.lost += len(items)
	if b.cause == nil {
		b.cause = err
	}
}
