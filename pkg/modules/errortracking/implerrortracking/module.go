package implerrortracking

import (
	"cmp"
	"context"
	"encoding/json"
	"time"

	"hanzo.ai/o11y/pkg/errors"
	"hanzo.ai/o11y/pkg/modules/errortracking"
	"hanzo.ai/o11y/pkg/types"
	"hanzo.ai/o11y/pkg/types/errortrackingtypes"
	"hanzo.ai/o11y/pkg/valuer"
)

const (
	// maxIssuesPerOrg caps distinct fingerprints an org may accumulate — backpressure
	// against a fingerprint-explosion DoS. New fingerprints past the cap are dropped
	// at ingest; existing issues keep counting.
	maxIssuesPerOrg = 10000
)

type module struct {
	store errortrackingtypes.Store
}

// NewModule serves the issue lifecycle over store. An issue is kept for good.
func NewModule(store errortrackingtypes.Store) errortracking.Module {
	return &module{store: store}
}

// Ingest groups a batch of occurrences into their issues. Occurrences are FIRST
// collapsed by fingerprint (a flood of identical events becomes one upsert with an
// incremented count) and then written in ONE transaction under the per-org ceiling —
// so a single batch can never fan out into a transaction-per-event write storm. The
// occurrences themselves are the event plane's error facts; nothing here copies them.
func (m *module) Ingest(ctx context.Context, orgID valuer.UUID, occs []*errortrackingtypes.Occurrence) ([]*errortrackingtypes.Issue, error) {
	if orgID.IsZero() {
		return nil, errors.Newf(errors.TypeInvalidInput, errortrackingtypes.ErrCodeErrorTrackingInvalidInput, "ingest has no org")
	}

	groups := aggregateByFingerprint(occs)
	if len(groups) == 0 {
		return nil, nil
	}

	now := nowUTC()
	issues := make([]*errortrackingtypes.Issue, 0, len(groups))
	for fp, g := range groups {
		issues = append(issues, issueFromGroup(orgID, fp, g, now))
	}
	return m.store.UpsertIssues(ctx, orgID, issues, maxIssuesPerOrg)
}

func (m *module) ListIssues(ctx context.Context, orgID valuer.UUID, q *errortrackingtypes.IssuesQuery) ([]*errortrackingtypes.Issue, int, error) {
	return m.store.ListIssues(ctx, orgID, q)
}

func (m *module) GetIssue(ctx context.Context, orgID, id valuer.UUID) (*errortrackingtypes.GettableIssue, error) {
	issue, err := m.store.GetIssue(ctx, orgID, id)
	if err != nil {
		return nil, err
	}
	g := &errortrackingtypes.GettableIssue{Issue: issue}
	if issue.SampleEvent != "" {
		var occ errortrackingtypes.Occurrence
		if err := json.Unmarshal([]byte(issue.SampleEvent), &occ); err == nil {
			g.LatestEvent = &occ
		}
	}
	return g, nil
}

// UpdateIssue applies a lifecycle transition scoped to the caller's org, with an
// optimistic-concurrency guard on the loaded version so a stale write conflicts
// instead of clobbering a concurrent operator's change.
func (m *module) UpdateIssue(ctx context.Context, orgID, id valuer.UUID, in *errortrackingtypes.UpdateIssue) (*errortrackingtypes.Issue, error) {
	if err := in.Validate(); err != nil {
		return nil, err
	}
	issue, err := m.store.GetIssue(ctx, orgID, id)
	if err != nil {
		return nil, err
	}
	expectedVersion := issue.Version

	now := nowUTC()
	if in.Status != nil {
		status := errortrackingtypes.IssueStatus(*in.Status)
		issue.Status = status
		switch status {
		case errortrackingtypes.StatusResolved:
			issue.ResolvedAt = &now
			issue.Regressed = false
		case errortrackingtypes.StatusUnresolved:
			issue.ResolvedAt = nil
			issue.Regressed = false
		case errortrackingtypes.StatusIgnored:
			// muted: leave resolved_at untouched
		}
	}
	if in.Assignee != nil {
		issue.Assignee = *in.Assignee
	}
	issue.UpdatedAt = now

	if err := m.store.UpdateIssue(ctx, issue, expectedVersion); err != nil {
		return nil, err
	}
	issue.Version = expectedVersion + 1
	return issue, nil
}

// occurrenceGroup is the per-fingerprint rollup of a batch.
type occurrenceGroup struct {
	count  int64
	first  time.Time
	last   time.Time
	sample *errortrackingtypes.Occurrence
}

// aggregateByFingerprint collapses a batch to one group per fingerprint, tracking
// count and the first/last timestamps, keeping the latest occurrence as the sample.
func aggregateByFingerprint(occs []*errortrackingtypes.Occurrence) map[string]*occurrenceGroup {
	groups := map[string]*occurrenceGroup{}
	for _, occ := range occs {
		if occ == nil || occ.Fingerprint == "" {
			continue
		}
		g := groups[occ.Fingerprint]
		if g == nil {
			g = &occurrenceGroup{first: occ.Timestamp, last: occ.Timestamp, sample: occ}
			groups[occ.Fingerprint] = g
		}
		g.count++
		ts := occ.Timestamp
		if ts.IsZero() {
			continue
		}
		if g.first.IsZero() || ts.Before(g.first) {
			g.first = ts
		}
		if ts.After(g.last) {
			g.last = ts
			g.sample = occ
		}
	}
	return groups
}

func issueFromGroup(orgID valuer.UUID, fingerprint string, g *occurrenceGroup, now time.Time) *errortrackingtypes.Issue {
	first := g.first
	if first.IsZero() {
		first = now
	}
	last := g.last
	if last.IsZero() {
		last = now
	}
	sample, _ := json.Marshal(g.sample)

	return &errortrackingtypes.Issue{
		Identifiable:  types.Identifiable{ID: valuer.GenerateUUID()},
		TimeAuditable: types.TimeAuditable{CreatedAt: now, UpdatedAt: now},
		OrgID:         orgID,
		Fingerprint:   fingerprint,
		Type:          cmp.Or(g.sample.Type, "Error"),
		Value:         g.sample.Value,
		Culprit:       g.sample.Culprit,
		Level:         cmp.Or(g.sample.Level, errortrackingtypes.DefaultLevel),
		Platform:      g.sample.Platform,
		Status:        errortrackingtypes.StatusUnresolved,
		FirstSeen:     first,
		LastSeen:      last,
		Count:         g.count,
		Environment:   g.sample.Environment,
		Release:       g.sample.Release,
		ServiceName:   g.sample.ServiceName,
		SampleEvent:   string(sample),
	}
}
