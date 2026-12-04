package o11yapiserver

import (
	"context"

	"hanzo.ai/o11y/pkg/alertmanager"
	"hanzo.ai/o11y/pkg/apiserver"
	"hanzo.ai/o11y/pkg/authz"
	"hanzo.ai/o11y/pkg/factory"
	"hanzo.ai/o11y/pkg/flagger"
	"hanzo.ai/o11y/pkg/gateway"
	"hanzo.ai/o11y/pkg/global"
	"hanzo.ai/o11y/pkg/http/handler"
	"hanzo.ai/o11y/pkg/http/middleware"
	"hanzo.ai/o11y/pkg/http/routing"
	"hanzo.ai/o11y/pkg/modules/cloudintegration"
	"hanzo.ai/o11y/pkg/modules/dashboard"
	"hanzo.ai/o11y/pkg/modules/errortracking"
	"hanzo.ai/o11y/pkg/modules/fields"
	"hanzo.ai/o11y/pkg/modules/inframonitoring"
	"hanzo.ai/o11y/pkg/modules/llmobs"
	"hanzo.ai/o11y/pkg/modules/llmpricingrule"
	"hanzo.ai/o11y/pkg/modules/metricreductionrule"
	"hanzo.ai/o11y/pkg/modules/metricsexplorer"
	"hanzo.ai/o11y/pkg/modules/organization"
	"hanzo.ai/o11y/pkg/modules/preference"
	"hanzo.ai/o11y/pkg/modules/promote"
	"hanzo.ai/o11y/pkg/modules/rawdataexport"
	"hanzo.ai/o11y/pkg/modules/rulestatehistory"
	"hanzo.ai/o11y/pkg/modules/sentry"
	"hanzo.ai/o11y/pkg/modules/serviceaccount"
	"hanzo.ai/o11y/pkg/modules/spanmapper"
	"hanzo.ai/o11y/pkg/modules/tracedetail"
	"hanzo.ai/o11y/pkg/modules/user"
	"hanzo.ai/o11y/pkg/querier"
	"hanzo.ai/o11y/pkg/ruler"
	"hanzo.ai/o11y/pkg/statsreporter"
	"hanzo.ai/o11y/pkg/types"
	"hanzo.ai/o11y/pkg/types/authtypes"
	"hanzo.ai/o11y/pkg/zeus"
)

type provider struct {
	config                     apiserver.Config
	settings                   factory.ScopedProviderSettings
	authzMiddleware            *middleware.AuthZ
	authzService               authz.AuthZ
	orgHandler                 organization.Handler
	userHandler                user.Handler
	preferenceHandler          preference.Handler
	globalHandler              global.Handler
	promoteHandler             promote.Handler
	flaggerHandler             flagger.Handler
	dashboardModule            dashboard.Module
	dashboardHandler           dashboard.Handler
	metricsExplorerHandler     metricsexplorer.Handler
	metricReductionRuleHandler metricreductionrule.Handler
	infraMonitoringHandler     inframonitoring.Handler
	gatewayHandler             gateway.Handler
	fieldsHandler              fields.Handler
	authzHandler               authz.Handler
	rawDataExportHandler       rawdataexport.Handler
	zeusHandler                zeus.Handler
	querierHandler             querier.Handler
	serviceAccountHandler      serviceaccount.Handler
	factoryHandler             factory.Handler
	cloudIntegrationHandler    cloudintegration.Handler
	ruleStateHistoryHandler    rulestatehistory.Handler
	spanMapperHandler          spanmapper.Handler
	alertmanagerHandler        alertmanager.Handler
	traceDetailHandler         tracedetail.Handler
	rulerHandler               ruler.Handler
	llmPricingRuleHandler      llmpricingrule.Handler
	llmObsHandler              llmobs.Handler
	errorTrackingHandler       errortracking.Handler
	sentryHandler              sentry.Handler
	statsHandler               statsreporter.Handler
}

