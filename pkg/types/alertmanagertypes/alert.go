package alertmanagertypes

import (
	"context"
	"fmt"
	"net/http"
	"regexp"
	"sort"
	"time"

	"github.com/prometheus/common/model"
	"hanzo.ai/o11y/pkg/alerting"
	"hanzo.ai/o11y/pkg/errors"
)

type (
	// AlertModel is the core wire alert representation.
	AlertModel = alerting.APIAlert

	// Alert is the internal alert representation.
	Alert = alerting.Alert

	AlertSlice = alerting.AlertSlice

	PostableAlert = alerting.PostableAlert

	PostableAlerts = alerting.PostableAlerts

	// GettableAlert is the wire alert returned by GET /alerts.
	GettableAlert = alerting.GettableAlert

	// GettableAlerts is a slice of GettableAlert.
	GettableAlerts = alerting.GettableAlerts

	// GetAlertsParams holds GET /alerts query filters.
	GetAlertsParams = alerting.GetAlertsParams

	// InhibitRule suppresses target alerts while matching source alerts are active.
	InhibitRule = alerting.InhibitRule

	// Matchers is a slice of label matchers.
	Matchers = alerting.Matchers
)

const (
	NoDataLabel = model.LabelName("nodata")
)

type DeprecatedGettableAlert struct {
	*model.Alert
	Status      alerting.AlertStatus `json:"status"`
	Receivers   []string             `json:"receivers"`
	Fingerprint string               `json:"fingerprint"`
}

type DeprecatedGettableAlerts = []*DeprecatedGettableAlert

// GettableAlertsParams holds query parameters for GET /alerts.
type GettableAlertsParams struct {
	alerting.GetAlertsParams
	RawQuery string
}

func NewDeprecatedGettableAlertsFromGettableAlerts(gettableAlerts GettableAlerts) DeprecatedGettableAlerts {
	deprecatedGettableAlerts := make(DeprecatedGettableAlerts, 0, len(gettableAlerts))

	for _, gettableAlert := range gettableAlerts {
		receivers := make([]string, 0, len(gettableAlert.Receivers))
		for _, receiver := range gettableAlert.Receivers {
			receivers = append(receivers, *receiver.Name)
		}

		deprecatedGettableAlerts = append(deprecatedGettableAlerts, &DeprecatedGettableAlert{
			Alert: &model.Alert{
				Labels:       alerting.APILabelSetToModelLabelSet(gettableAlert.Labels),
				Annotations:  alerting.APILabelSetToModelLabelSet(gettableAlert.Annotations),
				StartsAt:     time.Time(*gettableAlert.StartsAt),
				EndsAt:       time.Time(*gettableAlert.EndsAt),
				GeneratorURL: string(gettableAlert.GeneratorURL),
			},
			Status: alerting.AlertStatus{
				State:       alerting.AlertState(*gettableAlert.Status.State),
				SilencedBy:  gettableAlert.Status.SilencedBy,
				InhibitedBy: gettableAlert.Status.InhibitedBy,
			},
			Fingerprint: *gettableAlert.Fingerprint,
			Receivers:   receivers,
		})
	}

	return deprecatedGettableAlerts
}

// Converts a slice of PostableAlert to a slice of Alert.
func NewAlertsFromPostableAlerts(ctx context.Context, postableAlerts PostableAlerts, resolveTimeout time.Duration, now time.Time) ([]*alerting.Alert, []error) {
	alerts := alerting.OpenAPIAlertsToAlerts(ctx, postableAlerts)

	for _, alert := range alerts {
		alert.UpdatedAt = now

		// Ensure StartsAt is set.
		if alert.StartsAt.IsZero() {
			if alert.EndsAt.IsZero() {
				alert.StartsAt = now
			} else {
				alert.StartsAt = alert.EndsAt
			}
		}
		// If no end time is defined, set a timeout after which an alert
		// is marked resolved if it is not updated.
		if alert.EndsAt.IsZero() {
			alert.Timeout = true
			alert.EndsAt = now.Add(resolveTimeout)
		}
	}

	// Make a best effort to insert all alerts that are valid.
	validAlerts := make([]*alerting.Alert, 0, len(alerts))
	var errs []error
	for _, a := range alerts {
		for k, v := range a.Labels {
			if string(v) == "" {
				delete(a.Labels, k)
			}
		}

		if err := a.Validate(); err != nil {
			errs = append(errs, err)
			continue
		}

		validAlerts = append(validAlerts, a)
	}

	return validAlerts, errs
}

func NewTestAlert(receiver *Receiver, startsAt time.Time, updatedAt time.Time) *Alert {
	return &Alert{
		Alert: model.Alert{
			StartsAt: startsAt,
			Labels: model.LabelSet{
				"alertname": model.LabelValue(fmt.Sprintf("Test Alert (%s)", receiver.Name)),
				"severity":  "critical",
			},
			Annotations: model.LabelSet{
				"description": "Test alert fired from O11y",
				"summary":     "Test alert fired from O11y",
				"message":     "Test alert fired from O11y",
			},
		},
		UpdatedAt: updatedAt,
	}
}

