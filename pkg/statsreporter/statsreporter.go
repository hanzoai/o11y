package statsreporter

import (
	"context"

	"hanzo.ai/o11y/pkg/factory"
	"hanzo.ai/o11y/pkg/valuer"
)

type StatsReporter interface {
	factory.Service

	Report(context.Context) error
}

type StatsCollector interface {
	Collect(context.Context, valuer.UUID) (map[string]any, error)
}
