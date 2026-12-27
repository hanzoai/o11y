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
	"fmt"
	"net/http"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/go-openapi/strfmt"
	"github.com/prometheus/common/model"
	"hanzo.ai/o11y/pkg/alerting/models"
)

// State represents serializable alerting state (silences, nflog) persisted to a StateStore.
type State interface {
	MarshalBinary() ([]byte, error)
}

// Alert extends model.Alert with internal update and timeout metadata.
type Alert struct {
	model.Alert

	UpdatedAt   time.Time `json:"updatedAt,omitempty"`
	Timeout     bool      `json:"-"`
	WasFiring   bool      `json:"-"`
	WasResolved bool      `json:"-"`
}

// ResolvedAt reports whether the alert is resolved at timestamp ts.
func (a *Alert) ResolvedAt(ts time.Time) bool {
	if a.EndsAt.IsZero() {
		return false
	}
	return !a.EndsAt.After(ts)
}

// Resolved reports whether the alert is resolved at the current time.
func (a *Alert) Resolved() bool {
	return a.ResolvedAt(time.Now())
}

// Merge merges a newer alert into a, returning the combined alert.
func (a *Alert) Merge(o *Alert) *Alert {
	res := *o
	if o.UpdatedAt.Before(a.UpdatedAt) {
		res = *a
		if !o.StartsAt.IsZero() && (res.StartsAt.IsZero() || o.StartsAt.Before(res.StartsAt)) {
			res.StartsAt = o.StartsAt
		}
		return &res
	}
	if !a.StartsAt.IsZero() && (o.StartsAt.IsZero() || a.StartsAt.Before(o.StartsAt)) {
		res.StartsAt = a.StartsAt
	}
	return &res
}

// AlertSlice is a sortable slice of alerts.
type AlertSlice []*Alert

func (as AlertSlice) Len() int      { return len(as) }
func (as AlertSlice) Swap(i, j int) { as[i], as[j] = as[j], as[i] }
func (as AlertSlice) Less(i, j int) bool {
	if as[i].Labels.Before(as[j].Labels) {
		return true
	}
	if as[j].Labels.Before(as[i].Labels) {
		return false
	}
	if as[i].StartsAt.Before(as[j].StartsAt) {
		return true
	}
	if as[i].StartsAt.After(as[j].StartsAt) {
		return false
	}
	if as[i].EndsAt.Before(as[j].EndsAt) {
		return true
	}
	if as[i].EndsAt.After(as[j].EndsAt) {
		return false
	}
	return as[i].Fingerprint() < as[j].Fingerprint()
}

// Alerts converts variadic alerts to an AlertSlice.
func Alerts(alerts ...*Alert) AlertSlice {
	return AlertSlice(alerts)
}

// Status returns AlertFiring if any alert in the slice is firing, otherwise AlertResolved.
func (as AlertSlice) Status() model.AlertStatus {
	for _, a := range as {
		if !a.Resolved() {
			return model.AlertFiring
		}
	}
	return model.AlertResolved
}

// AlertState is the processing/suppression state of an alert.
type AlertState string

const (
	AlertStateUnprocessed AlertState = "unprocessed"
	AlertStateActive      AlertState = "active"
	AlertStateSuppressed  AlertState = "suppressed"
)

// AlertStatus tracks why an alert is active or suppressed.
type AlertStatus struct {
	State       AlertState `json:"state"`
	SilencedBy  []string   `json:"silencedBy"`
	InhibitedBy []string   `json:"inhibitedBy"`
	MutedBy     []string   `json:"mutedBy,omitempty"`
}

// Muter reports whether an alert matching lset is currently suppressed.
type Muter interface {
	Mutes(ctx context.Context, lset model.LabelSet) bool
}

// MultiError aggregates multiple errors.
type MultiError struct {
	mtx    sync.Mutex
	Errors []error
}

func (e *MultiError) Add(err error) {
	if err == nil {
		return
	}
	e.mtx.Lock()
	e.Errors = append(e.Errors, err)
	e.mtx.Unlock()
}

func (e *MultiError) Len() int {
	e.mtx.Lock()
	defer e.mtx.Unlock()
	return len(e.Errors)
}

