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
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	commoncfg "github.com/prometheus/common/config"
	"github.com/prometheus/common/model"
)

const (
	// MinTimeout is the minimum timeout allowed for a notification flush.
	MinTimeout = 10 * time.Second
	// UserAgentHeader is sent on outbound alert HTTP requests.
	UserAgentHeader = "HanzoO11yAlerting/1.0"
)

// Key identifies an alert aggregation group.
type Key string

func (k Key) String() string { return string(k) }

// Hash returns the hex-encoded SHA-256 hash of the key.
func (k Key) Hash() string {
	sum := sha256.Sum256([]byte(k))
	return hex.EncodeToString(sum[:])
}

type ctxKey int

const (
	keyReceiverName ctxKey = iota + 1
	keyRepeatInterval
	keyGroupLabels
	keyGroupKey
	keyFiringAlerts
	keyResolvedAlerts
	keyNow
	keyMuteTimeIntervals
	keyActiveTimeIntervals
	keyRouteID
)

func WithReceiverName(ctx context.Context, rcv string) context.Context {
	return context.WithValue(ctx, keyReceiverName, rcv)
}

func ReceiverName(ctx context.Context) (string, bool) {
	v, ok := ctx.Value(keyReceiverName).(string)
	return v, ok
}

func WithGroupKey(ctx context.Context, s string) context.Context {
	return context.WithValue(ctx, keyGroupKey, Key(s))
}

func GroupKey(ctx context.Context) (string, bool) {
	v, ok := ctx.Value(keyGroupKey).(Key)
	return string(v), ok
}

func ExtractGroupKey(ctx context.Context) (Key, error) {
	v, ok := ctx.Value(keyGroupKey).(Key)
	if !ok {
		return "", errors.New("group key missing from context")
	}
	return v, nil
}

func WithGroupLabels(ctx context.Context, lset model.LabelSet) context.Context {
	return context.WithValue(ctx, keyGroupLabels, lset)
}

func GroupLabels(ctx context.Context) (model.LabelSet, bool) {
	v, ok := ctx.Value(keyGroupLabels).(model.LabelSet)
	return v, ok
}

func WithNow(ctx context.Context, t time.Time) context.Context {
	return context.WithValue(ctx, keyNow, t)
}

func Now(ctx context.Context) (time.Time, bool) {
	v, ok := ctx.Value(keyNow).(time.Time)
	return v, ok
}

func WithRepeatInterval(ctx context.Context, t time.Duration) context.Context {
	return context.WithValue(ctx, keyRepeatInterval, t)
}

func RepeatInterval(ctx context.Context) (time.Duration, bool) {
	v, ok := ctx.Value(keyRepeatInterval).(time.Duration)
	return v, ok
}

func WithMuteTimeIntervals(ctx context.Context, names []string) context.Context {
	return context.WithValue(ctx, keyMuteTimeIntervals, names)
}

func MuteTimeIntervals(ctx context.Context) ([]string, bool) {
	v, ok := ctx.Value(keyMuteTimeIntervals).([]string)
	return v, ok
}

func WithActiveTimeIntervals(ctx context.Context, names []string) context.Context {
	return context.WithValue(ctx, keyActiveTimeIntervals, names)
}

func ActiveTimeIntervals(ctx context.Context) ([]string, bool) {
	v, ok := ctx.Value(keyActiveTimeIntervals).([]string)
	return v, ok
}

func WithRouteID(ctx context.Context, id string) context.Context {
	return context.WithValue(ctx, keyRouteID, id)
}

func RouteID(ctx context.Context) (string, bool) {
	v, ok := ctx.Value(keyRouteID).(string)
	return v, ok
}

func WithFiringAlerts(ctx context.Context, alerts []uint64) context.Context {
	return context.WithValue(ctx, keyFiringAlerts, alerts)
}

func FiringAlerts(ctx context.Context) ([]uint64, bool) {
	v, ok := ctx.Value(keyFiringAlerts).([]uint64)
	return v, ok
}