func NewFactory(
	orgGetter organization.Getter,
	authzService authz.AuthZ,
	orgHandler organization.Handler,
	userHandler user.Handler,
	preferenceHandler preference.Handler,
	globalHandler global.Handler,
	promoteHandler promote.Handler,
	flaggerHandler flagger.Handler,
	dashboardModule dashboard.Module,
	dashboardHandler dashboard.Handler,
	metricsExplorerHandler metricsexplorer.Handler,
	metricReductionRuleHandler metricreductionrule.Handler,
	infraMonitoringHandler inframonitoring.Handler,
	gatewayHandler gateway.Handler,
	fieldsHandler fields.Handler,
	authzHandler authz.Handler,
	rawDataExportHandler rawdataexport.Handler,
	zeusHandler zeus.Handler,
	querierHandler querier.Handler,
	serviceAccountHandler serviceaccount.Handler,
	factoryHandler factory.Handler,
	cloudIntegrationHandler cloudintegration.Handler,
	ruleStateHistoryHandler rulestatehistory.Handler,
	spanMapperHandler spanmapper.Handler,
	alertmanagerHandler alertmanager.Handler,
	llmPricingRuleHandler llmpricingrule.Handler,
	traceDetailHandler tracedetail.Handler,
	rulerHandler ruler.Handler,
	statsHandler statsreporter.Handler,
	llmObsHandler llmobs.Handler,
	errorTrackingHandler errortracking.Handler,
	sentryHandler sentry.Handler,
) factory.ProviderFactory[apiserver.APIServer, apiserver.Config] {
	return factory.NewProviderFactory(factory.MustNewName("o11y"), func(ctx context.Context, providerSettings factory.ProviderSettings, config apiserver.Config) (apiserver.APIServer, error) {
		return newProvider(
			ctx,
			providerSettings,
			config,
			orgGetter,
			authzService,
			orgHandler,
			userHandler,
			preferenceHandler,
			globalHandler,
			promoteHandler,
			flaggerHandler,
			dashboardModule,
			dashboardHandler,
			metricsExplorerHandler,
			metricReductionRuleHandler,
			infraMonitoringHandler,
			gatewayHandler,
			fieldsHandler,
			authzHandler,
			rawDataExportHandler,
			zeusHandler,
			querierHandler,
			serviceAccountHandler,
			factoryHandler,
			cloudIntegrationHandler,
			ruleStateHistoryHandler,
			spanMapperHandler,
			alertmanagerHandler,
			llmPricingRuleHandler,
			traceDetailHandler,
			rulerHandler,
			statsHandler,
			llmObsHandler,
			errorTrackingHandler,
			sentryHandler,
		)
	})
}

