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
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"slices"
	"sync"
	"time"
)

// ErrNotFound is returned when an nflog query matches no entries.
var ErrNotFound = errors.New("not found")

// ReceiverKey identifies a single integration instance within a receiver group.
type ReceiverKey struct {
	GroupName   string `json:"groupName"`
	Integration string `json:"integration"`
	Idx         uint32 `json:"idx"`
}

func (r *ReceiverKey) keyString() string {
	if r == nil {
		return ""
	}
	return fmt.Sprintf("%s/%s/%d", r.GroupName, r.Integration, r.Idx)
}

func (r *ReceiverKey) equal(o *ReceiverKey) bool {
	if r == nil || o == nil {
		return r == o
	}
	return r.GroupName == o.GroupName && r.Integration == o.Integration && r.Idx == o.Idx
}

// NFLogEntry records one notification delivery for deduplication and repeat-interval gating.
type NFLogEntry struct {
	GroupKey       string       `json:"groupKey"`
	Receiver       *ReceiverKey `json:"receiver"`
	FiringAlerts   []uint64     `json:"firingAlerts,omitempty"`
	ResolvedAlerts []uint64     `json:"resolvedAlerts,omitempty"`
	Timestamp      time.Time    `json:"timestamp"`
	ExpiresAt      time.Time    `json:"expiresAt"`
}

// IsFiringSubset reports whether all fingerprints in fps were recorded as firing in e.
func (e *NFLogEntry) IsFiringSubset(fps map[uint64]struct{}) bool {
	if len(fps) == 0 {
		return true
	}
	have := make(map[uint64]struct{}, len(e.FiringAlerts))
	for _, fp := range e.FiringAlerts {
		have[fp] = struct{}{}
	}
	for fp := range fps {
		if _, ok := have[fp]; !ok {
			return false
		}
	}
	return true
}

// IsResolvedSubset reports whether all fingerprints in fps were recorded as resolved in e.
func (e *NFLogEntry) IsResolvedSubset(fps map[uint64]struct{}) bool {
	if len(fps) == 0 {
		return true
	}
	have := make(map[uint64]struct{}, len(e.ResolvedAlerts))
	for _, fp := range e.ResolvedAlerts {
		have[fp] = struct{}{}
	}
	for fp := range fps {
		if _, ok := have[fp]; !ok {
			return false
		}
	}
	return true
}

// NFLogQueryParam filters NFLog.Query calls.
type NFLogQueryParam func(*nflogQuery)

type nflogQuery struct {
	recv     *ReceiverKey
	groupKey string
	hasGKey  bool
}

// QReceiver filters nflog entries by receiver key.
func QReceiver(r *ReceiverKey) NFLogQueryParam {
	return func(q *nflogQuery) { q.recv = r }
}

// QGroupKey filters nflog entries by group key.
func QGroupKey(gkey string) NFLogQueryParam {
	return func(q *nflogQuery) {
		q.groupKey = gkey
		q.hasGKey = true
	}
}

// NFLogOptions configures an in-memory notification log.
type NFLogOptions struct {
	SnapshotReader io.Reader
	Retention      time.Duration
	Logger         *slog.Logger
}

type nflogSnapshot struct {
	Version int                    `json:"version"`
	Entries map[string]*NFLogEntry `json:"entries"`
}

// NFLog is a pure-Go, JSON-persisted notification log for deduplication and HA takeover.
type NFLog struct {
	logger    *slog.Logger
	retention time.Duration

	mtx     sync.RWMutex
	entries map[string]*NFLogEntry
}

// NewNFLog creates a new NFLog, restoring any JSON snapshot from opts.SnapshotReader.
func NewNFLog(opts NFLogOptions) (*NFLog, error) {
	logger := opts.Logger
	if logger == nil {
		logger = slog.New(slog.DiscardHandler)
	}
	retention := opts.Retention
	if retention <= 0 {
		retention = 120 * time.Hour
	}

	l := &NFLog{
		logger:    logger,
		retention: retention,
		entries:   make(map[string]*NFLogEntry),
	}

	if opts.SnapshotReader != nil {
		raw, err := io.ReadAll(opts.SnapshotReader)
		if err != nil {
			return nil, fmt.Errorf("read nflog snapshot: %w", err)
		}
		if len(raw) > 0 {
			if err := l.Merge(raw); err != nil {
				// Gracefully ignore incompatible legacy protobuf snapshots on upgrade.
				logger.Warn("ignoring non-JSON legacy nflog snapshot", slog.Any("err", err))
			}
		}
	}

	return l, nil
}