func WithResolvedAlerts(ctx context.Context, alerts []uint64) context.Context {
	return context.WithValue(ctx, keyResolvedAlerts, alerts)
}

func ResolvedAlerts(ctx context.Context) ([]uint64, bool) {
	v, ok := ctx.Value(keyResolvedAlerts).([]uint64)
	return v, ok
}

// --- Notifier & Integration ---

// Notifier sends notifications for a batch of alerts.
// Returns retry=true when the failure may succeed on a subsequent attempt.
type Notifier interface {
	Notify(ctx context.Context, alerts ...*Alert) (bool, error)
}

// ResolvedSender reports whether a receiver wants resolved notifications.
type ResolvedSender interface {
	SendResolved() bool
}

// Integration wraps a Notifier with its receiver metadata.
type Integration struct {
	notifier Notifier
	rs       ResolvedSender
	name     string
	idx      int
	receiver string
}

func NewIntegration(n Notifier, rs ResolvedSender, name string, idx int, receiver string) Integration {
	return Integration{
		notifier: n,
		rs:       rs,
		name:     name,
		idx:      idx,
		receiver: receiver,
	}
}

func (i Integration) Notify(ctx context.Context, alerts ...*Alert) (bool, error) {
	return i.notifier.Notify(ctx, alerts...)
}

func (i Integration) SendResolved() bool {
	if i.rs == nil {
		return false
	}
	return i.rs.SendResolved()
}

func (i Integration) Name() string         { return i.name }
func (i Integration) Index() int           { return i.idx }
func (i Integration) ReceiverName() string { return i.receiver }

// --- NotificationLog interface ---

type NotificationLog interface {
	Log(r *ReceiverKey, gkey string, firing, resolved []uint64, expiry time.Duration) error
	Query(params ...NFLogQueryParam) ([]*NFLogEntry, error)
}

// --- Pipeline Stages ---

// Stage processes a slice of alerts and returns the remaining alerts for downstream stages.
type Stage interface {
	Exec(ctx context.Context, l *slog.Logger, alerts ...*Alert) (context.Context, []*Alert, error)
}

// RoutingStage maps receiver names to their execution stages.
type RoutingStage map[string]Stage

func (rs RoutingStage) Exec(ctx context.Context, l *slog.Logger, alerts ...*Alert) (context.Context, []*Alert, error) {
	receiver, ok := ReceiverName(ctx)
	if !ok {
		return ctx, nil, errors.New("receiver missing from context")
	}
	s, ok := rs[receiver]
	if !ok {
		return ctx, nil, fmt.Errorf("stage for receiver %q not found", receiver)
	}
	return s.Exec(ctx, l, alerts...)
}

// MultiStage runs stages sequentially, short-circuiting when alerts become empty or an error occurs.
type MultiStage []Stage

func (ms MultiStage) Exec(ctx context.Context, l *slog.Logger, alerts ...*Alert) (context.Context, []*Alert, error) {
	var err error
	for _, s := range ms {
		if s == nil {
			continue
		}
		if len(alerts) == 0 {
			return ctx, nil, nil
		}
		ctx, alerts, err = s.Exec(ctx, l, alerts...)
		if err != nil {
			return ctx, nil, err
		}
	}
	return ctx, alerts, nil
}

// FanoutStage executes all child stages concurrently and joins any errors.
type FanoutStage []Stage

func (fs FanoutStage) Exec(ctx context.Context, l *slog.Logger, alerts ...*Alert) (context.Context, []*Alert, error) {
	var (
		wg   sync.WaitGroup
		errs MultiError
	)
	for _, s := range fs {
		wg.Add(1)
		go func(st Stage) {
			defer wg.Done()
			if _, _, err := st.Exec(ctx, l, alerts...); err != nil {
				errs.Add(err)
			}
		}(s)
	}
	wg.Wait()
	if errs.Len() > 0 {
		return ctx, nil, &errs
	}
	return ctx, alerts, nil
}

// MuteStage filters out alerts muted by a Muter (inhibitor, silencer, maintenance).
type MuteStage struct {
	muter Muter
}

