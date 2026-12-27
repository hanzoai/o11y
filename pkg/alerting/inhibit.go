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
	"log/slog"
	"sync"
	"time"

	"github.com/prometheus/common/model"
)

type compiledInhibitRule struct {
	sourceMatchers Matchers
	targetMatchers Matchers
	equal          map[model.LabelName]struct{}

	mtx     sync.RWMutex
	sources map[model.Fingerprint]*Alert
}

func newCompiledInhibitRule(r InhibitRule) *compiledInhibitRule {
	eq := make(map[model.LabelName]struct{}, len(r.Equal))
	for _, ln := range r.Equal {
		eq[model.LabelName(ln)] = struct{}{}
	}
	return &compiledInhibitRule{
		sourceMatchers: r.SourceMatchers,
		targetMatchers: r.TargetMatchers,
		equal:          eq,
		sources:        make(map[model.Fingerprint]*Alert),
	}
}

func (r *compiledInhibitRule) upsertSource(a *Alert) {
	r.mtx.Lock()
	defer r.mtx.Unlock()
	if a.Resolved() {
		delete(r.sources, a.Fingerprint())
		return
	}
	r.sources[a.Fingerprint()] = a
}

func (r *compiledInhibitRule) hasEqual(lset model.LabelSet, now time.Time) (*Alert, bool) {
	r.mtx.RLock()
	defer r.mtx.RUnlock()

	targetFP := lset.Fingerprint()
	for fp, src := range r.sources {
		if fp == targetFP {
			continue
		}
		if src.ResolvedAt(now) {
			continue
		}
		equal := true
		for ln := range r.equal {
			if src.Labels[ln] != lset[ln] {
				equal = false
				break
			}
		}
		if equal {
			return src, true
		}
	}
	return nil, false
}

// Inhibitor tracks firing source alerts and suppresses matching target alerts.
type Inhibitor struct {
	alerts AlertsProvider
	rules  []*compiledInhibitRule
	marker AlertMarker
	logger *slog.Logger

	mtx    sync.Mutex
	cancel context.CancelFunc
	done   chan struct{}
}

// NewInhibitor constructs an Inhibitor for the given rules.
func NewInhibitor(ap AlertsProvider, rules []InhibitRule, mk AlertMarker, logger *slog.Logger) *Inhibitor {
	if logger == nil {
		logger = slog.New(slog.DiscardHandler)
	}
	compiled := make([]*compiledInhibitRule, len(rules))
	for i, r := range rules {
		compiled[i] = newCompiledInhibitRule(r)
	}
	return &Inhibitor{
		alerts: ap,
		rules:  compiled,
		marker: mk,
		logger: logger,
	}
}

// Run subscribes to alert updates and maintains source alert indexes until Stop is called.
func (ih *Inhibitor) Run() {
	ih.mtx.Lock()
	ctx, cancel := context.WithCancel(context.Background())
	ih.cancel = cancel
	done := make(chan struct{})
	ih.done = done
	ih.mtx.Unlock()

	defer close(done)

	if ih.alerts == nil || len(ih.rules) == 0 {
		<-ctx.Done()
		return
	}

	it := ih.alerts.Subscribe("inhibit")
	defer it.Close()

	for {
		select {
		case <-ctx.Done():
			return
		case aw, ok := <-it.Next():
			if !ok || aw == nil || aw.Data == nil {
				return
			}
			a := aw.Data
			for _, r := range ih.rules {
				if r.sourceMatchers.Matches(a.Labels) {
					r.upsertSource(a)
				}
			}
		}
	}
}

// Stop shuts down the Inhibitor goroutine.
func (ih *Inhibitor) Stop() {
	if ih == nil {
		return
	}
	ih.mtx.Lock()
	cancel := ih.cancel
	done := ih.done
	ih.cancel = nil
	ih.mtx.Unlock()

	if cancel != nil {
		cancel()
		if done != nil {
			<-done
		}
	}
}

// Mutes implements Muter and updates the marker with any inhibiting alert fingerprints.
func (ih *Inhibitor) Mutes(_ context.Context, lset model.LabelSet) bool {
	if ih == nil {
		return false
	}
	fp := lset.Fingerprint()
	now := time.Now()
	var inhibitedBy []string
	for _, r := range ih.rules {
		if !r.targetMatchers.Matches(lset) {
			continue
		}
		if src, ok := r.hasEqual(lset, now); ok {
			inhibitedBy = append(inhibitedBy, src.Fingerprint().String())
		}
	}
	if ih.marker != nil {
		ih.marker.SetInhibited(fp, inhibitedBy...)
	}
	return len(inhibitedBy) > 0
}