func NewGettableAlertsParams(req *http.Request) (GettableAlertsParams, error) {
	params := alerting.NewGetAlertsParams()
	err := (&params).BindRequest(req)
	if err != nil {
		return GettableAlertsParams{}, err
	}

	return GettableAlertsParams{
		GetAlertsParams: params,
		RawQuery:        req.URL.RawQuery,
	}, nil
}

func NewGettableAlertsFromAlertProvider(
	alerts alerting.AlertsProvider,
	cfg *Config,
	getAlertStatusFunc func(model.Fingerprint) alerting.AlertStatus,
	setAlertStatusFunc func(model.LabelSet),
	mutedByFunc func(model.LabelSet) []string,
	params GettableAlertsParams,
) (GettableAlerts, error) {
	res := GettableAlerts{}

	matchers, err := parseFilter(params.Filter)
	if err != nil {
		return nil, errors.Wrapf(err, errors.TypeInvalidInput, ErrCodeAlertmanagerConfigInvalid, "invalid filter")
	}

	var receiverFilter *regexp.Regexp
	if params.Receiver != nil {
		receiverFilter, err = regexp.Compile("^(?:" + *params.Receiver + ")$")
		if err != nil {
			return nil, errors.Wrapf(err, errors.TypeInvalidInput, ErrCodeAlertmanagerConfigInvalid, "failed to parse receiver param")
		}
	}

	iterator := alerts.GetPending()
	defer iterator.Close()

	alertFilter := alertFilter(getAlertStatusFunc, setAlertStatusFunc, matchers, *params.Silenced, *params.Inhibited, *params.Active)
	now := time.Now()

	for a := range iterator.Next() {
		if err = iterator.Err(); err != nil {
			break
		}
		if a == nil {
			break
		}
		alertData := a.Data
		if alertData == nil {
			continue
		}

		routes := alerting.NewDispatchRoute(cfg.alertmanagerConfig.Route, nil).Match(alertData.Labels)
		receivers := make([]string, 0, len(routes))
		for _, r := range routes {
			receivers = append(receivers, r.RouteOpts.Receiver)
		}

		if receiverFilter != nil && !receiversMatchFilter(receivers, receiverFilter) {
			continue
		}

		if !alertFilter(alertData, now) {
			continue
		}

		alert := alerting.AlertToOpenAPIAlert(alertData, getAlertStatusFunc(alertData.Fingerprint()), receivers, mutedByFunc(alertData.Labels))

		res = append(res, alert)
	}

	sort.Slice(res, func(i, j int) bool {
		return *res[i].Fingerprint < *res[j].Fingerprint
	})

	return res, nil
}

func alertFilter(
	getAlertStatusFunc func(model.Fingerprint) alerting.AlertStatus,
	setAlertStatusFunc func(model.LabelSet),
	matchers []*alerting.Matcher,
	silenced bool,
	inhibited bool,
	active bool,
) func(a *alerting.Alert, now time.Time) bool {
	return func(a *alerting.Alert, now time.Time) bool {
		if !a.EndsAt.IsZero() && a.EndsAt.Before(now) {
			return false
		}

		// Set alert's current status based on its label set.
		setAlertStatusFunc(a.Labels)

		// Get alert's current status after seeing if it is suppressed.
		status := getAlertStatusFunc(a.Fingerprint())

		if !active && status.State == alerting.AlertStateActive {
			return false
		}

		if !silenced && len(status.SilencedBy) != 0 {
			return false
		}

		if !inhibited && len(status.InhibitedBy) != 0 {
			return false
		}

		return alertMatchesFilterLabels(&a.Alert, matchers)
	}
}

func parseFilter(filter []string) ([]*alerting.Matcher, error) {
	matchers := make([]*alerting.Matcher, 0, len(filter))
	for _, matcherString := range filter {
		matcher, err := alerting.ParseMatcher(matcherString)
		if err != nil {
			return nil, err
		}

		matchers = append(matchers, matcher)
	}
	return matchers, nil
}

func alertMatchesFilterLabels(a *model.Alert, matchers []*alerting.Matcher) bool {
	sms := make(map[string]string)
	for name, value := range a.Labels {
		sms[string(name)] = string(value)
	}

	return matchFilterLabels(matchers, sms)
}

func matchFilterLabels(matchers []*alerting.Matcher, sms map[string]string) bool {
	for _, m := range matchers {
		v, prs := sms[m.Name]
		switch m.Type {
		case alerting.MatchNotRegexp, alerting.MatchNotEqual:
			if m.Value == "" && prs {
				continue
			}
			if !m.Matches(v) {
				return false
			}
		default:
			if m.Value == "" && !prs {
				continue
			}
			if !m.Matches(v) {
				return false
			}
		}
	}

	return true
}

func receiversMatchFilter(receivers []string, filter *regexp.Regexp) bool {
	for _, r := range receivers {
		if filter.MatchString(r) {
			return true
		}
	}

	return false
}

func NoDataAlert(alert *alerting.Alert) bool {
	if _, ok := alert.Labels[NoDataLabel]; ok {
		return true
	} else {
		return false
	}
}