func NewMuteStage(m Muter) *MuteStage {
	return &MuteStage{muter: m}
}

func (ms *MuteStage) Exec(ctx context.Context, _ *slog.Logger, alerts ...*Alert) (context.Context, []*Alert, error) {
	if ms.muter == nil {
		return ctx, alerts, nil
	}
	filtered := make([]*Alert, 0, len(alerts))
	for _, a := range alerts {
		if !ms.muter.Mutes(ctx, a.Labels) {
			filtered = append(filtered, a)
		}
	}
	return ctx, filtered, nil
}

// TimeActiveStage drops alerts outside configured active_time_intervals.
type TimeActiveStage struct {
	intervener *Intervener
	marker     GroupMarker
}

func NewTimeActiveStage(in *Intervener, mk GroupMarker) *TimeActiveStage {
	return &TimeActiveStage{intervener: in, marker: mk}
}

func (s *TimeActiveStage) Exec(ctx context.Context, _ *slog.Logger, alerts ...*Alert) (context.Context, []*Alert, error) {
	names, ok := ActiveTimeIntervals(ctx)
	if !ok || len(names) == 0 || s.intervener == nil {
		return ctx, alerts, nil
	}
	now, ok := Now(ctx)
	if !ok {
		now = time.Now()
	}
	inActive, _, err := s.intervener.Mutes(names, now)
	if err != nil {
		return ctx, nil, err
	}
	routeID, _ := RouteID(ctx)
	gkey, _ := GroupKey(ctx)
	if !inActive {
		if s.marker != nil {
			s.marker.SetMuted(routeID, gkey, names)
		}
		return ctx, nil, nil
	}
	if s.marker != nil {
		s.marker.SetMuted(routeID, gkey, nil)
	}
	return ctx, alerts, nil
}

// TimeMuteStage drops alerts during configured mute_time_intervals.
type TimeMuteStage struct {
	intervener *Intervener
	marker     GroupMarker
}

func NewTimeMuteStage(in *Intervener, mk GroupMarker) *TimeMuteStage {
	return &TimeMuteStage{intervener: in, marker: mk}
}

func (s *TimeMuteStage) Exec(ctx context.Context, _ *slog.Logger, alerts ...*Alert) (context.Context, []*Alert, error) {
	names, ok := MuteTimeIntervals(ctx)
	if !ok || len(names) == 0 || s.intervener == nil {
		return ctx, alerts, nil
	}
	now, ok := Now(ctx)
	if !ok {
		now = time.Now()
	}
	muted, matched, err := s.intervener.Mutes(names, now)
	if err != nil {
		return ctx, nil, err
	}
	routeID, _ := RouteID(ctx)
	gkey, _ := GroupKey(ctx)
	if muted {
		if s.marker != nil {
			s.marker.SetMuted(routeID, gkey, matched)
		}
		return ctx, nil, nil
	}
	if s.marker != nil {
		s.marker.SetMuted(routeID, gkey, nil)
	}
	return ctx, alerts, nil
}

// WaitStage waits for an optional delay before notifying.
type WaitStage struct {
	wait func() time.Duration
}

func NewWaitStage(wait func() time.Duration) *WaitStage {
	return &WaitStage{wait: wait}
}

func (ws *WaitStage) Exec(ctx context.Context, _ *slog.Logger, alerts ...*Alert) (context.Context, []*Alert, error) {
	if ws.wait == nil {
		return ctx, alerts, nil
	}
	d := ws.wait()
	if d <= 0 {
		return ctx, alerts, nil
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-t.C:
		return ctx, alerts, nil
	case <-ctx.Done():
		return ctx, nil, ctx.Err()
	}
}

// DedupStage skips redundant notifications using NotificationLog and repeat_interval.
type DedupStage struct {
	rs    ResolvedSender
	nflog NotificationLog
	recv  *ReceiverKey
}

func NewDedupStage(rs ResolvedSender, l NotificationLog, recv *ReceiverKey) *DedupStage {
	return &DedupStage{rs: rs, nflog: l, recv: recv}
}

