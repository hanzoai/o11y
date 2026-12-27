// Copyright 2023-2026 Hanzo AI Inc. All Rights Reserved.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//      http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package alerting

import (
	"context"
	"errors"
	"log/slog"
	"sort"
	"sync"
	"time"

	"github.com/prometheus/common/model"
)

// ErrAlertNotFound is returned when an alert fingerprint is absent from a store.
var ErrAlertNotFound = errors.New("alert not found")

// AlertStore holds alerts keyed by fingerprint for an aggregation group or provider.
type AlertStore struct {
	mtx     sync.RWMutex
	c       map[model.Fingerprint]*Alert
	seq     map[model.Fingerprint]uint64
	nextSeq uint64
	cb      func([]*Alert)
}

// NewAlertStore returns an initialized AlertStore.
func NewAlertStore() *AlertStore {
	return &AlertStore{
		c:   make(map[model.Fingerprint]*Alert),
		seq: make(map[model.Fingerprint]uint64),
	}
}

// Get returns the alert for fp, or ErrAlertNotFound.
func (s *AlertStore) Get(fp model.Fingerprint) (*Alert, error) {
	s.mtx.RLock()
	defer s.mtx.RUnlock()
	a, ok := s.c[fp]
	if !ok {
		return nil, ErrAlertNotFound
	}
	return a, nil
}

// Set inserts or replaces an alert by fingerprint.
func (s *AlertStore) Set(a *Alert) error {
	s.mtx.Lock()
	defer s.mtx.Unlock()
	fp := a.Fingerprint()
	if _, exists := s.c[fp]; !exists {
		s.nextSeq++
		s.seq[fp] = s.nextSeq
	}
	s.c[fp] = a
	return nil
}

// SetMerge inserts or merges an alert by fingerprint.
func (s *AlertStore) SetMerge(a *Alert) *Alert {
	s.mtx.Lock()
	defer s.mtx.Unlock()
	fp := a.Fingerprint()
	if old, ok := s.c[fp]; ok {
		a = old.Merge(a)
	} else {
		s.nextSeq++
		s.seq[fp] = s.nextSeq
	}
	s.c[fp] = a
	return a
}

// DeleteIfNotModified deletes alerts that have not been updated since the snapshot in alerts.
func (s *AlertStore) DeleteIfNotModified(alerts AlertSlice) error {
	s.mtx.Lock()
	defer s.mtx.Unlock()
	for _, a := range alerts {
		fp := a.Fingerprint()
		other, ok := s.c[fp]
		if !ok {
			continue
		}
		if a.UpdatedAt.Equal(other.UpdatedAt) {
			delete(s.c, fp)
			delete(s.seq, fp)
		}
	}
	return nil
}

// List returns a deterministic FIFO snapshot of all alerts in the store.
func (s *AlertStore) List() []*Alert {
	s.mtx.RLock()
	defer s.mtx.RUnlock()
	type item struct {
		seq uint64
		a   *Alert
	}
	items := make([]item, 0, len(s.c))
	for fp, a := range s.c {
		items = append(items, item{seq: s.seq[fp], a: a})
	}
	sort.Slice(items, func(i, j int) bool { return items[i].seq < items[j].seq })
	out := make([]*Alert, len(items))
	for i, it := range items {
		out[i] = it.a
	}
	return out
}

// Empty reports whether the store has no alerts.
func (s *AlertStore) Empty() bool {
	s.mtx.RLock()
	defer s.mtx.RUnlock()
	return len(s.c) == 0
}

// Len returns the number of alerts in the store.
func (s *AlertStore) Len() int {
	s.mtx.RLock()
	defer s.mtx.RUnlock()
	return len(s.c)
}

// GC removes resolved alerts and returns the removed alerts.
func (s *AlertStore) GC() []*Alert {
	s.mtx.Lock()
	defer s.mtx.Unlock()
	now := time.Now()
	var resolved []*Alert
	for fp, a := range s.c {
		if a.ResolvedAt(now) {
			delete(s.c, fp)
			delete(s.seq, fp)
			resolved = append(resolved, a)
		}
	}
	if len(resolved) > 0 && s.cb != nil {
		s.cb(resolved)
	}
	return resolved
}

// AlertWrapper wraps an alert item emitted by an AlertIterator.
type AlertWrapper struct {
	Data *Alert
}

// AlertIterator yields alerts over a channel until closed.
type AlertIterator interface {
	Next() <-chan *AlertWrapper
	Err() error
	Close()
}

type sliceIterator struct {
	ch   chan *AlertWrapper
	done chan struct{}
	once sync.Once
	err  error
}

func (it *sliceIterator) Next() <-chan *AlertWrapper { return it.ch }
func (it *sliceIterator) Err() error                 { return it.err }
func (it *sliceIterator) Close() {
	it.once.Do(func() { close(it.done) })
}

// AlertsProvider stores active alerts and notifies subscribers on updates.
type AlertsProvider interface {
	Subscribe(name string) AlertIterator
	GetPending() AlertIterator
	Get(fp model.Fingerprint) (*Alert, error)
	Put(ctx context.Context, alerts ...*Alert) error
	Close()
}

type memSubscriber struct {
	ch   chan *AlertWrapper
	done chan struct{}
	once sync.Once

	qMtx   sync.Mutex
	queue  []*AlertWrapper
	notify chan struct{}
}

