package datastoreprometheus

import (
	"context"

	"github.com/prometheus/prometheus/storage"
	"hanzo.ai/o11y/pkg/factory"
	"hanzo.ai/o11y/pkg/prometheus"
	"hanzo.ai/o11y/pkg/telemetrystore"
)

type provider struct {
	settings       factory.ScopedProviderSettings
	telemetryStore telemetrystore.TelemetryStore
	engine         *prometheus.Engine
	parser         prometheus.Parser
	queryable      storage.Queryable
}

func NewFactory(telemetryStore telemetrystore.TelemetryStore) factory.ProviderFactory[prometheus.Prometheus, prometheus.Config] {
	return factory.NewProviderFactory(factory.MustNewName("datastore"), func(ctx context.Context, providerSettings factory.ProviderSettings, config prometheus.Config) (prometheus.Prometheus, error) {
		return New(ctx, providerSettings, config, telemetryStore)
	})
}

func New(ctx context.Context, providerSettings factory.ProviderSettings, config prometheus.Config, telemetryStore telemetrystore.TelemetryStore) (prometheus.Prometheus, error) {
	settings := factory.NewScopedProviderSettings(providerSettings, "hanzo.ai/o11y/pkg/prometheus/datastoreprometheus")

	return &provider{
		settings:       settings,
		telemetryStore: telemetryStore,
		engine:         prometheus.NewEngine(settings.Logger(), config),
		parser:         prometheus.NewParser(),
		queryable:      NewQueryable(settings, telemetryStore),
	}, nil
}

func (provider *provider) Engine() *prometheus.Engine {
	return provider.engine
}

func (provider *provider) Parser() prometheus.Parser {
	return provider.parser
}

func (provider *provider) Storage() storage.Queryable {
	return provider
}

func (provider *provider) Querier(mint, maxt int64) (storage.Querier, error) {
	querier, err := provider.queryable.Querier(mint, maxt)
	if err != nil {
		return nil, err
	}

	return storage.NewMergeQuerier(nil, []storage.Querier{querier}, storage.ChainedSeriesMerge), nil
}

// CapturingStorage implements prometheus.StatementCapturer. Uses a fresh
// recorder per call so concurrent dry-runs don't share state.
func (provider *provider) CapturingStorage() (storage.Queryable, prometheus.StatementRecorder) {
	recorder := &statementRecorder{}
	capture := &captureClient{
		client:   &client{settings: provider.settings, telemetryStore: provider.telemetryStore},
		recorder: recorder,
	}
	return captureQueryable{inner: &queryable{reader: capture}}, recorder
}
