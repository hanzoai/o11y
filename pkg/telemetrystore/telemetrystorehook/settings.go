package telemetrystorehook

import (
	"context"

	datastore "github.com/hanzo-ds/go"
	"hanzo.ai/o11y/pkg/factory"
	"hanzo.ai/o11y/pkg/telemetrystore"
	"hanzo.ai/o11y/pkg/types/ctxtypes"
)

type provider struct {
	settings telemetrystore.QuerySettings
}

func NewSettingsFactory() factory.ProviderFactory[telemetrystore.TelemetryStoreHook, telemetrystore.Config] {
	return factory.NewProviderFactory(factory.MustNewName("settings"), func(ctx context.Context, providerSettings factory.ProviderSettings, config telemetrystore.Config) (telemetrystore.TelemetryStoreHook, error) {
		return NewSettings(ctx, providerSettings, config)
	})
}

func NewSettings(ctx context.Context, providerSettings factory.ProviderSettings, config telemetrystore.Config) (telemetrystore.TelemetryStoreHook, error) {
	return &provider{
		settings: config.Datastore.QuerySettings,
	}, nil
}

func (h *provider) BeforeQuery(ctx context.Context, event *telemetrystore.QueryEvent) context.Context {
	// These are limits on reads. Setting them replaces the settings already on
	// ctx, and an insert brings its own (see pkg/batch).
	if event.Operation == "INSERT" {
		return ctx
	}

	settings := datastore.Settings{}

	settings["log_comment"] = ctxtypes.CommentFromContext(ctx).String()

	if ctx.Value("enforce_max_result_rows") != nil {
		settings["max_result_rows"] = h.settings.MaxResultRows
	}

	if h.settings.MaxBytesToRead != 0 {
		settings["max_bytes_to_read"] = h.settings.MaxBytesToRead
	}

	if h.settings.MaxExecutionTime != 0 {
		settings["max_execution_time"] = h.settings.MaxExecutionTime
	}

	if h.settings.MaxExecutionTimeLeaf != 0 {
		settings["max_execution_time_leaf"] = h.settings.MaxExecutionTimeLeaf
	}

	if h.settings.TimeoutBeforeCheckingExecutionSpeed != 0 {
		settings["timeout_before_checking_execution_speed"] = h.settings.TimeoutBeforeCheckingExecutionSpeed
	}

	if h.settings.IgnoreDataSkippingIndices != "" {
		settings["ignore_data_skipping_indices"] = h.settings.IgnoreDataSkippingIndices
	}

	if ctx.Value("datastore_max_threads") != nil {
		if maxThreads, ok := ctx.Value("datastore_max_threads").(int); ok {
			settings["max_threads"] = maxThreads
		}
	}

	if ctx.Value("max_result_rows") != nil && ctx.Value("result_overflow_mode") != nil {
		if maxResultRows, ok := ctx.Value("max_result_rows").(int); ok {
			settings["max_result_rows"] = maxResultRows
		}
		settings["result_overflow_mode"] = ctx.Value("result_overflow_mode")
	}

	if ctx.Value("max_rows_to_group_by") != nil && ctx.Value("result_overflow_mode") != nil {
		settings["max_rows_to_group_by"] = ctx.Value("max_rows_to_group_by").(int)
		settings["result_overflow_mode"] = ctx.Value("result_overflow_mode")
	}

	// TODO(srikanthccv): enable it when the upstream "Cannot read all data"
	// bulk-filtering bug on secondary indices is fixed.
	settings["secondary_indices_enable_bulk_filtering"] = false

	ctx = datastore.Context(ctx, datastore.WithSettings(settings))
	return ctx
}

func (h *provider) AfterQuery(ctx context.Context, event *telemetrystore.QueryEvent) {}