func (e *MultiError) Error() string {
	e.mtx.Lock()
	defer e.mtx.Unlock()
	if len(e.Errors) == 0 {
		return ""
	}
	parts := make([]string, len(e.Errors))
	for i, err := range e.Errors {
		parts[i] = err.Error()
	}
	return strings.Join(parts, "; ")
}

// AlertMarker tracks active/silenced/inhibited status per alert fingerprint.
type AlertMarker interface {
	SetActiveOrSilenced(alert model.Fingerprint, version int, activeIDs, pendingIDs []string)
	SetInhibited(alert model.Fingerprint, ids ...string)
	Status(alert model.Fingerprint) AlertStatus
	Delete(alerts ...model.Fingerprint)
	Silenced(alert model.Fingerprint) (activeIDs, pendingIDs []string, version int, silenced bool)
	Inhibited(alert model.Fingerprint) ([]string, bool)
}

// GroupMarker tracks muted time intervals per route+groupKey.
type GroupMarker interface {
	SetMuted(routeID, groupKey string, timeIntervalNames []string)
	Muted(routeID, groupKey string) ([]string, bool)
	DeleteByGroupKey(routeID, groupKey string)
}

// Marker combines alert-level and group-level status tracking.
type Marker interface {
	AlertMarker
	GroupMarker
}

type alertMarkerState struct {
	status         AlertStatus
	silenceVersion int
	pendingIDs     []string
}

// MemMarker is an in-memory, race-safe Marker implementation.
type MemMarker struct {
	mtx    sync.RWMutex
	alerts map[model.Fingerprint]*alertMarkerState
	muted  map[string]map[string][]string // routeID -> groupKey -> interval names
}

// NewMarker creates a new in-memory Marker.
func NewMarker() *MemMarker {
	return &MemMarker{
		alerts: make(map[model.Fingerprint]*alertMarkerState),
		muted:  make(map[string]map[string][]string),
	}
}

func (m *MemMarker) SetActiveOrSilenced(alert model.Fingerprint, version int, activeIDs, pendingIDs []string) {
	m.mtx.Lock()
	defer m.mtx.Unlock()

	s, ok := m.alerts[alert]
	if !ok {
		s = &alertMarkerState{
			status: AlertStatus{
				State:       AlertStateActive,
				SilencedBy:  []string{},
				InhibitedBy: []string{},
			},
		}
		m.alerts[alert] = s
	}

	s.silenceVersion = version
	s.status.SilencedBy = slices.Clone(activeIDs)
	if s.status.SilencedBy == nil {
		s.status.SilencedBy = []string{}
	}
	s.pendingIDs = slices.Clone(pendingIDs)
	m.updateStateLocked(s)
}

func (m *MemMarker) SetInhibited(alert model.Fingerprint, ids ...string) {
	m.mtx.Lock()
	defer m.mtx.Unlock()

	s, ok := m.alerts[alert]
	if !ok {
		if len(ids) == 0 {
			return
		}
		s = &alertMarkerState{
			status: AlertStatus{
				State:       AlertStateActive,
				SilencedBy:  []string{},
				InhibitedBy: []string{},
			},
		}
		m.alerts[alert] = s
	}

	s.status.InhibitedBy = slices.Clone(ids)
	if s.status.InhibitedBy == nil {
		s.status.InhibitedBy = []string{}
	}
	m.updateStateLocked(s)
}

func (m *MemMarker) updateStateLocked(s *alertMarkerState) {
	if len(s.status.SilencedBy) > 0 || len(s.status.InhibitedBy) > 0 {
		s.status.State = AlertStateSuppressed
	} else {
		s.status.State = AlertStateActive
	}
}

func (m *MemMarker) Status(alert model.Fingerprint) AlertStatus {
	m.mtx.RLock()
	defer m.mtx.RUnlock()

	s, ok := m.alerts[alert]
	if !ok {
		return AlertStatus{
			State:       AlertStateUnprocessed,
			SilencedBy:  []string{},
			InhibitedBy: []string{},
		}
	}
	return AlertStatus{
		State:       s.status.State,
		SilencedBy:  slices.Clone(s.status.SilencedBy),
		InhibitedBy: slices.Clone(s.status.InhibitedBy),
		MutedBy:     slices.Clone(s.status.MutedBy),
	}
}

