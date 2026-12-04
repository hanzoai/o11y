package o11y

import (
	"hanzo.ai/o11y/pkg/alertmanager"
	"hanzo.ai/o11y/pkg/analytics"
	"hanzo.ai/o11y/pkg/authz"
	"hanzo.ai/o11y/pkg/cache"
	"hanzo.ai/o11y/pkg/emailing"
	"hanzo.ai/o11y/pkg/factory"
	"hanzo.ai/o11y/pkg/flagger"
	"hanzo.ai/o11y/pkg/modules/apdex"
	"hanzo.ai/o11y/pkg/modules/apdex/implapdex"
	"hanzo.ai/o11y/pkg/modules/cloudintegration"
	"hanzo.ai/o11y/pkg/modules/dashboard"
	"hanzo.ai/o11y/pkg/modules/errortracking"
	"hanzo.ai/o11y/pkg/modules/errortracking/implerrortracking"
	"hanzo.ai/o11y/pkg/modules/inframonitoring"
	"hanzo.ai/o11y/pkg/modules/inframonitoring/implinframonitoring"
	"hanzo.ai/o11y/pkg/modules/llmobs"
	"hanzo.ai/o11y/pkg/modules/llmobs/impllmobs"
	"hanzo.ai/o11y/pkg/modules/llmpricingrule"
	"hanzo.ai/o11y/pkg/modules/llmpricingrule/impllmpricingrule"
	"hanzo.ai/o11y/pkg/modules/logspipeline"
	"hanzo.ai/o11y/pkg/modules/logspipeline/impllogspipeline"
	"hanzo.ai/o11y/pkg/modules/metricreductionrule"
	"hanzo.ai/o11y/pkg/modules/metricsexplorer"
	"hanzo.ai/o11y/pkg/modules/metricsexplorer/implmetricsexplorer"
	"hanzo.ai/o11y/pkg/modules/organization"
	"hanzo.ai/o11y/pkg/modules/organization/implorganization"
	"hanzo.ai/o11y/pkg/modules/preference"
	"hanzo.ai/o11y/pkg/modules/preference/implpreference"
	"hanzo.ai/o11y/pkg/modules/promote"
	"hanzo.ai/o11y/pkg/modules/promote/implpromote"
	"hanzo.ai/o11y/pkg/modules/quickfilter"
	"hanzo.ai/o11y/pkg/modules/quickfilter/implquickfilter"
	"hanzo.ai/o11y/pkg/modules/rawdataexport"
	"hanzo.ai/o11y/pkg/modules/rawdataexport/implrawdataexport"
	"hanzo.ai/o11y/pkg/modules/retention"
	"hanzo.ai/o11y/pkg/modules/rulestatehistory"
	"hanzo.ai/o11y/pkg/modules/rulestatehistory/implrulestatehistory"
	"hanzo.ai/o11y/pkg/modules/savedview"
	"hanzo.ai/o11y/pkg/modules/savedview/implsavedview"
	"hanzo.ai/o11y/pkg/modules/sentry"
	"hanzo.ai/o11y/pkg/modules/sentry/implsentry"
	"hanzo.ai/o11y/pkg/modules/serviceaccount"
	"hanzo.ai/o11y/pkg/modules/services"
	"hanzo.ai/o11y/pkg/modules/services/implservices"
	"hanzo.ai/o11y/pkg/modules/spanmapper"
	"hanzo.ai/o11y/pkg/modules/spanmapper/implspanmapper"
	"hanzo.ai/o11y/pkg/modules/spanpercentile"
	"hanzo.ai/o11y/pkg/modules/spanpercentile/implspanpercentile"
	"hanzo.ai/o11y/pkg/modules/tag"
	"hanzo.ai/o11y/pkg/modules/tracedetail"
	"hanzo.ai/o11y/pkg/modules/tracedetail/impltracedetail"
	"hanzo.ai/o11y/pkg/modules/tracefunnel"
	"hanzo.ai/o11y/pkg/modules/tracefunnel/impltracefunnel"
	"hanzo.ai/o11y/pkg/modules/user"
	"hanzo.ai/o11y/pkg/modules/user/impluser"
	"hanzo.ai/o11y/pkg/querier"
	"hanzo.ai/o11y/pkg/queryparser"
	"hanzo.ai/o11y/pkg/ruler/rulestore/sqlrulestore"
	"hanzo.ai/o11y/pkg/sqlstore"
	"hanzo.ai/o11y/pkg/telemetrystore"
	"hanzo.ai/o11y/pkg/types/authtypes"
	"hanzo.ai/o11y/pkg/types/preferencetypes"
	"hanzo.ai/o11y/pkg/types/telemetrytypes"
)

