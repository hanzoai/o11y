package alertmanagertypes

import (
	"context"
	"log/slog"

	"hanzo.ai/o11y/pkg/alerting"
)

// Templater expands user-authored title and body templates against a group
// of alerts. Implemented by pkg/alertmanager/alertmanagertemplate.
type Templater interface {
	Expand(ctx context.Context, req ExpandRequest, alerts []*alerting.Alert) (*ExpandResult, error)
}

// ReceiverIntegrationsFunc constructs the alerting.Integration list for a
// configured receiver.
type ReceiverIntegrationsFunc = func(nc *Receiver, tmpl *alerting.Template, logger *slog.Logger, templater Templater) ([]alerting.Integration, error)
