package instrumentation

import (
	"log/slog"

	"hanzo.ai/o11y/pkg/factory"
)

// Config holds the configuration for all instrumentation components.
type Config struct {
	Logs     LogsConfig    `mapstructure:"logs"`
	Traces   TracesConfig  `mapstructure:"traces"`
	Metrics  MetricsConfig `mapstructure:"metrics"`
	Resource Resource      `mapstructure:"resource"`
}

// Attributes is a map of OpenTelemetry resource attributes.
type Attributes map[string]any

// Resource defines the configuration for OpenTelemetry resource attributes.
type Resource struct {
	Attributes Attributes `mapstructure:"attributes"`
}

// LogsConfig holds the configuration for the logging component.
type LogsConfig struct {
	Level slog.Level `mapstructure:"level"`
}

// TracesConfig holds the configuration for the tracing component.
type TracesConfig struct {
	Enabled    bool             `mapstructure:"enabled"`
	Processors TracesProcessors `mapstructure:"processors"`
	Sampler    Sampler          `mapstructure:"sampler"`
}

type TracesProcessors struct {
	Batch BatchSpanProcessor `mapstructure:"batch"`
}

// BatchSpanProcessor holds batch span processor tuning parameters.
type BatchSpanProcessor struct {
	ExportTimeout      *int `mapstructure:"export_timeout"`
	MaxExportBatchSize *int `mapstructure:"max_export_batch_size"`
	MaxQueueSize       *int `mapstructure:"max_queue_size"`
	ScheduleDelay      *int `mapstructure:"schedule_delay"`
}

// Sampler configures trace sampling without pulling in OTLP/gRPC exporters.
type Sampler struct {
	AlwaysOff         *struct{}                  `mapstructure:"always_off"`
	AlwaysOn          *struct{}                  `mapstructure:"always_on"`
	ParentBased       *ParentBasedSampler        `mapstructure:"parent_based"`
	TraceIDRatioBased *TraceIDRatioBasedSampler  `mapstructure:"trace_id_ratio_based"`
}

// TraceIDRatioBasedSampler samples a fraction of traces by trace ID.
type TraceIDRatioBasedSampler struct {
	Ratio *float64 `mapstructure:"ratio"`
}

// ParentBasedSampler delegates sampling decisions based on parent span state.
type ParentBasedSampler struct {
	Root *Sampler `mapstructure:"root"`
}

// MetricsConfig holds the configuration for the metrics component.
type MetricsConfig struct {
	Enabled bool           `mapstructure:"enabled"`
	Readers MetricsReaders `mapstructure:"readers"`
}

type MetricsReaders struct {
	Pull PullMetricReader `mapstructure:"pull"`
}

// PullMetricReader configures a pull-based metric reader.
type PullMetricReader struct {
	Exporter MetricExporter `mapstructure:"exporter"`
}

// MetricExporter configures the exporter for a pull metric reader.
type MetricExporter struct {
	Prometheus *Prometheus `mapstructure:"prometheus"`
}

// IncludeExclude filters resource attribute keys.
type IncludeExclude struct {
	Included []string `mapstructure:"included"`
	Excluded []string `mapstructure:"excluded"`
}

// Prometheus configures the Prometheus pull HTTP endpoint.
type Prometheus struct {
	Host                       *string         `mapstructure:"host"`
	Port                       *int            `mapstructure:"port"`
	WithoutScopeInfo           *bool           `mapstructure:"without_scope_info"`
	WithoutTypeSuffix          *bool           `mapstructure:"without_type_suffix"`
	WithoutUnits               *bool           `mapstructure:"without_units"`
	WithResourceConstantLabels *IncludeExclude `mapstructure:"with_resource_constant_labels"`
}

func NewConfigFactory() factory.ConfigFactory {
	return factory.NewConfigFactory(factory.MustNewName("instrumentation"), newConfig)
}

func newConfig() factory.Config {
	host := "0.0.0.0"
	port := 9090

	return Config{
		Logs: LogsConfig{
			Level: slog.LevelInfo,
		},
		Traces: TracesConfig{
			Enabled: false,
		},
		Metrics: MetricsConfig{
			Enabled: true,
			Readers: MetricsReaders{
				Pull: PullMetricReader{
					Exporter: MetricExporter{
						Prometheus: &Prometheus{
							Host: &host,
							Port: &port,
						},
					},
				},
			},
		},
	}
}

func (c Config) Validate() error {
	return nil
}
