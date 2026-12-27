package alertmanagernotify

import (
	"log/slog"

	"hanzo.ai/o11y/pkg/alerting"
	"hanzo.ai/o11y/pkg/alertmanager/alertmanagernotify/email"
	"hanzo.ai/o11y/pkg/alertmanager/alertmanagernotify/msteamsv2"
	"hanzo.ai/o11y/pkg/alertmanager/alertmanagernotify/opsgenie"
	"hanzo.ai/o11y/pkg/alertmanager/alertmanagernotify/pagerduty"
	"hanzo.ai/o11y/pkg/alertmanager/alertmanagernotify/slack"
	"hanzo.ai/o11y/pkg/alertmanager/alertmanagernotify/webhook"
	"hanzo.ai/o11y/pkg/types/alertmanagertypes"
)

func NewReceiverIntegrations(nc *alertmanagertypes.Receiver, tmpl *alerting.Template, logger *slog.Logger, templater alertmanagertypes.Templater) ([]alerting.Integration, error) {
	var (
		errs         alerting.MultiError
		integrations []alerting.Integration
		add          = func(name string, i int, rs alerting.ResolvedSender, f func(l *slog.Logger) (alerting.Notifier, error)) {
			n, err := f(logger.With(slog.String("integration", name)))
			if err != nil {
				errs.Add(err)
				return
			}
			integrations = append(integrations, alerting.NewIntegration(n, rs, name, i, nc.Name))
		}
	)

	for i, c := range nc.WebhookConfigs {
		add(webhook.Integration, i, c, func(l *slog.Logger) (alerting.Notifier, error) { return webhook.New(c, tmpl, l, templater) })
	}
	for i, c := range nc.EmailConfigs {
		add(email.Integration, i, c, func(l *slog.Logger) (alerting.Notifier, error) {
			return email.New(c, tmpl, l, templater), nil
		})
	}
	for i, c := range nc.PagerdutyConfigs {
		add(pagerduty.Integration, i, c, func(l *slog.Logger) (alerting.Notifier, error) { return pagerduty.New(c, tmpl, l, templater) })
	}
	for i, c := range nc.OpsGenieConfigs {
		add(opsgenie.Integration, i, c, func(l *slog.Logger) (alerting.Notifier, error) { return opsgenie.New(c, tmpl, l, templater) })
	}
	for i, c := range nc.SlackConfigs {
		add(slack.Integration, i, c, func(l *slog.Logger) (alerting.Notifier, error) { return slack.New(c, tmpl, l, templater) })
	}
	for i, c := range nc.MSTeamsV2Configs {
		add(msteamsv2.Integration, i, c, func(l *slog.Logger) (alerting.Notifier, error) {
			return msteamsv2.New(c, tmpl, `{{ template "msteamsv2.default.titleLink" . }}`, l, templater)
		})
	}
	for i, c := range nc.TelegramConfigs {
		add("telegram", i, c, func(l *slog.Logger) (alerting.Notifier, error) { return alerting.NewTelegramNotifier(c, tmpl, l) })
	}
	for i, c := range nc.DiscordConfigs {
		add("discord", i, c, func(l *slog.Logger) (alerting.Notifier, error) { return alerting.NewDiscordNotifier(c, tmpl, l) })
	}
	for i, c := range nc.ZAPConfigs {
		add("zap", i, c, func(l *slog.Logger) (alerting.Notifier, error) { return alerting.NewZAPNotifier(c, tmpl, l) })
	}

	if errs.Len() > 0 {
		return nil, &errs
	}

	return integrations, nil
}
