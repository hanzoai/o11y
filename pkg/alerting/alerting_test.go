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
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/prometheus/common/model"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestParseMatcherAndMatch(t *testing.T) {
	tests := []struct {
		expr  string
		value string
		want  bool
	}{
		{`alertname="HighCPU"`, "HighCPU", true},
		{`alertname="HighCPU"`, "LowCPU", false},
		{`severity!="info"`, "critical", true},
		{`severity!="info"`, "info", false},
		{`ruleId=~"-1|42|99"`, "42", true},
		{`ruleId=~"-1|42|99"`, "4", false},
		{`env!~"dev|stage"`, "prod", true},
		{`env!~"dev|stage"`, "dev", false},
		{`"service.name"="api"`, "api", true},
	}

	for _, tc := range tests {
		m, err := ParseMatcher(tc.expr)
		require.NoError(t, err, tc.expr)
		assert.Equal(t, tc.want, m.Matches(tc.value), tc.expr)
	}
}

func TestDispatchRouteMatchingAndContinue(t *testing.T) {
	cfg, err := Load(`
route:
  receiver: default
  routes:
    - receiver: pager
      matchers: ['severity="critical"']
      continue: true
    - receiver: slack
      matchers: ['team="infra"']
    - receiver: fallback
      matchers: ['severity="critical"']
`)
	require.NoError(t, err)

	root := NewDispatchRoute(cfg.Route, nil)

	// Matches pager (continue=true) AND slack (continue=false), stops before fallback.
	got := root.Match(model.LabelSet{"severity": "critical", "team": "infra"})
	require.Len(t, got, 2)
	assert.Equal(t, "pager", got[0].RouteOpts.Receiver)
	assert.Equal(t, "slack", got[1].RouteOpts.Receiver)

	// Unmatched alert falls back to root receiver.
	got = root.Match(model.LabelSet{"severity": "info"})
	require.Len(t, got, 1)
	assert.Equal(t, "default", got[0].RouteOpts.Receiver)
}

func TestSilencesLifecycleAndSnapshot(t *testing.T) {
	s, err := NewSilences(SilenceOptions{Retention: time.Hour})
	require.NoError(t, err)

	m, err := NewMatcher(MatchEqual, "alertname", "HighCPU")
	require.NoError(t, err)

	now := time.Now().UTC()
	id, err := s.Set(&Silence{
		Matchers:  Matchers{m},
		StartsAt:  now.Add(-time.Minute),
		EndsAt:    now.Add(time.Hour),
		CreatedBy: "ops",
		Comment:   "planned deploy",
	})
	require.NoError(t, err)
	require.NotEmpty(t, id)

	marker := NewMarker()
	silencer := NewSilencer(s, marker, slog.New(slog.DiscardHandler))

	lset := model.LabelSet{"alertname": "HighCPU"}
	assert.True(t, silencer.Mutes(context.Background(), lset))
	st := marker.Status(lset.Fingerprint())
	assert.Equal(t, AlertStateSuppressed, st.State)
	assert.Equal(t, []string{id}, st.SilencedBy)

	// Snapshot round-trip.
	raw, err := s.MarshalBinary()
	require.NoError(t, err)
	s2, err := NewSilences(SilenceOptions{SnapshotReader: bytes.NewReader(raw), Retention: time.Hour})
	require.NoError(t, err)
	silencer2 := NewSilencer(s2, NewMarker(), slog.New(slog.DiscardHandler))
	assert.True(t, silencer2.Mutes(context.Background(), lset))

	// Expire stops muting.
	require.NoError(t, s.Expire(id))
	assert.False(t, silencer.Mutes(context.Background(), lset))
	assert.Equal(t, AlertStateActive, marker.Status(lset.Fingerprint()).State)

	// Corrupt legacy binary snapshot is ignored gracefully.
	sLegacy, err := NewSilences(SilenceOptions{SnapshotReader: strings.NewReader("\x08\x96\x01legacy-pb")})
	require.NoError(t, err)
	assert.False(t, NewSilencer(sLegacy, NewMarker(), nil).Mutes(context.Background(), lset))
}

func TestInhibitorSuppressesMatchingTarget(t *testing.T) {
	ctx := context.Background()
	marker := NewMarker()
	alerts, err := NewMemAlerts(ctx, marker, time.Hour, slog.New(slog.DiscardHandler))
	require.NoError(t, err)
	defer alerts.Close()

	srcM, _ := NewMatcher(MatchEqual, "severity", "critical")
	tgtM, _ := NewMatcher(MatchEqual, "severity", "warning")
	ih := NewInhibitor(alerts, []InhibitRule{{
		SourceMatchers: Matchers{srcM},
		TargetMatchers: Matchers{tgtM},
		Equal:          []string{"cluster"},
	}}, marker, slog.New(slog.DiscardHandler))

	go ih.Run()
	defer ih.Stop()

	src := &Alert{
		Alert: model.Alert{
			Labels:   model.LabelSet{"alertname": "NodeDown", "severity": "critical", "cluster": "prod"},
			StartsAt: time.Now().Add(-time.Minute),
			EndsAt:   time.Now().Add(time.Hour),
		},
		UpdatedAt: time.Now(),
	}
	require.NoError(t, alerts.Put(ctx, src))

	targetSameCluster := model.LabelSet{"alertname": "HighCPU", "severity": "warning", "cluster": "prod"}
	targetOtherCluster := model.LabelSet{"alertname": "HighCPU", "severity": "warning", "cluster": "staging"}

	require.Eventually(t, func() bool {
		return ih.Mutes(ctx, targetSameCluster)
	}, 2*time.Second, 20*time.Millisecond)

	assert.False(t, ih.Mutes(ctx, targetOtherCluster))
	assert.False(t, ih.Mutes(ctx, src.Labels), "source alert must not inhibit itself")
}

