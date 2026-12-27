package alertmanagertypes

import (
	"github.com/prometheus/client_golang/prometheus"
	"hanzo.ai/o11y/pkg/alerting"
)

func NewMarker(_ prometheus.Registerer) *alerting.MemMarker {
	return alerting.NewMarker()
}