func nflogStateKey(gkey string, r *ReceiverKey) string {
	return gkey + ":" + r.keyString()
}

// Log records a notification delivery for receiver r and group key gkey.
func (l *NFLog) Log(r *ReceiverKey, gkey string, firing, resolved []uint64, expiry time.Duration) error {
	now := time.Now().UTC()
	if expiry <= 0 {
		expiry = l.retention
	}
	var recvCopy *ReceiverKey
	if r != nil {
		cp := *r
		recvCopy = &cp
	}
	entry := &NFLogEntry{
		GroupKey:       gkey,
		Receiver:       recvCopy,
		FiringAlerts:   slices.Clone(firing),
		ResolvedAlerts: slices.Clone(resolved),
		Timestamp:      now,
		ExpiresAt:      now.Add(expiry),
	}

	l.mtx.Lock()
	l.entries[nflogStateKey(gkey, recvCopy)] = entry
	l.mtx.Unlock()
	return nil
}

// Query returns entries matching all supplied query parameters, or ErrNotFound if none match.
func (l *NFLog) Query(params ...NFLogQueryParam) ([]*NFLogEntry, error) {
	var q nflogQuery
	for _, p := range params {
		if p != nil {
			p(&q)
		}
	}

	now := time.Now().UTC()

	l.mtx.RLock()
	defer l.mtx.RUnlock()

	var out []*NFLogEntry
	if q.hasGKey && q.recv != nil {
		if e, ok := l.entries[nflogStateKey(q.groupKey, q.recv)]; ok && e.ExpiresAt.After(now) {
			cp := *e
			out = append(out, &cp)
		}
	} else {
		for _, e := range l.entries {
			if !e.ExpiresAt.After(now) {
				continue
			}
			if q.hasGKey && e.GroupKey != q.groupKey {
				continue
			}
			if q.recv != nil && !q.recv.equal(e.Receiver) {
				continue
			}
			cp := *e
			out = append(out, &cp)
		}
	}

	if len(out) == 0 {
		return nil, ErrNotFound
	}
	return out, nil
}

// GC removes expired entries from the log.
func (l *NFLog) GC() (int, error) {
	now := time.Now().UTC()
	l.mtx.Lock()
	defer l.mtx.Unlock()

	removed := 0
	for k, e := range l.entries {
		if !e.ExpiresAt.After(now) {
			delete(l.entries, k)
			removed++
		}
	}
	return removed, nil
}

// MarshalBinary serializes all log entries as JSON (implements State).
func (l *NFLog) MarshalBinary() ([]byte, error) {
	l.mtx.RLock()
	defer l.mtx.RUnlock()

	return json.Marshal(nflogSnapshot{
		Version: 1,
		Entries: l.entries,
	})
}

// Merge merges a JSON snapshot from another replica using latest-timestamp-wins CRDT semantics.
func (l *NFLog) Merge(b []byte) error {
	if len(b) == 0 {
		return nil
	}
	var snap nflogSnapshot
	if err := json.Unmarshal(b, &snap); err != nil {
		return err
	}
	l.mtx.Lock()
	defer l.mtx.Unlock()
	for k, incoming := range snap.Entries {
		if incoming == nil {
			continue
		}
		existing, ok := l.entries[k]
		if !ok || incoming.Timestamp.After(existing.Timestamp) {
			cp := *incoming
			l.entries[k] = &cp
		}
	}
	return nil
}

// Maintenance periodically invokes snapf until stopc is closed, running once more on shutdown.
func (l *NFLog) Maintenance(interval time.Duration, _ string, stopc <-chan struct{}, snapf func() (int64, error)) {
	if interval <= 0 {
		interval = 15 * time.Minute
	}
	runSnap := func() {
		if snapf == nil {
			return
		}
		if _, err := snapf(); err != nil {
			l.logger.Error("nflog maintenance failed", slog.Any("err", err))
		}
	}

	t := time.NewTicker(interval)
	defer t.Stop()
	for {
		select {
		case <-t.C:
			runSnap()
		case <-stopc:
			runSnap()
			return
		}
	}
}
