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
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/prometheus/common/model"
)

// ErrSilenceNotFound is returned when a silence ID does not exist.
var ErrSilenceNotFound = errors.New("silence not found")

// Silence suppresses alerts matching all of its Matchers between StartsAt and EndsAt.
type Silence struct {
	ID        string    `json:"id"`
	Matchers  Matchers  `json:"matchers"`
	StartsAt  time.Time `json:"startsAt"`
	EndsAt    time.Time `json:"endsAt"`
	UpdatedAt time.Time `json:"updatedAt"`
	CreatedBy string    `json:"createdBy"`
	Comment   string    `json:"comment"`
}

// StateAt returns "pending", "active", or "expired" for the silence at time now.
func (s *Silence) StateAt(now time.Time) string {
	if now.Before(s.StartsAt) {
		return "pending"
	}
	if now.After(s.EndsAt) {
		return "expired"
	}
	return "active"
}

// SilenceLimits bounds the number and serialized size of stored silences.
type SilenceLimits struct {
	MaxSilences         func() int
	MaxSilenceSizeBytes func() int
}

// SilenceOptions configures a Silences store.
type SilenceOptions struct {
	SnapshotReader io.Reader
	Retention      time.Duration
	Limits         SilenceLimits
	Logger         *slog.Logger
}

type silenceSnapshot struct {
	Version  int                 `json:"version"`
	Silences map[string]*Silence `json:"silences"`
}

// Silences stores silences in memory with JSON snapshotting and periodic GC.
type Silences struct {
	logger    *slog.Logger
	retention time.Duration
	limits    SilenceLimits

	mtx      sync.RWMutex
	silences map[string]*Silence
	version  int
}

// NewSilences initializes a Silences store, restoring any JSON snapshot from opts.SnapshotReader.
func NewSilences(opts SilenceOptions) (*Silences, error) {
	logger := opts.Logger
	if logger == nil {
		logger = slog.New(slog.DiscardHandler)
	}
	retention := opts.Retention
	if retention <= 0 {
		retention = 120 * time.Hour
	}

	s := &Silences{
		logger:    logger,
		retention: retention,
		limits:    opts.Limits,
		silences:  make(map[string]*Silence),
	}

	if opts.SnapshotReader != nil {
		raw, err := io.ReadAll(opts.SnapshotReader)
		if err != nil {
			return nil, fmt.Errorf("read silences snapshot: %w", err)
		}
		if len(raw) > 0 {
			var snap silenceSnapshot
			if err := json.Unmarshal(raw, &snap); err != nil {
				// Gracefully discard incompatible legacy binary snapshots on upgrade.
				logger.Warn("ignoring non-JSON legacy silences snapshot", slog.Any("err", err))
			} else if snap.Silences != nil {
				s.silences = snap.Silences
				s.version = 1
			}
		}
	}

	return s, nil
}

// Set creates or updates a silence and returns its ID.
func (s *Silences) Set(sil *Silence) (string, error) {
	if sil == nil {
		return "", fmt.Errorf("silence cannot be nil")
	}
	now := time.Now().UTC()
	cp := *sil
	if cp.ID == "" {
		cp.ID = uuid.NewString()
	}
	if cp.StartsAt.IsZero() {
		cp.StartsAt = now
	}
	if cp.EndsAt.Before(cp.StartsAt) {
		return "", fmt.Errorf("silence endsAt must not precede startsAt")
	}
	cp.UpdatedAt = now

	if s.limits.MaxSilenceSizeBytes != nil {
		if maxBytes := s.limits.MaxSilenceSizeBytes(); maxBytes > 0 {
			b, err := json.Marshal(&cp)
			if err != nil {
				return "", err
			}
			if len(b) > maxBytes {
				return "", fmt.Errorf("silence size %d exceeds limit %d", len(b), maxBytes)
			}
		}
	}

	s.mtx.Lock()
	defer s.mtx.Unlock()

	if s.limits.MaxSilences != nil {
		if maxCount := s.limits.MaxSilences(); maxCount > 0 {
			if _, exists := s.silences[cp.ID]; !exists && len(s.silences) >= maxCount {
				return "", fmt.Errorf("maximum number of silences (%d) reached", maxCount)
			}
		}
	}

	s.silences[cp.ID] = &cp
	s.version++
	return cp.ID, nil
}

