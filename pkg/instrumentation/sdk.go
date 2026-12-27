package instrumentation

import (
	"context"
	"fmt"
	"log/slog"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/collectors"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	sdkmetric "go.opentelemetry.io/otel/metric"
	sdkmetricnoop "go.opentelemetry.io/otel/metric/noop"
	sdkresource "go.opentelemetry.io/otel/sdk/resource"
	tracesdk "go.opentelemetry.io/otel/sdk/trace"
	semconv "go.opentelemetry.io/otel/semconv/v1.40.0"
	sdktrace "go.opentelemetry.io/otel/trace"
	sdktracenoop "go.opentelemetry.io/otel/trace/noop"
	"hanzo.ai/o11y/pkg/errors"
	"hanzo.ai/o11y/pkg/factory"
	"hanzo.ai/o11y/pkg/version"
)

var _ factory.Service = (*SDK)(nil)
var _ Instrumentation = (*SDK)(nil)

// SDK holds the core components for application instrumentation.
type SDK struct {
	logger                    *slog.Logger
	tracerProvider            sdktrace.TracerProvider
	tracerProviderShutdown    func(context.Context) error
	meterProvider             sdkmetric.MeterProvider
	prometheusRegistry        *prometheus.Registry
	meterProviderShutdownFunc func(context.Context) error
	startCh                   chan struct{}
}

// New creates a new Instrumentation instance with configured providers.
// It sets up logging, tracing, and metrics based on the provided configuration.
func New(ctx context.Context, cfg Config, build version.Build, serviceName string) (*SDK, error) {
	if cfg.Resource.Attributes == nil {
		cfg.Resource.Attributes = map[string]any{
			string(semconv.ServiceNameKey):    serviceName,
			string(semconv.ServiceVersionKey): build.Version(),
		}
	}

	detected, err := sdkresource.New(
		ctx,
		sdkresource.WithContainer(),
		sdkresource.WithFromEnv(),
		sdkresource.WithHost(),
	)
	if err != nil {
		return nil, err
	}

	mergedAttrs := mergeAttributes(cfg.Resource.Attributes, detected)
	resAttrs := make([]attribute.KeyValue, 0, len(mergedAttrs))
	for k, v := range mergedAttrs {
		resAttrs = append(resAttrs, toAttributeKV(k, v))
	}
	res := sdkresource.NewWithAttributes(detected.SchemaURL(), resAttrs...)

	prometheusRegistry := prometheus.NewRegistry()
	prometheusRegistry.MustRegister(collectors.NewBuildInfoCollector())

	var tracerProvider sdktrace.TracerProvider
	var tracerShutdown func(context.Context) error
	if cfg.Traces.Enabled {
		tp := tracesdk.NewTracerProvider(
			tracesdk.WithResource(res),
			tracesdk.WithSampler(buildSampler(cfg.Traces.Sampler)),
		)
		tracerProvider = tp
		tracerShutdown = tp.Shutdown
	} else {
		tracerProvider = sdktracenoop.NewTracerProvider()
		tracerShutdown = noopShutdown
	}

	var meterProvider sdkmetric.MeterProvider
	var meterProviderShutdownFunc func(context.Context) error
	if cfg.Metrics.Enabled {
		meterProvider, meterProviderShutdownFunc, err = meterProviderWithCustomRegistry(ctx, &cfg.Metrics.Readers.Pull, res, prometheusRegistry)
		if err != nil {
			return nil, err
		}
	} else {
		meterProvider = sdkmetricnoop.NewMeterProvider()
		meterProviderShutdownFunc = noopShutdown
	}

	otel.SetTracerProvider(tracerProvider)

	return &SDK{
		tracerProvider:            tracerProvider,
		tracerProviderShutdown:    tracerShutdown,
		meterProvider:             meterProvider,
		meterProviderShutdownFunc: meterProviderShutdownFunc,
		prometheusRegistry:        prometheusRegistry,
		logger:                    NewLogger(cfg),
		startCh:                   make(chan struct{}),
	}, nil
}

func buildSampler(s Sampler) tracesdk.Sampler {
	if s.AlwaysOff != nil {
		return tracesdk.NeverSample()
	}
	if s.AlwaysOn != nil {
		return tracesdk.AlwaysSample()
	}
	if s.TraceIDRatioBased != nil && s.TraceIDRatioBased.Ratio != nil {
		return tracesdk.TraceIDRatioBased(*s.TraceIDRatioBased.Ratio)
	}
	if s.ParentBased != nil {
		root := tracesdk.AlwaysSample()
		if s.ParentBased.Root != nil {
			root = buildSampler(*s.ParentBased.Root)
		}
		return tracesdk.ParentBased(root)
	}
	return tracesdk.ParentBased(tracesdk.AlwaysSample())
}

func toAttributeKV(k string, v any) attribute.KeyValue {
	switch val := v.(type) {
	case attribute.Value:
		return attribute.KeyValue{Key: attribute.Key(k), Value: val}
	case string:
		return attribute.String(k, val)
	case bool:
		return attribute.Bool(k, val)
	case int:
		return attribute.Int(k, val)
	case int64:
		return attribute.Int64(k, val)
	case float64:
		return attribute.Float64(k, val)
	default:
		return attribute.String(k, fmt.Sprint(val))
	}
}

func (i *SDK) Start(ctx context.Context) error {
	<-i.startCh
	return nil
}

func (i *SDK) Stop(ctx context.Context) error {
	close(i.startCh)
	return errors.Join(
		i.tracerProviderShutdown(ctx),
		i.meterProviderShutdownFunc(ctx),
	)
}

func (i *SDK) Logger() *slog.Logger {
	return i.logger
}

func (i *SDK) MeterProvider() sdkmetric.MeterProvider {
	return i.meterProvider
}

func (i *SDK) TracerProvider() sdktrace.TracerProvider {
	return i.tracerProvider
}

func (i *SDK) PrometheusRegisterer() prometheus.Registerer {
	return i.prometheusRegistry
}

func (i *SDK) ToProviderSettings() factory.ProviderSettings {
	return factory.ProviderSettings{
		Logger:               i.Logger(),
		MeterProvider:        i.MeterProvider(),
		TracerProvider:       i.TracerProvider(),
		PrometheusRegisterer: i.PrometheusRegisterer(),
	}
}
