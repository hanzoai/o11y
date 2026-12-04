package o11y

import (
	"os"
	"strconv"
	"strings"
	"time"

	"hanzo.ai/o11y/pkg/alertmanager"
	"hanzo.ai/o11y/pkg/alertmanager/o11yalertmanager"
	"hanzo.ai/o11y/pkg/analytics"
	"hanzo.ai/o11y/pkg/authz"
	"hanzo.ai/o11y/pkg/authz/o11yauthzapi"
	"hanzo.ai/o11y/pkg/factory"
	"hanzo.ai/o11y/pkg/flagger"
	"hanzo.ai/o11y/pkg/gateway"
	"hanzo.ai/o11y/pkg/global"
	"hanzo.ai/o11y/pkg/global/o11yglobal"
	"hanzo.ai/o11y/pkg/licensing"
	"hanzo.ai/o11y/pkg/modules/apdex"
	"hanzo.ai/o11y/pkg/modules/apdex/implapdex"
	"hanzo.ai/o11y/pkg/modules/cloudintegration"
	"hanzo.ai/o11y/pkg/modules/cloudintegration/implcloudintegration"
	"hanzo.ai/o11y/pkg/modules/dashboard"
	"hanzo.ai/o11y/pkg/modules/dashboard/impldashboard"
	"hanzo.ai/o11y/pkg/modules/errortracking"
	"hanzo.ai/o11y/pkg/modules/errortracking/implerrortracking"
	"hanzo.ai/o11y/pkg/modules/fields"
	"hanzo.ai/o11y/pkg/modules/fields/implfields"
	"hanzo.ai/o11y/pkg/modules/inframonitoring"
	"hanzo.ai/o11y/pkg/modules/inframonitoring/implinframonitoring"
	"hanzo.ai/o11y/pkg/modules/llmobs"
	"hanzo.ai/o11y/pkg/modules/llmobs/impllmobs"
	"hanzo.ai/o11y/pkg/modules/llmpricingrule"
	"hanzo.ai/o11y/pkg/modules/llmpricingrule/impllmpricingrule"
	"hanzo.ai/o11y/pkg/modules/metricreductionrule"
	"hanzo.ai/o11y/pkg/modules/metricreductionrule/implmetricreductionrule"
	"hanzo.ai/o11y/pkg/modules/metricsexplorer"
	"hanzo.ai/o11y/pkg/modules/metricsexplorer/implmetricsexplorer"
	"hanzo.ai/o11y/pkg/modules/quickfilter"
	"hanzo.ai/o11y/pkg/modules/quickfilter/implquickfilter"
	"hanzo.ai/o11y/pkg/modules/rawdataexport"
	"hanzo.ai/o11y/pkg/modules/rawdataexport/implrawdataexport"
	"hanzo.ai/o11y/pkg/modules/rulestatehistory"
	"hanzo.ai/o11y/pkg/modules/rulestatehistory/implrulestatehistory"
	"hanzo.ai/o11y/pkg/modules/savedview"
	"hanzo.ai/o11y/pkg/modules/savedview/implsavedview"
	"hanzo.ai/o11y/pkg/modules/sentry"
	"hanzo.ai/o11y/pkg/modules/sentry/implsentry"
	"hanzo.ai/o11y/pkg/modules/serviceaccount"
	"hanzo.ai/o11y/pkg/modules/serviceaccount/implserviceaccount"
	"hanzo.ai/o11y/pkg/modules/services"
	"hanzo.ai/o11y/pkg/modules/services/implservices"
	"hanzo.ai/o11y/pkg/modules/spanmapper"
	"hanzo.ai/o11y/pkg/modules/spanmapper/implspanmapper"
	"hanzo.ai/o11y/pkg/modules/spanpercentile"
	"hanzo.ai/o11y/pkg/modules/spanpercentile/implspanpercentile"
	"hanzo.ai/o11y/pkg/modules/tracedetail"
	"hanzo.ai/o11y/pkg/modules/tracedetail/impltracedetail"
	"hanzo.ai/o11y/pkg/modules/tracefunnel"
	"hanzo.ai/o11y/pkg/modules/tracefunnel/impltracefunnel"
	"hanzo.ai/o11y/pkg/querier"
	"hanzo.ai/o11y/pkg/ruler"
	"hanzo.ai/o11y/pkg/ruler/o11yruler"
	"hanzo.ai/o11y/pkg/statsreporter"
	"hanzo.ai/o11y/pkg/types/telemetrytypes"
	"hanzo.ai/o11y/pkg/zeus"
)