func newProvider(
	_ context.Context,
	providerSettings factory.ProviderSettings,
	config apiserver.Config,
	orgGetter organization.Getter,
	authzService authz.AuthZ,
	orgHandler organization.Handler,
	userHandler user.Handler,
	preferenceHandler preference.Handler,
	globalHandler global.Handler,
	promoteHandler promote.Handler,
	flaggerHandler flagger.Handler,
	dashboardModule dashboard.Module,
	dashboardHandler dashboard.Handler,
	metricsExplorerHandler metricsexplorer.Handler,
	metricReductionRuleHandler metricreductionrule.Handler,
	infraMonitoringHandler inframonitoring.Handler,
	gatewayHandler gateway.Handler,
	fieldsHandler fields.Handler,
	authzHandler authz.Handler,
	rawDataExportHandler rawdataexport.Handler,
	zeusHandler zeus.Handler,
	querierHandler querier.Handler,
	serviceAccountHandler serviceaccount.Handler,
	factoryHandler factory.Handler,
	cloudIntegrationHandler cloudintegration.Handler,
	ruleStateHistoryHandler rulestatehistory.Handler,
	spanMapperHandler spanmapper.Handler,
	alertmanagerHandler alertmanager.Handler,
	llmPricingRuleHandler llmpricingrule.Handler,
	traceDetailHandler tracedetail.Handler,
	rulerHandler ruler.Handler,
	statsHandler statsreporter.Handler,
	llmObsHandler llmobs.Handler,
	errorTrackingHandler errortracking.Handler,
	sentryHandler sentry.Handler,
) (apiserver.APIServer, error) {
	settings := factory.NewScopedProviderSettings(providerSettings, "hanzo.ai/o11y/pkg/apiserver/o11yapiserver")
	provider := &provider{
		config:                     config,
		settings:                   settings,
		orgHandler:                 orgHandler,
		userHandler:                userHandler,
		authzService:               authzService,
		preferenceHandler:          preferenceHandler,
		globalHandler:              globalHandler,
		promoteHandler:             promoteHandler,
		flaggerHandler:             flaggerHandler,
		dashboardModule:            dashboardModule,
		dashboardHandler:           dashboardHandler,
		metricsExplorerHandler:     metricsExplorerHandler,
		metricReductionRuleHandler: metricReductionRuleHandler,
		infraMonitoringHandler:     infraMonitoringHandler,
		gatewayHandler:             gatewayHandler,
		fieldsHandler:              fieldsHandler,
		authzHandler:               authzHandler,
		rawDataExportHandler:       rawDataExportHandler,
		zeusHandler:                zeusHandler,
		querierHandler:             querierHandler,
		serviceAccountHandler:      serviceAccountHandler,
		factoryHandler:             factoryHandler,
		cloudIntegrationHandler:    cloudIntegrationHandler,
		ruleStateHistoryHandler:    ruleStateHistoryHandler,
		spanMapperHandler:          spanMapperHandler,
		alertmanagerHandler:        alertmanagerHandler,
		traceDetailHandler:         traceDetailHandler,
		rulerHandler:               rulerHandler,
		llmPricingRuleHandler:      llmPricingRuleHandler,
		llmObsHandler:              llmObsHandler,
		errorTrackingHandler:       errorTrackingHandler,
		sentryHandler:              sentryHandler,
		statsHandler:               statsHandler,
	}

	provider.authzMiddleware = middleware.NewAuthZ(settings.Logger(), orgGetter, authzService)

	// No router of its own. The provider used to build one, register every route
	// on it, and answer Router() with it — a second copy of the whole tree that
	// nothing served from and nothing read. The host's router is the only one.
	return provider, nil
}

func (provider *provider) AddToRouter(router routing.Router) {
	provider.addOrgRoutes(router)
	provider.addPreferenceRoutes(router)
	provider.addUserRoutes(router)
	provider.addGlobalRoutes(router)
	provider.addPromoteRoutes(router)
	provider.addFlaggerRoutes(router)
	provider.addDashboardRoutes(router)
	provider.addMetricsExplorerRoutes(router)
	provider.addMetricReductionRuleRoutes(router)
	provider.addInfraMonitoringRoutes(router)
	provider.addGatewayRoutes(router)
	provider.addRoleRoutes(router)
	provider.addAuthzRoutes(router)
	provider.addFieldsRoutes(router)
	provider.addRawDataExportRoutes(router)
	provider.addZeusRoutes(router)
	provider.addQuerierRoutes(router)
	provider.addServiceAccountRoutes(router)
	provider.addRegistryRoutes(router)
	provider.addCloudIntegrationRoutes(router)
	provider.addRuleStateHistoryRoutes(router)
	provider.addSpanMapperRoutes(router)
	provider.addAlertmanagerRoutes(router)
	provider.addLLMPricingRuleRoutes(router)
	provider.addLLMObsRoutes(router)
	provider.addErrorTrackingRoutes(router)
	// Hanzo Sentry: the /v1/o11y/sentinel product face and the /v1/event ingest endpoint.
	provider.addSentryRoutes(router)
	provider.addTraceDetailRoutes(router)
	provider.addRulerRoutes(router)
	provider.addStatsReporterRoutes(router)
}

func newSecuritySchemes(role types.Role) []handler.OpenAPISecurityScheme {
	return newScopedSecuritySchemes([]string{role.String()})
}

func newAnonymousSecuritySchemes(scopes []string) []handler.OpenAPISecurityScheme {
	return []handler.OpenAPISecurityScheme{
		{Name: authtypes.IdentNProviderAnonymous.StringValue(), Scopes: scopes},
	}
}

func newScopedSecuritySchemes(scopes []string) []handler.OpenAPISecurityScheme {
	return []handler.OpenAPISecurityScheme{
		{Name: authtypes.IdentNProviderAPIKey.StringValue(), Scopes: scopes},
		{Name: authtypes.IdentNProviderIAM.StringValue(), Scopes: scopes},
	}
}