type Modules struct {
	OrgGetter           organization.Getter
	OrgSetter           organization.Setter
	Preference          preference.Module
	UserSetter          user.Setter
	UserGetter          user.Getter
	RetentionGetter     retention.Getter
	SavedView           savedview.Module
	Apdex               apdex.Module
	Dashboard           dashboard.Module
	QuickFilter         quickfilter.Module
	TraceFunnel         tracefunnel.Module
	RawDataExport       rawdataexport.Module
	Services            services.Module
	SpanPercentile      spanpercentile.Module
	MetricsExplorer     metricsexplorer.Module
	MetricReductionRule metricreductionrule.Module
	InfraMonitoring     inframonitoring.Module
	Promote             promote.Module
	ServiceAccount      serviceaccount.Module
	CloudIntegration    cloudintegration.Module
	LogsPipeline        logspipeline.Module
	RuleStateHistory    rulestatehistory.Module
	TraceDetail         tracedetail.Module
	SpanMapper          spanmapper.Module
	LLMPricingRule      llmpricingrule.Module
	LLMObs              llmobs.Module
	ErrorTracking       errortracking.Module
	// Sentry is the /v1/o11y/sentinel product face: it COMPOSES the reused issue
	// lifecycle and the error facts of the event plane (telemetryStore). Built here
	// because it needs BOTH the sqlstore (projects) and the telemetryStore.
	Sentry sentry.Module
	Tag    tag.Module
}

func NewModules(
	sqlstore sqlstore.SQLStore,
	emailing emailing.Emailing,
	providerSettings factory.ProviderSettings,
	orgGetter organization.Getter,
	alertmanager alertmanager.Alertmanager,
	analytics analytics.Analytics,
	querier querier.Querier,
	telemetryStore telemetrystore.TelemetryStore,
	telemetryMetadataStore telemetrytypes.MetadataStore,
	authz authz.AuthZ,
	cache cache.Cache,
	queryParser queryparser.QueryParser,
	config Config,
	dashboard dashboard.Module,
	userGetter user.Getter,
	userRoleStore authtypes.UserRoleStore,
	serviceAccount serviceaccount.Module,
	cloudIntegrationModule cloudintegration.Module,
	retentionGetter retention.Getter,
	fl flagger.Flagger,
	tagModule tag.Module,
	metricReductionRule metricreductionrule.Module,
) Modules {
	quickfilter := implquickfilter.NewModule(implquickfilter.NewStore(sqlstore))
	orgSetter := implorganization.NewSetter(implorganization.NewStore(sqlstore), alertmanager, quickfilter)
	userSetter := impluser.NewSetter(impluser.NewStore(sqlstore, providerSettings), providerSettings, authz, analytics, userRoleStore)
	ruleStore := sqlrulestore.NewRuleStore(sqlstore, queryParser, providerSettings)

	// Error tracking (issue lifecycle) and trace detail (the event.span waterfall)
	// are pulled into locals so the Sentry product face can COMPOSE them rather than
	// reconstruct them — one issue lifecycle, one trace read, two product faces.
	errorTrackingModule := implerrortracking.NewModule(
		implerrortracking.NewStore(sqlstore),
		implerrortracking.WithRetention(errorTrackingRetention()),
	)
	traceDetailModule := impltracedetail.NewModule(impltracedetail.NewTraceStore(telemetryStore), providerSettings, config.TraceDetail)
	// The event plane stores NAMES — an org slug and a product — so the store is handed
	// the resolver that turns this process's uuids into them, from the org row and the
	// project row that own them. See implsentry/plane.go.
	sentryProjects := implsentry.NewProjectStore(sqlstore)
	sentryModule := implsentry.NewModule(
		sentryProjects,
		implsentry.NewEventStore(telemetryStore, implsentry.NewScope(orgGetter, sentryProjects)),
		errorTrackingModule,
	)

	return Modules{
		OrgGetter:           orgGetter,
		OrgSetter:           orgSetter,
		Preference:          implpreference.NewModule(implpreference.NewStore(sqlstore), preferencetypes.NewAvailablePreference()),
		SavedView:           implsavedview.NewModule(sqlstore),
		Apdex:               implapdex.NewModule(sqlstore),
		Dashboard:           dashboard,
		UserSetter:          userSetter,
		UserGetter:          userGetter,
		RetentionGetter:     retentionGetter,
		QuickFilter:         quickfilter,
		TraceFunnel:         impltracefunnel.NewModule(impltracefunnel.NewStore(sqlstore)),
		RawDataExport:       implrawdataexport.NewModule(querier),
		SpanPercentile:      implspanpercentile.NewModule(querier, providerSettings),
		Services:            implservices.NewModule(querier, telemetryStore),
		MetricsExplorer:     implmetricsexplorer.NewModule(telemetryStore, telemetryMetadataStore, cache, ruleStore, dashboard, fl, providerSettings, config.MetricsExplorer),
		MetricReductionRule: metricReductionRule,
		InfraMonitoring:     implinframonitoring.NewModule(telemetryStore, telemetryMetadataStore, querier, fl, providerSettings, config.InfraMonitoring),
		Promote:             implpromote.NewModule(telemetryMetadataStore, telemetryStore),
		ServiceAccount:      serviceAccount,
		LogsPipeline:        impllogspipeline.NewModule(sqlstore),
		RuleStateHistory:    implrulestatehistory.NewModule(implrulestatehistory.NewStore(telemetryStore, telemetryMetadataStore, providerSettings.Logger)),
		CloudIntegration:    cloudIntegrationModule,
		TraceDetail:         traceDetailModule,
		SpanMapper:          implspanmapper.NewModule(implspanmapper.NewStore(sqlstore), fl),
		LLMPricingRule:      impllmpricingrule.NewModule(impllmpricingrule.NewStore(sqlstore), fl),
		LLMObs:              impllmobs.NewModule(querier, impllmobs.NewStore(sqlstore)),
		ErrorTracking:       errorTrackingModule,
		Sentry:              sentryModule,
		Tag:                 tagModule,
	}
}