func TestNFLogDedupAndCRDT(t *testing.T) {
	l1, err := NewNFLog(NFLogOptions{Retention: time.Hour})
	require.NoError(t, err)

	recv := &ReceiverKey{GroupName: "ops", Integration: "webhook", Idx: 0}
	require.NoError(t, l1.Log(recv, "gk-1", []uint64{101, 102}, nil, time.Hour))

	snap, err := l1.MarshalBinary()
	require.NoError(t, err)

	l2, err := NewNFLog(NFLogOptions{Retention: time.Hour})
	require.NoError(t, err)
	require.NoError(t, l2.Merge(snap))

	entries, err := l2.Query(QReceiver(recv), QGroupKey("gk-1"))
	require.NoError(t, err)
	require.Len(t, entries, 1)
	assert.Equal(t, []uint64{101, 102}, entries[0].FiringAlerts)

	// DedupStage suppresses duplicate firing notification before repeat interval.
	var calls atomic.Int32
	stub := NewIntegration(notifierFunc(func(context.Context, ...*Alert) (bool, error) {
		calls.Add(1)
		return false, nil
	}), &NotifierConfig{VSendResolved: true}, "webhook", 0, "ops")

	a := &Alert{Alert: model.Alert{Labels: model.LabelSet{"alertname": "Test"}, StartsAt: time.Now(), EndsAt: time.Now().Add(time.Hour)}}
	stage := MultiStage{
		NewDedupStage(&stub, l2, recv),
		NewRetryStage(stub, "ops"),
		NewSetNotifiesStage(l2, recv),
	}

	ctx := WithGroupKey(context.Background(), "gk-2")
	ctx = WithNow(ctx, time.Now())
	ctx = WithRepeatInterval(ctx, time.Hour)

	_, _, err = stage.Exec(ctx, slog.New(slog.DiscardHandler), a)
	require.NoError(t, err)
	assert.Equal(t, int32(1), calls.Load())

	// Second call within repeat interval is deduplicated.
	_, _, err = stage.Exec(ctx, slog.New(slog.DiscardHandler), a)
	require.NoError(t, err)
	assert.Equal(t, int32(1), calls.Load())

	// After repeat interval elapses, notification fires again.
	ctxLater := WithNow(ctx, time.Now().Add(2*time.Hour))
	_, _, err = stage.Exec(ctxLater, slog.New(slog.DiscardHandler), a)
	require.NoError(t, err)
	assert.Equal(t, int32(2), calls.Load())
}

func TestTimeIntervalIntervener(t *testing.T) {
	in := NewIntervener(map[string][]TimeInterval{
		"weekends": {{Weekdays: []string{"saturday:sunday"}}},
		"night":    {{Times: []TimeRange{{StartMinute: 0, EndMinute: 360}}}},
	})

	sat := time.Date(2026, time.December, 26, 12, 0, 0, 0, time.UTC) // Saturday
	mon := time.Date(2026, time.December, 28, 12, 0, 0, 0, time.UTC) // Monday
	monNight := time.Date(2026, time.December, 28, 3, 0, 0, 0, time.UTC)

	muted, names, err := in.Mutes([]string{"weekends"}, sat)
	require.NoError(t, err)
	assert.True(t, muted)
	assert.Equal(t, []string{"weekends"}, names)

	muted, _, err = in.Mutes([]string{"weekends"}, mon)
	require.NoError(t, err)
	assert.False(t, muted)

	muted, names, err = in.Mutes([]string{"night"}, monNight)
	require.NoError(t, err)
	assert.True(t, muted)
	assert.Equal(t, []string{"night"}, names)
}

func TestZAPNotifierDispatch(t *testing.T) {
	var gotHeader string
	var gotBody map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotHeader = r.Header.Get("X-Zap-Route")
		require.NoError(t, json.NewDecoder(r.Body).Decode(&gotBody))
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	tmpl, err := FromGlobs(nil)
	require.NoError(t, err)

	n, err := NewZAPNotifier(&ZAPConfig{
		Endpoint: SecretTemplateURL(srv.URL),
		Headers:  map[string]string{"X-Zap-Route": "{{ .Receiver }}"},
	}, tmpl, slog.New(slog.DiscardHandler))
	require.NoError(t, err)

	ctx := WithGroupKey(context.Background(), "zap-gk")
	ctx = WithReceiverName(ctx, "hanzo-zap")
	ctx = WithGroupLabels(ctx, model.LabelSet{"alertname": "LatencySpike"})

	retry, err := n.Notify(ctx, &Alert{
		Alert: model.Alert{
			Labels:   model.LabelSet{"alertname": "LatencySpike", "severity": "critical"},
			StartsAt: time.Now(),
			EndsAt:   time.Now().Add(time.Hour),
		},
	})
	require.NoError(t, err)
	assert.False(t, retry)
	assert.Equal(t, "hanzo-zap", gotHeader)
	assert.Equal(t, "4", gotBody["version"])
	assert.Equal(t, "zap-gk", gotBody["groupKey"])
}

type notifierFunc func(context.Context, ...*Alert) (bool, error)

func (f notifierFunc) Notify(ctx context.Context, alerts ...*Alert) (bool, error) {
	return f(ctx, alerts...)
}