type Handlers struct {
	SavedView               savedview.Handler
	Apdex                   apdex.Handler
	Dashboard               dashboard.Handler
	QuickFilter             quickfilter.Handler
	TraceFunnel             tracefunnel.Handler
	RawDataExport           rawdataexport.Handler
	SpanPercentile          spanpercentile.Handler
	Services                services.Handler
	MetricsExplorer         metricsexplorer.Handler
	MetricReductionRule     metricreductionrule.Handler
	InfraMonitoring         inframonitoring.Handler
	Global                  global.Handler
	FlaggerHandler          flagger.Handler
	GatewayHandler          gateway.Handler
	Fields                  fields.Handler
	AuthzHandler            authz.Handler
	ZeusHandler             zeus.Handler
	QuerierHandler          querier.Handler
	ServiceAccountHandler   serviceaccount.Handler
	RegistryHandler         factory.Handler
	CloudIntegrationHandler cloudintegration.Handler
	RuleStateHistory        rulestatehistory.Handler
	SpanMapperHandler       spanmapper.Handler
	AlertmanagerHandler     alertmanager.Handler
	TraceDetail             tracedetail.Handler
	RulerHandler            ruler.Handler
	LLMPricingRuleHandler   llmpricingrule.Handler
	LLMObsHandler           llmobs.Handler
	ErrorTrackingHandler    errortracking.Handler
	SentryHandler           sentry.Handler
	StatsHandler            statsreporter.Handler
}

func NewHandlers(
	modules Modules,
	providerSettings factory.ProviderSettings,
	analytics analytics.Analytics,
	querierHandler querier.Handler,
	licensing licensing.Licensing,
	global global.Global,
	flaggerService flagger.Flagger,
	gatewayService gateway.Gateway,
	telemetryMetadataStore telemetrytypes.MetadataStore,
	authz authz.AuthZ,
	zeusService zeus.Zeus,
	registryHandler factory.Handler,
	alertmanagerService alertmanager.Alertmanager,
	rulerService ruler.Ruler,
	statsAggregator statsreporter.Aggregator,
) Handlers {
	return Handlers{
		SavedView:               implsavedview.NewHandler(modules.SavedView),
		Apdex:                   implapdex.NewHandler(modules.Apdex),
		Dashboard:               impldashboard.NewHandler(modules.Dashboard, providerSettings, authz),
		QuickFilter:             implquickfilter.NewHandler(modules.QuickFilter),
		TraceFunnel:             impltracefunnel.NewHandler(modules.TraceFunnel),
		RawDataExport:           implrawdataexport.NewHandler(modules.RawDataExport),
		Services:                implservices.NewHandler(modules.Services),
		MetricsExplorer:         implmetricsexplorer.NewHandler(modules.MetricsExplorer),
		MetricReductionRule:     implmetricreductionrule.NewHandler(modules.MetricReductionRule),
		InfraMonitoring:         implinframonitoring.NewHandler(modules.InfraMonitoring),
		SpanPercentile:          implspanpercentile.NewHandler(modules.SpanPercentile),
		Global:                  o11yglobal.NewHandler(global),
		FlaggerHandler:          flagger.NewHandler(flaggerService),
		GatewayHandler:          gateway.NewHandler(gatewayService),
		Fields:                  implfields.NewHandler(providerSettings, telemetryMetadataStore),
		AuthzHandler:            o11yauthzapi.NewHandler(authz),
		ZeusHandler:             zeus.NewHandler(zeusService, licensing),
		QuerierHandler:          querierHandler,
		ServiceAccountHandler:   implserviceaccount.NewHandler(modules.ServiceAccount),
		RegistryHandler:         registryHandler,
		RuleStateHistory:        implrulestatehistory.NewHandler(modules.RuleStateHistory),
		CloudIntegrationHandler: implcloudintegration.NewHandler(modules.CloudIntegration),
		SpanMapperHandler:       implspanmapper.NewHandler(modules.SpanMapper),
		AlertmanagerHandler:     o11yalertmanager.NewHandler(alertmanagerService),
		TraceDetail:             impltracedetail.NewHandler(modules.TraceDetail),
		RulerHandler:            o11yruler.NewHandler(rulerService),
		LLMPricingRuleHandler:   impllmpricingrule.NewHandler(modules.LLMPricingRule),
		LLMObsHandler:           impllmobs.NewHandler(modules.LLMObs),
		ErrorTrackingHandler:    implerrortracking.NewHandler(modules.ErrorTracking),
		SentryHandler:           implsentry.NewHandler(modules.Sentry),
		StatsHandler:            statsreporter.NewHandler(statsAggregator),
	}
}

// errorTrackingRetention is the age past which resolved-or-stale issues are swept.
// Default 90 days; O11Y_ERRORTRACKING_RETENTION_DAYS overrides; 0 disables the sweep.
func errorTrackingRetention() time.Duration {
	days := 90
	if v := strings.TrimSpace(os.Getenv("O11Y_ERRORTRACKING_RETENTION_DAYS")); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n >= 0 {
			days = n
		}
	}
	return time.Duration(days) * 24 * time.Hour
}
