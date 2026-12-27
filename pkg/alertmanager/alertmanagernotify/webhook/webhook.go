// Copyright (c) 2026 O11y, Inc.
// Copyright 2019 Prometheus Team
// SPDX-License-Identifier: Apache-2.0

package webhook

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"os"
	"strings"

	commoncfg "github.com/prometheus/common/config"
	"hanzo.ai/o11y/pkg/alerting"
	"hanzo.ai/o11y/pkg/errors"
	"hanzo.ai/o11y/pkg/types/alertmanagertypes"
)

const (
	Integration = "webhook"
)

// Notifier implements a Notifier for generic webhooks.
type Notifier struct {
	conf      *alerting.WebhookConfig
	tmpl      *alerting.Template
	logger    *slog.Logger
	client    *http.Client
	retrier   *alerting.Retrier
	templater alertmanagertypes.Templater
}

// New returns a new Webhook.
func New(conf *alerting.WebhookConfig, t *alerting.Template, l *slog.Logger, templater alertmanagertypes.Templater, httpOpts ...commoncfg.HTTPClientOption) (*Notifier, error) {
	client, err := alerting.NewClient(*conf.HTTPConfig, Integration, httpOpts...)
	if err != nil {
		return nil, err
	}
	return &Notifier{
		conf:   conf,
		tmpl:   t,
		logger: l,
		client: client,
		// Webhooks are assumed to respond with 2xx response codes on a successful
		// request and 5xx response codes are assumed to be recoverable.
		retrier:   &alerting.Retrier{},
		templater: templater,
	}, nil
}

// Message defines the JSON object send to webhook endpoints.
type Message struct {
	*alerting.TemplateData

	// The protocol version.
	Version         string `json:"version"`
	GroupKey        string `json:"groupKey"`
	TruncatedAlerts uint64 `json:"truncatedAlerts"`
}

func truncateAlerts(maxAlerts uint64, alerts []*alerting.Alert) ([]*alerting.Alert, uint64) {
	if maxAlerts != 0 && uint64(len(alerts)) > maxAlerts {
		return alerts[:maxAlerts], uint64(len(alerts)) - maxAlerts
	}

	return alerts, 0
}

// Notify implements the Notifier interface.
func (n *Notifier) Notify(ctx context.Context, alerts ...*alerting.Alert) (bool, error) {
	alerts, numTruncated := truncateAlerts(n.conf.MaxAlerts, alerts)
	data := alerting.GetTemplateData(ctx, n.tmpl, alerts, n.logger)

	groupKey, err := alerting.ExtractGroupKey(ctx)
	if err != nil {
		return false, err
	}

	logger := n.logger.With(slog.Any("group_key", groupKey))
	logger.DebugContext(ctx, "extracted group key")

	msg := &Message{
		Version:         "4",
		TemplateData:    data,
		GroupKey:        groupKey.String(),
		TruncatedAlerts: numTruncated,
	}

	var buf bytes.Buffer
	if err := json.NewEncoder(&buf).Encode(msg); err != nil {
		return false, err
	}

	var url string
	var tmplErr error
	tmpl := alerting.TmplText(n.tmpl, data, &tmplErr)

	if n.conf.URL != "" {
		url = tmpl(string(n.conf.URL))
	} else {
		content, err := os.ReadFile(n.conf.URLFile)
		if err != nil {
			return false, errors.WrapInternalf(err, errors.CodeInternal, "read url_file")
		}
		url = tmpl(strings.TrimSpace(string(content)))
	}

	if tmplErr != nil {
		return false, errors.NewInternalf(errors.CodeInternal, "failed to template webhook URL: %v", tmplErr)
	}

	if url == "" {
		return false, errors.NewInternalf(errors.CodeInternal, "webhook URL is empty after templating")
	}

	if n.conf.Timeout > 0 {
		postCtx, cancel := context.WithTimeoutCause(ctx, n.conf.Timeout, errors.NewInternalf(errors.CodeTimeout, "configured webhook timeout reached (%s)", n.conf.Timeout))
		defer cancel()
		ctx = postCtx
	}

	resp, err := alerting.PostJSON(ctx, n.client, url, &buf) //nolint:bodyclose
	if err != nil {
		if ctx.Err() != nil {
			err = errors.NewInternalf(errors.CodeInternal, "failed to post JSON to webhook: %v", context.Cause(ctx))
		}
		return true, alerting.RedactURL(err)
	}
	defer alerting.Drain(resp)

	shouldRetry, err := n.retrier.Check(resp.StatusCode, resp.Body)
	if err != nil {
		return shouldRetry, alerting.NewErrorWithReason(alerting.GetFailureReasonFromStatusCode(resp.StatusCode), err)
	}
	return shouldRetry, err
}