func (ds *DedupStage) Exec(ctx context.Context, _ *slog.Logger, alerts ...*Alert) (context.Context, []*Alert, error) {
	gkey, err := ExtractGroupKey(ctx)
	if err != nil {
		return ctx, nil, err
	}
	repeatInterval, ok := RepeatInterval(ctx)
	if !ok {
		return ctx, nil, errors.New("repeat interval missing from context")
	}
	now, ok := Now(ctx)
	if !ok {
		now = time.Now()
	}

	firingSet := make(map[uint64]struct{})
	resolvedSet := make(map[uint64]struct{})
	firing := make([]uint64, 0, len(alerts))
	resolved := make([]uint64, 0)
	for _, a := range alerts {
		fp := uint64(a.Fingerprint())
		if a.ResolvedAt(now) {
			resolvedSet[fp] = struct{}{}
			resolved = append(resolved, fp)
		} else {
			firingSet[fp] = struct{}{}
			firing = append(firing, fp)
		}
	}

	ctx = WithFiringAlerts(ctx, firing)
	ctx = WithResolvedAlerts(ctx, resolved)

	var entry *NFLogEntry
	if ds.nflog != nil {
		entries, err := ds.nflog.Query(QGroupKey(gkey.String()), QReceiver(ds.recv))
		if err != nil && !errors.Is(err, ErrNotFound) {
			return ctx, nil, err
		}
		if len(entries) > 0 {
			entry = entries[0]
		}
	}

	if !ds.needsUpdate(entry, firingSet, resolvedSet, repeatInterval, now) {
		return ctx, nil, nil
	}
	return ctx, alerts, nil
}

func (ds *DedupStage) needsUpdate(entry *NFLogEntry, firing, resolved map[uint64]struct{}, repeat time.Duration, now time.Time) bool {
	if entry == nil {
		// Never sent: send if there are firing alerts (or resolved if configured).
		if len(firing) > 0 {
			return true
		}
		return ds.rs != nil && ds.rs.SendResolved() && len(resolved) > 0
	}
	if !entry.IsFiringSubset(firing) {
		return true
	}
	if ds.rs != nil && ds.rs.SendResolved() && !entry.IsResolvedSubset(resolved) {
		return true
	}
	if len(firing) == 0 {
		return false
	}
	return entry.Timestamp.Add(repeat).Before(now)
}

// RetryStage invokes an Integration with exponential backoff on retryable errors.
type RetryStage struct {
	integration Integration
	groupName   string
}

func NewRetryStage(i Integration, groupName string) *RetryStage {
	return &RetryStage{integration: i, groupName: groupName}
}

func (rs *RetryStage) Exec(ctx context.Context, _ *slog.Logger, alerts ...*Alert) (context.Context, []*Alert, error) {
	sendAlerts := alerts
	if !rs.integration.SendResolved() {
		now, ok := Now(ctx)
		if !ok {
			now = time.Now()
		}
		firing := make([]*Alert, 0, len(alerts))
		for _, a := range alerts {
			if !a.ResolvedAt(now) {
				firing = append(firing, a)
			}
		}
		sendAlerts = firing
	}
	if len(sendAlerts) == 0 {
		return ctx, alerts, nil
	}

	backoff := 100 * time.Millisecond
	const maxBackoff = 5 * time.Second
	for {
		retry, err := rs.integration.Notify(ctx, sendAlerts...)
		if err == nil {
			return ctx, alerts, nil
		}
		if !retry {
			return ctx, nil, err
		}
		t := time.NewTimer(backoff)
		select {
		case <-ctx.Done():
			t.Stop()
			return ctx, nil, fmt.Errorf("%s/%s: %w (last error: %v)", rs.groupName, rs.integration.Name(), ctx.Err(), err)
		case <-t.C:
		}
		backoff *= 2
		if backoff > maxBackoff {
			backoff = maxBackoff
		}
	}
}

// SetNotifiesStage records successful notifications into NotificationLog.
type SetNotifiesStage struct {
	nflog NotificationLog
	recv  *ReceiverKey
}

