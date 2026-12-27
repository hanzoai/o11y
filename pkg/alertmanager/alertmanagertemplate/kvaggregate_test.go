package alertmanagertemplate

import (
	"testing"

	"github.com/prometheus/common/model"
	"github.com/stretchr/testify/require"
	"hanzo.ai/o11y/pkg/alerting"
)

func TestAggregateKV(t *testing.T) {
	extractLabels := func(a *alerting.Alert) model.LabelSet { return a.Labels }

	testCases := []struct {
		name      string
		alerts    []*alerting.Alert
		extractFn func(*alerting.Alert) model.LabelSet
		expected  alerting.KV
	}{
		{
			name:      "empty alerts slice",
			alerts:    []*alerting.Alert{},
			extractFn: extractLabels,
			expected:  alerting.KV{},
		},
		{
			name: "single alert",
			alerts: []*alerting.Alert{
				{
					Alert: model.Alert{
						Labels: model.LabelSet{
							"env":     "production",
							"service": "backend",
						},
					},
				},
			},
			extractFn: extractLabels,
			expected: alerting.KV{
				"env":     "production",
				"service": "backend",
			},
		},
		{
			name: "varying values with duplicates deduped",
			alerts: []*alerting.Alert{
				{Alert: model.Alert{Labels: model.LabelSet{"env": "production", "service": "backend"}}},
				{Alert: model.Alert{Labels: model.LabelSet{"env": "production", "service": "api"}}},
				{Alert: model.Alert{Labels: model.LabelSet{"env": "production", "service": "frontend"}}},
				{Alert: model.Alert{Labels: model.LabelSet{"env": "production", "service": "api"}}},
			},
			extractFn: extractLabels,
			expected: alerting.KV{
				"env":     "production",
				"service": "backend, api, frontend",
			},
		},
		{
			name: "more than 5 unique values truncates to 5",
			alerts: []*alerting.Alert{
				{Alert: model.Alert{Labels: model.LabelSet{"service": "svc1"}}},
				{Alert: model.Alert{Labels: model.LabelSet{"service": "svc2"}}},
				{Alert: model.Alert{Labels: model.LabelSet{"service": "svc3"}}},
				{Alert: model.Alert{Labels: model.LabelSet{"service": "svc4"}}},
				{Alert: model.Alert{Labels: model.LabelSet{"service": "svc5"}}},
				{Alert: model.Alert{Labels: model.LabelSet{"service": "svc6"}}},
				{Alert: model.Alert{Labels: model.LabelSet{"service": "svc7"}}},
			},
			extractFn: extractLabels,
			expected: alerting.KV{
				"service": "svc1, svc2, svc3, svc4, svc5",
			},
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			result := aggregateKV(tc.alerts, tc.extractFn)
			require.Equal(t, tc.expected, result)
		})
	}
}

func TestExtractCommonKV(t *testing.T) {
	extractLabels := func(a *alerting.Alert) model.LabelSet { return a.Labels }
	extractAnnotations := func(a *alerting.Alert) model.LabelSet { return a.Annotations }

	testCases := []struct {
		name      string
		alerts    []*alerting.Alert
		extractFn func(*alerting.Alert) model.LabelSet
		expected  alerting.KV
	}{
		{
			name:      "empty alerts slice",
			alerts:    []*alerting.Alert{},
			extractFn: extractLabels,
			expected:  alerting.KV{},
		},
		{
			name: "single alert returns all labels",
			alerts: []*alerting.Alert{
				{Alert: model.Alert{Labels: model.LabelSet{"env": "prod", "service": "api"}}},
			},
			extractFn: extractLabels,
			expected:  alerting.KV{"env": "prod", "service": "api"},
		},
		{
			name: "multiple alerts with fully common labels",
			alerts: []*alerting.Alert{
				{Alert: model.Alert{Labels: model.LabelSet{"env": "prod", "region": "us-east"}}},
				{Alert: model.Alert{Labels: model.LabelSet{"env": "prod", "region": "us-east"}}},
			},
			extractFn: extractLabels,
			expected:  alerting.KV{"env": "prod", "region": "us-east"},
		},
		{
			name: "multiple alerts with partially common labels",
			alerts: []*alerting.Alert{
				{Alert: model.Alert{Labels: model.LabelSet{"env": "prod", "service": "api"}}},
				{Alert: model.Alert{Labels: model.LabelSet{"env": "prod", "service": "worker"}}},
			},
			extractFn: extractLabels,
			expected:  alerting.KV{"env": "prod"},
		},
		{
			name: "multiple alerts with no common labels",
			alerts: []*alerting.Alert{
				{Alert: model.Alert{Labels: model.LabelSet{"service": "api"}}},
				{Alert: model.Alert{Labels: model.LabelSet{"service": "worker"}}},
			},
			extractFn: extractLabels,
			expected:  alerting.KV{},
		},
		{
			name: "annotations extract common annotations",
			alerts: []*alerting.Alert{
				{Alert: model.Alert{Annotations: model.LabelSet{"summary": "high cpu", "runbook": "http://x"}}},
				{Alert: model.Alert{Annotations: model.LabelSet{"summary": "high cpu", "runbook": "http://y"}}},
			},
			extractFn: extractAnnotations,
			expected:  alerting.KV{"summary": "high cpu"},
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			result := extractCommonKV(tc.alerts, tc.extractFn)
			require.Equal(t, tc.expected, result)
		})
	}
}