func (m *MemMarker) Silenced(alert model.Fingerprint) ([]string, []string, int, bool) {
	m.mtx.RLock()
	defer m.mtx.RUnlock()

	s, ok := m.alerts[alert]
	if !ok {
		return nil, nil, 0, false
	}
	return slices.Clone(s.status.SilencedBy), slices.Clone(s.pendingIDs), s.silenceVersion, len(s.status.SilencedBy) > 0
}

func (m *MemMarker) Inhibited(alert model.Fingerprint) ([]string, bool) {
	m.mtx.RLock()
	defer m.mtx.RUnlock()

	s, ok := m.alerts[alert]
	if !ok {
		return nil, false
	}
	return slices.Clone(s.status.InhibitedBy), len(s.status.InhibitedBy) > 0
}

func (m *MemMarker) Delete(alerts ...model.Fingerprint) {
	m.mtx.Lock()
	defer m.mtx.Unlock()
	for _, fp := range alerts {
		delete(m.alerts, fp)
	}
}

func (m *MemMarker) SetMuted(routeID, groupKey string, timeIntervalNames []string) {
	m.mtx.Lock()
	defer m.mtx.Unlock()
	if len(timeIntervalNames) == 0 {
		if byRoute, ok := m.muted[routeID]; ok {
			delete(byRoute, groupKey)
			if len(byRoute) == 0 {
				delete(m.muted, routeID)
			}
		}
		return
	}
	byRoute, ok := m.muted[routeID]
	if !ok {
		byRoute = make(map[string][]string)
		m.muted[routeID] = byRoute
	}
	byRoute[groupKey] = slices.Clone(timeIntervalNames)
}

func (m *MemMarker) Muted(routeID, groupKey string) ([]string, bool) {
	m.mtx.RLock()
	defer m.mtx.RUnlock()
	byRoute, ok := m.muted[routeID]
	if !ok {
		return nil, false
	}
	names, ok := byRoute[groupKey]
	if !ok || len(names) == 0 {
		return nil, false
	}
	return slices.Clone(names), true
}

func (m *MemMarker) DeleteByGroupKey(routeID, groupKey string) {
	m.mtx.Lock()
	defer m.mtx.Unlock()
	if byRoute, ok := m.muted[routeID]; ok {
		delete(byRoute, groupKey)
		if len(byRoute) == 0 {
			delete(m.muted, routeID)
		}
	}
}

// --- API v2 wire types (exact Alertmanager v2 JSON schema) ---

type (
	LabelSet       = models.LabelSet
	APIAlert       = models.Alert
	PostableAlert  = models.PostableAlert
	PostableAlerts = models.PostableAlerts
	APIReceiver    = models.Receiver
	APIAlertStatus = models.AlertStatus
	GettableAlert  = models.GettableAlert
	GettableAlerts = models.GettableAlerts
)

// GetAlertsParams holds query parameters for GET /alerts.
type GetAlertsParams struct {
	HTTPRequest *http.Request
	Active      *bool
	Filter      []string
	Inhibited   *bool
	Receiver    *string
	Silenced    *bool
	Unprocessed *bool
}

// NewGetAlertsParams returns GetAlertsParams with Alertmanager v2 defaults (all true).
func NewGetAlertsParams() GetAlertsParams {
	t := func() *bool { b := true; return &b }
	return GetAlertsParams{
		Active:      t(),
		Silenced:    t(),
		Inhibited:   t(),
		Unprocessed: t(),
	}
}