func NewSetNotifiesStage(l NotificationLog, recv *ReceiverKey) *SetNotifiesStage {
	return &SetNotifiesStage{nflog: l, recv: recv}
}

func (s *SetNotifiesStage) Exec(ctx context.Context, _ *slog.Logger, alerts ...*Alert) (context.Context, []*Alert, error) {
	if s.nflog == nil {
		return ctx, alerts, nil
	}
	gkey, err := ExtractGroupKey(ctx)
	if err != nil {
		return ctx, nil, err
	}
	firing, _ := FiringAlerts(ctx)
	resolved, _ := ResolvedAlerts(ctx)
	if err := s.nflog.Log(s.recv, gkey.String(), firing, resolved, 0); err != nil {
		return ctx, nil, err
	}
	return ctx, alerts, nil
}

// --- HTTP, Templating, Retrier & Failure Reason Helpers ---

// Reason categorizes a notification delivery failure.
type Reason string

const (
	DefaultReason     Reason = "other"
	ClientErrorReason Reason = "clientError"
	ServerErrorReason Reason = "serverError"
)

// ErrorWithReason wraps a notification error with a failure Reason.
type ErrorWithReason struct {
	Err    error
	Reason Reason
}

func (e *ErrorWithReason) Error() string { return e.Err.Error() }
func (e *ErrorWithReason) Unwrap() error { return e.Err }

func NewErrorWithReason(reason Reason, err error) *ErrorWithReason {
	return &ErrorWithReason{Err: err, Reason: reason}
}

func GetFailureReasonFromStatusCode(statusCode int) Reason {
	if statusCode >= 400 && statusCode < 500 {
		return ClientErrorReason
	}
	if statusCode >= 500 && statusCode < 600 {
		return ServerErrorReason
	}
	return DefaultReason
}

// Retrier classifies HTTP status codes as success, retryable error, or permanent error.
type Retrier struct {
	RetryCodes        []int
	CustomDetailsFunc func(status int, body io.Reader) string
}

// Check returns (retry, err) for the given HTTP response status code and body.
func (r *Retrier) Check(statusCode int, body io.Reader) (bool, error) {
	if statusCode/100 == 2 {
		return false, nil
	}

	retry := statusCode/100 == 5 || slices.Contains(r.RetryCodes, statusCode)

	var details string
	if r.CustomDetailsFunc != nil {
		details = r.CustomDetailsFunc(statusCode, body)
	} else if body != nil {
		b, err := io.ReadAll(io.LimitReader(body, 1024))
		if err == nil {
			details = strings.TrimSpace(string(b))
		}
	}

	if details != "" {
		return retry, fmt.Errorf("unexpected status code %d: %s", statusCode, details)
	}
	return retry, fmt.Errorf("unexpected status code %d", statusCode)
}

// NewClient creates an *http.Client from HTTPClientConfig without gRPC/OTLP tracing dependencies.
func NewClient(cfg commoncfg.HTTPClientConfig, name string, opts ...commoncfg.HTTPClientOption) (*http.Client, error) {
	return commoncfg.NewClientFromConfig(cfg, name, opts...)
}

// PostJSON sends an HTTP POST with JSON Content-Type and standard User-Agent header.
func PostJSON(ctx context.Context, client *http.Client, targetURL string, body io.Reader) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, targetURL, body)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("User-Agent", UserAgentHeader)
	return client.Do(req)
}

