package alertmanagerserver

import "github.com/prometheus/client_golang/prometheus"

type DispatcherMetrics struct {
	aggrGroups            prometheus.Gauge
	processingDuration    prometheus.Summary
	aggrGroupLimitReached prometheus.Counter
}

// NewDispatcherMetrics returns a new registered DispatchMetrics.
// todo(aniketio-ctrl): change prom metrics to otel metrics.
func NewDispatcherMetrics(registerLimitMetrics bool, r prometheus.Registerer) *DispatcherMetrics {
	m := DispatcherMetrics{
		aggrGroups: prometheus.NewGauge(
			prometheus.GaugeOpts{
				Name: "o11y_alertmanager_dispatcher_aggregation_groups",
				Help: "Number of active aggregation groups",
			},
		),
		processingDuration: prometheus.NewSummary(
			prometheus.SummaryOpts{
				Name: "o11y_alertmanager_dispatcher_alert_processing_duration_seconds",
				Help: "Summary of latencies for the processing of alerts.",
			},
		),
		aggrGroupLimitReached: prometheus.NewCounter(
			prometheus.CounterOpts{
				Name: "o11y_alertmanager_dispatcher_aggregation_group_limit_reached_total",
				Help: "Number of times when dispatcher failed to create new aggregation group due to limit.",
			},
		),
	}

	if r != nil {
		m.aggrGroups = registerOrReuse(r, m.aggrGroups)
		m.processingDuration = registerOrReuse(r, m.processingDuration)
		if registerLimitMetrics {
			m.aggrGroupLimitReached = registerOrReuse(r, m.aggrGroupLimitReached)
		}
	}

	return &m
}

// registerOrReuse registers collector on r and reuses any already-registered
// instance rather than panicking when multiple servers share one registerer.
func registerOrReuse[T prometheus.Collector](r prometheus.Registerer, collector T) T {
	err := r.Register(collector)
	if err == nil {
		return collector
	}
	if are, ok := err.(prometheus.AlreadyRegisteredError); ok {
		if existing, ok := are.ExistingCollector.(T); ok {
			return existing
		}
	}
	return collector
}