// Expire marks a silence expired immediately.
func (s *Silences) Expire(id string) error {
	s.mtx.Lock()
	defer s.mtx.Unlock()
	sil, ok := s.silences[id]
	if !ok {
		return ErrSilenceNotFound
	}
	now := time.Now().UTC()
	sil.EndsAt = now
	sil.UpdatedAt = now
	s.version++
	return nil
}

// Version returns a monotonically increasing revision counter for silence mutations.
func (s *Silences) Version() int {
	s.mtx.RLock()
	defer s.mtx.RUnlock()
	return s.version
}

// QueryMatching returns active and pending silence IDs matching lset at time now.
func (s *Silences) QueryMatching(lset model.LabelSet, now time.Time) (activeIDs, pendingIDs []string, version int) {
	s.mtx.RLock()
	defer s.mtx.RUnlock()

	version = s.version
	for _, sil := range s.silences {
		state := sil.StateAt(now)
		if state == "expired" {
			continue
		}
		if !sil.Matchers.Matches(lset) {
			continue
		}
		if state == "active" {
			activeIDs = append(activeIDs, sil.ID)
		} else {
			pendingIDs = append(pendingIDs, sil.ID)
		}
	}
	return activeIDs, pendingIDs, version
}

// GC deletes silences that expired more than Retention ago.
func (s *Silences) GC() (int, error) {
	s.mtx.Lock()
	defer s.mtx.Unlock()

	cutoff := time.Now().UTC().Add(-s.retention)
	removed := 0
	for id, sil := range s.silences {
		if sil.EndsAt.Before(cutoff) {
			delete(s.silences, id)
			removed++
		}
	}
	if removed > 0 {
		s.version++
	}
	return removed, nil
}

// MarshalBinary serializes all silences as JSON (implements State).
func (s *Silences) MarshalBinary() ([]byte, error) {
	s.mtx.RLock()
	defer s.mtx.RUnlock()

	return json.Marshal(silenceSnapshot{
		Version:  1,
		Silences: s.silences,
	})
}

// Maintenance periodically invokes snapf until stopc is closed, running once more on shutdown.
func (s *Silences) Maintenance(interval time.Duration, _ string, stopc <-chan struct{}, snapf func() (int64, error)) {
	if interval <= 0 {
		interval = 15 * time.Minute
	}
	runSnap := func() {
		if snapf == nil {
			return
		}
		if _, err := snapf(); err != nil {
			s.logger.Error("silences maintenance failed", slog.Any("err", err))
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

// Silencer evaluates Silences against alert label sets and records suppression in a Marker.
type Silencer struct {
	silences *Silences
	marker   AlertMarker
	logger   *slog.Logger
}

// NewSilencer returns a new Silencer.
func NewSilencer(silences *Silences, marker AlertMarker, logger *slog.Logger) *Silencer {
	if logger == nil {
		logger = slog.New(slog.DiscardHandler)
	}
	return &Silencer{
		silences: silences,
		marker:   marker,
		logger:   logger,
	}
}

// Mutes implements Muter, updating the marker with active and pending silence IDs.
func (s *Silencer) Mutes(_ context.Context, lset model.LabelSet) bool {
	if s == nil || s.silences == nil {
		return false
	}
	fp := lset.Fingerprint()
	activeIDs, pendingIDs, version := s.silences.QueryMatching(lset, time.Now().UTC())
	if s.marker != nil {
		s.marker.SetActiveOrSilenced(fp, version, activeIDs, pendingIDs)
	}
	return len(activeIDs) > 0
}