// Drain reads and closes an HTTP response body so connections can be reused.
func Drain(resp *http.Response) {
	if resp == nil || resp.Body == nil {
		return
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	_ = resp.Body.Close()
}

// RedactURL strips URL details from *url.Error so secret webhook URLs are never leaked in logs/errors.
func RedactURL(err error) error {
	var urlErr *url.Error
	if errors.As(err, &urlErr) {
		urlErr.URL = "<redacted>"
	}
	return err
}

// GetTemplateData builds TemplateData from context receiver/group labels and alerts.
func GetTemplateData(ctx context.Context, tmpl *Template, alerts []*Alert, logger *slog.Logger) *TemplateData {
	recv, ok := ReceiverName(ctx)
	if !ok && logger != nil {
		logger.ErrorContext(ctx, "missing receiver name in context")
	}
	groupLabels, ok := GroupLabels(ctx)
	if !ok && logger != nil {
		logger.ErrorContext(ctx, "missing group labels in context")
	}
	return tmpl.Data(recv, groupLabels, alerts...)
}

// TmplText returns a helper that renders text templates and captures the first error into err.
func TmplText(tmpl *Template, data *TemplateData, err *error) func(string) string {
	return func(name string) (s string) {
		if *err != nil {
			return ""
		}
		s, *err = tmpl.ExecuteTextString(name, data)
		return s
	}
}

// TruncateInRunes truncates s to at most n runes, appending "..." if truncated.
func TruncateInRunes(s string, n int) (string, bool) {
	if utf8.RuneCountInString(s) <= n {
		return s, false
	}
	if n <= 3 {
		runes := []rune(s)
		return string(runes[:n]), true
	}
	runes := []rune(s)
	return string(runes[:n-3]) + "...", true
}

// --- Built-in lightweight pure-Go notifiers for Telegram, Discord, Mattermost, ZAP ---

// NewTelegramNotifier creates a pure-Go Telegram Bot API notifier.
func NewTelegramNotifier(c *TelegramConfig, t *Template, l *slog.Logger) (Notifier, error) {
	hc := commoncfg.DefaultHTTPClientConfig
	if c.HTTPConfig != nil {
		hc = *c.HTTPConfig
	}
	client, err := NewClient(hc, "telegram")
	if err != nil {
		return nil, err
	}
	return &telegramNotifier{conf: c, tmpl: t, logger: l, client: client, retrier: &Retrier{RetryCodes: []int{http.StatusTooManyRequests}}}, nil
}

type telegramNotifier struct {
	conf    *TelegramConfig
	tmpl    *Template
	logger  *slog.Logger
	client  *http.Client
	retrier *Retrier
}

func (n *telegramNotifier) Notify(ctx context.Context, alerts ...*Alert) (bool, error) {
	data := GetTemplateData(ctx, n.tmpl, alerts, n.logger)
	var tmplErr error
	tmpl := TmplText(n.tmpl, data, &tmplErr)

	msg := tmpl(n.conf.Message)
	if tmplErr != nil {
		return false, tmplErr
	}
	token := string(n.conf.BotToken)
	if token == "" && n.conf.BotTokenFile != "" {
		b, err := os.ReadFile(n.conf.BotTokenFile)
		if err != nil {
			return false, err
		}
		token = strings.TrimSpace(string(b))
	}
	baseURL := "https://api.telegram.org"
	if n.conf.APIUrl != nil && n.conf.APIUrl.URL != nil {
		baseURL = strings.TrimRight(n.conf.APIUrl.String(), "/")
	}
	endpoint := fmt.Sprintf("%s/bot%s/sendMessage", baseURL, token)

	payload := map[string]any{
		"chat_id":              n.conf.ChatID,
		"text":                 msg,
		"parse_mode":           n.conf.ParseMode,
		"disable_notification": n.conf.DisableNotifications,
	}
	if n.conf.MessageThreadID != 0 {
		payload["message_thread_id"] = n.conf.MessageThreadID
	}
	var buf bytes.Buffer
	if err := json.NewEncoder(&buf).Encode(payload); err != nil {
		return false, err
	}
	resp, err := PostJSON(ctx, n.client, endpoint, &buf)
	if err != nil {
		return true, RedactURL(err)
	}
	defer Drain(resp)
	return n.retrier.Check(resp.StatusCode, resp.Body)
}

// NewDiscordNotifier creates a pure-Go Discord webhook notifier.
func NewDiscordNotifier(c *DiscordConfig, t *Template, l *slog.Logger) (Notifier, error) {
	hc := commoncfg.DefaultHTTPClientConfig
	if c.HTTPConfig != nil {
		hc = *c.HTTPConfig
	}
	client, err := NewClient(hc, "discord")
	if err != nil {
		return nil, err
	}
	return &discordNotifier{conf: c, tmpl: t, logger: l, client: client, retrier: &Retrier{RetryCodes: []int{http.StatusTooManyRequests}}}, nil
}

type discordNotifier struct {
	conf    *DiscordConfig
	tmpl    *Template
	logger  *slog.Logger
	client  *http.Client
	retrier *Retrier
}

func (n *discordNotifier) Notify(ctx context.Context, alerts ...*Alert) (bool, error) {
	data := GetTemplateData(ctx, n.tmpl, alerts, n.logger)
	var tmplErr error
	tmpl := TmplText(n.tmpl, data, &tmplErr)

	title := tmpl(n.conf.Title)
	message := tmpl(n.conf.Message)
	content := tmpl(n.conf.Content)
	if tmplErr != nil {
		return false, tmplErr
	}

	target := ""
	if n.conf.WebhookURL != nil {
		target = n.conf.WebhookURL.String()
	} else if n.conf.WebhookURLFile != "" {
		b, err := os.ReadFile(n.conf.WebhookURLFile)
		if err != nil {
			return false, err
		}
		target = strings.TrimSpace(string(b))
	}

	color := 0x36a64f // green
	if Alerts(alerts...).Status() == model.AlertFiring {
		color = 0x992d22 // red
	}
	payload := map[string]any{
		"content": content,
		"embeds": []map[string]any{{
			"title":       title,
			"description": message,
			"color":       color,
		}},
	}
	var buf bytes.Buffer
	if err := json.NewEncoder(&buf).Encode(payload); err != nil {
		return false, err
	}
	resp, err := PostJSON(ctx, n.client, target, &buf)
	if err != nil {
		return true, RedactURL(err)
	}
	defer Drain(resp)
	return n.retrier.Check(resp.StatusCode, resp.Body)
}

// NewZAPNotifier creates a pure-Go Hanzo ZAP alert dispatch notifier.
func NewZAPNotifier(c *ZAPConfig, t *Template, l *slog.Logger) (Notifier, error) {
	hc := commoncfg.DefaultHTTPClientConfig
	if c.HTTPConfig != nil {
		hc = *c.HTTPConfig
	}
	client, err := NewClient(hc, "zap")
	if err != nil {
		return nil, err
	}
	return &zapNotifier{conf: c, tmpl: t, logger: l, client: client, retrier: &Retrier{}}, nil
}

type zapNotifier struct {
	conf    *ZAPConfig
	tmpl    *Template
	logger  *slog.Logger
	client  *http.Client
	retrier *Retrier
}

func (n *zapNotifier) Notify(ctx context.Context, alerts ...*Alert) (bool, error) {
	data := GetTemplateData(ctx, n.tmpl, alerts, n.logger)
	gkey, _ := GroupKey(ctx)
	var tmplErr error
	tmpl := TmplText(n.tmpl, data, &tmplErr)
	endpoint := tmpl(string(n.conf.Endpoint))
	if tmplErr != nil {
		return false, tmplErr
	}
	if endpoint == "" {
		return false, errors.New("zap endpoint is empty")
	}

	if n.conf.Timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, n.conf.Timeout)
		defer cancel()
	}

	payload := struct {
		*TemplateData
		Version  string `json:"version"`
		GroupKey string `json:"groupKey"`
	}{
		TemplateData: data,
		Version:      "4",
		GroupKey:     gkey,
	}
	var buf bytes.Buffer
	if err := json.NewEncoder(&buf).Encode(payload); err != nil {
		return false, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, &buf)
	if err != nil {
		return false, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("User-Agent", UserAgentHeader)
	for k, v := range n.conf.Headers {
		req.Header.Set(k, tmpl(v))
	}
	resp, err := n.client.Do(req)
	if err != nil {
		return true, RedactURL(err)
	}
	defer Drain(resp)
	return n.retrier.Check(resp.StatusCode, resp.Body)
}