func newMemSubscriber(existing []*Alert) *memSubscriber {
	sub := &memSubscriber{
		ch:     make(chan *AlertWrapper, 256),
		done:   make(chan struct{}),
		notify: make(chan struct{}, 1),
	}
	if len(existing) > 0 {
		sub.queue = make([]*AlertWrapper, len(existing))
		for i, al := range existing {
			sub.queue[i] = &AlertWrapper{Data: al}
		}
		sub.notify <- struct{}{}
	}
	go sub.pump()
	return sub
}

func (s *memSubscriber) enqueue(aw *AlertWrapper) {
	s.qMtx.Lock()
	s.queue = append(s.queue, aw)
	s.qMtx.Unlock()
	select {
	case s.notify <- struct{}{}:
	default:
	}
}

func (s *memSubscriber) pump() {
	defer close(s.ch)
	for {
		s.qMtx.Lock()
		if len(s.queue) == 0 {
			s.qMtx.Unlock()
			select {
			case <-s.notify:
				continue
			case <-s.done:
				return
			}
		}
		batch := s.queue
		s.queue = nil
		s.qMtx.Unlock()

		for _, aw := range batch {
			select {
			case s.ch <- aw:
			case <-s.done:
				return
			}
		}
	}
}

func (s *memSubscriber) Next() <-chan *AlertWrapper { return s.ch }
func (s *memSubscriber) Err() error                 { return nil }
func (s *memSubscriber) Close() {
	s.once.Do(func() { close(s.done) })
}

// MemAlerts is an in-memory AlertsProvider with subscriber fan-out and periodic GC.
type MemAlerts struct {
	store  *AlertStore
	marker AlertMarker
	logger *slog.Logger

	mtx       sync.Mutex
	listeners map[int]*memSubscriber
	nextID    int
	closed    bool

	cancel context.CancelFunc
	wg     sync.WaitGroup
}

// NewMemAlerts creates and starts an in-memory alert provider.
func NewMemAlerts(ctx context.Context, m AlertMarker, gcInterval time.Duration, logger *slog.Logger) (*MemAlerts, error) {
	if logger == nil {
		logger = slog.New(slog.DiscardHandler)
	}
	if gcInterval <= 0 {
		gcInterval = 30 * time.Minute
	}
	runCtx, cancel := context.WithCancel(ctx)
	ma := &MemAlerts{
		store:     NewAlertStore(),
		marker:    m,
		logger:    logger,
		listeners: make(map[int]*memSubscriber),
		cancel:    cancel,
	}
	ma.store.cb = func(resolved []*Alert) {
		if m == nil {
			return
		}
		fps := make([]model.Fingerprint, len(resolved))
		for i, a := range resolved {
			fps[i] = a.Fingerprint()
		}
		m.Delete(fps...)
	}

	ma.wg.Add(1)
	go func() {
		defer ma.wg.Done()
		t := time.NewTicker(gcInterval)
		defer t.Stop()
		for {
			select {
			case <-t.C:
				ma.store.GC()
			case <-runCtx.Done():
				return
			}
		}
	}()

	return ma, nil
}

// Close stops background GC and closes all subscribers.
func (a *MemAlerts) Close() {
	a.mtx.Lock()
	if a.closed {
		a.mtx.Unlock()
		return
	}
	a.closed = true
	for id, sub := range a.listeners {
		sub.Close()
		delete(a.listeners, id)
	}
	a.mtx.Unlock()

	a.cancel()
	a.wg.Wait()
}

// Get retrieves an alert by fingerprint.
func (a *MemAlerts) Get(fp model.Fingerprint) (*Alert, error) {
	return a.store.Get(fp)
}

// GetPending returns an iterator over all currently stored alerts.
func (a *MemAlerts) GetPending() AlertIterator {
	list := a.store.List()
	it := &sliceIterator{
		ch:   make(chan *AlertWrapper, len(list)),
		done: make(chan struct{}),
	}
	for _, al := range list {
		it.ch <- &AlertWrapper{Data: al}
	}
	close(it.ch)
	return it
}

// Subscribe returns an iterator seeded with existing alerts followed by live updates.
// Linearized with Put under a.mtx so no alert is ever missed or duplicated across the boundary.
func (a *MemAlerts) Subscribe(_ string) AlertIterator {
	a.mtx.Lock()
	existing := a.store.List()
	sub := newMemSubscriber(existing)
	if a.closed {
		sub.Close()
		a.mtx.Unlock()
		return sub
	}
	id := a.nextID
	a.nextID++
	a.listeners[id] = sub
	a.mtx.Unlock()

	go func() {
		<-sub.done
		a.mtx.Lock()
		delete(a.listeners, id)
		a.mtx.Unlock()
	}()

	return sub
}

// Put merges alerts into the store and fans them out to active subscribers.
func (a *MemAlerts) Put(ctx context.Context, alerts ...*Alert) error {
	for _, al := range alerts {
		if al == nil {
			continue
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		a.mtx.Lock()
		if a.closed {
			a.mtx.Unlock()
			return nil
		}
		merged := a.store.SetMerge(al)
		aw := &AlertWrapper{Data: merged}
		for id, sub := range a.listeners {
			select {
			case <-sub.done:
				delete(a.listeners, id)
			default:
				sub.enqueue(aw)
			}
		}
		a.mtx.Unlock()
	}
	return nil
}