// BindRequest parses standard Alertmanager v2 GET /alerts query parameters from req.
func (p *GetAlertsParams) BindRequest(req *http.Request) error {
	p.HTTPRequest = req
	if req == nil || req.URL == nil {
		return nil
	}
	q := req.URL.Query()
	parseBool := func(key string, dst **bool) error {
		if vals, ok := q[key]; ok && len(vals) > 0 && vals[0] != "" {
			b, err := strconv.ParseBool(vals[0])
			if err != nil {
				return fmt.Errorf("invalid %s query param %q: %w", key, vals[0], err)
			}
			*dst = &b
		}
		return nil
	}
	if err := parseBool("active", &p.Active); err != nil {
		return err
	}
	if err := parseBool("silenced", &p.Silenced); err != nil {
		return err
	}
	if err := parseBool("inhibited", &p.Inhibited); err != nil {
		return err
	}
	if err := parseBool("unprocessed", &p.Unprocessed); err != nil {
		return err
	}
	if filters, ok := q["filter"]; ok {
		p.Filter = append([]string(nil), filters...)
	}
	if rcv := q.Get("receiver"); rcv != "" {
		p.Receiver = &rcv
	}
	return nil
}

// APILabelSetToModelLabelSet converts a wire LabelSet to a Prometheus model.LabelSet.
func APILabelSetToModelLabelSet(in LabelSet) model.LabelSet {
	out := make(model.LabelSet, len(in))
	for k, v := range in {
		out[model.LabelName(k)] = model.LabelValue(v)
	}
	return out
}

// ModelLabelSetToAPILabelSet converts a Prometheus model.LabelSet to a wire LabelSet.
func ModelLabelSetToAPILabelSet(in model.LabelSet) LabelSet {
	out := make(LabelSet, len(in))
	for k, v := range in {
		out[string(k)] = string(v)
	}
	return out
}

// OpenAPIAlertsToAlerts converts wire PostableAlerts to internal *Alert values.
func OpenAPIAlertsToAlerts(_ context.Context, postableAlerts PostableAlerts) []*Alert {
	alerts := make([]*Alert, 0, len(postableAlerts))
	for _, a := range postableAlerts {
		if a == nil {
			continue
		}
		alerts = append(alerts, &Alert{
			Alert: model.Alert{
				Labels:       APILabelSetToModelLabelSet(a.Labels),
				Annotations:  APILabelSetToModelLabelSet(a.Annotations),
				StartsAt:     time.Time(a.StartsAt),
				EndsAt:       time.Time(a.EndsAt),
				GeneratorURL: string(a.GeneratorURL),
			},
		})
	}
	return alerts
}

// AlertToOpenAPIAlert converts an internal *Alert and its status into a wire *GettableAlert.
func AlertToOpenAPIAlert(alert *Alert, status AlertStatus, receivers []string, mutedBy []string) *GettableAlert {
	startsAt := strfmt.DateTime(alert.StartsAt)
	endsAt := strfmt.DateTime(alert.EndsAt)
	updatedAt := strfmt.DateTime(alert.UpdatedAt)
	fp := alert.Fingerprint().String()

	state := string(status.State)
	if len(mutedBy) > 0 {
		state = string(AlertStateSuppressed)
	}

	silencedBy := status.SilencedBy
	if silencedBy == nil {
		silencedBy = []string{}
	}
	inhibitedBy := status.InhibitedBy
	if inhibitedBy == nil {
		inhibitedBy = []string{}
	}
	if mutedBy == nil {
		mutedBy = []string{}
	}
	sort.Strings(silencedBy)
	sort.Strings(inhibitedBy)
	sort.Strings(mutedBy)

	apiReceivers := make([]*APIReceiver, len(receivers))
	for i, r := range receivers {
		name := r
		apiReceivers[i] = &APIReceiver{Name: &name}
	}

	return &GettableAlert{
		Alert: APIAlert{
			GeneratorURL: strfmt.URI(alert.GeneratorURL),
			Labels:       ModelLabelSetToAPILabelSet(alert.Labels),
		},
		Annotations: ModelLabelSetToAPILabelSet(alert.Annotations),
		StartsAt:    &startsAt,
		EndsAt:      &endsAt,
		UpdatedAt:   &updatedAt,
		Fingerprint: &fp,
		Receivers:   apiReceivers,
		Status: &APIAlertStatus{
			State:       &state,
			SilencedBy:  silencedBy,
			InhibitedBy: inhibitedBy,
			MutedBy:     mutedBy,
		},
	}
}
