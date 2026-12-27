package prometheustest

import (
	"context"

	"github.com/prometheus/prometheus/storage"
	"hanzo.ai/o11y/pkg/factory"
	"hanzo.ai/o11y/pkg/prometheus"
	"hanzo.ai/o11y/pkg/prometheus/datastoreprometheus"
	"hanzo.ai/o11y/pkg/telemetrystore"
)

var _ prometheus.Prometheus = (*Provider)(nil)

type Provider struct {
	queryable storage.Queryable
	engine    *prometheus.Engine
	parser    prometheus.Parser
}

func New(ctx context.Context, providerSettings factory.ProviderSettings, config prometheus.Config, telemetryStore telemetrystore.TelemetryStore) *Provider {
	settings := factory.NewScopedProviderSettings(providerSettings, "hanzo.ai/o11y/pkg/prometheus/prometheustest")

	engine := prometheus.NewEngine(settings.Logger(), config)

	return &Provider{
		engine:    engine,
		parser:    prometheus.NewParser(),
		queryable: datastoreprometheus.NewQueryable(settings, telemetryStore),
	}
}

func (provider *Provider) Engine() *prometheus.Engine {
	return provider.engine
}

func (provider *Provider) Storage() storage.Queryable {
	return provider.queryable
}

func (provider *Provider) Parser() prometheus.Parser {
	return provider.parser
}

func (provider *Provider) Close() error {
	if provider.engine != nil {
		provider.engine.Close()
	}
	return nil
}
