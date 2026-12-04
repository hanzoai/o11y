package o11y

import (
	"hanzo.ai/o11y/pkg/alertmanager"
	"hanzo.ai/o11y/pkg/alertmanager/nfmanager"
	"hanzo.ai/o11y/pkg/alertmanager/nfmanager/rulebasednotification"
	"hanzo.ai/o11y/pkg/alertmanager/o11yalertmanager"
	"hanzo.ai/o11y/pkg/analytics"
	"hanzo.ai/o11y/pkg/analytics/noopanalytics"
	"hanzo.ai/o11y/pkg/analytics/segmentanalytics"
	"hanzo.ai/o11y/pkg/apiserver"
	"hanzo.ai/o11y/pkg/apiserver/o11yapiserver"
	"hanzo.ai/o11y/pkg/auditor"
	"hanzo.ai/o11y/pkg/auditor/noopauditor"
	"hanzo.ai/o11y/pkg/authz"
	"hanzo.ai/o11y/pkg/cache"
	"hanzo.ai/o11y/pkg/cache/memorycache"
	"hanzo.ai/o11y/pkg/cache/rediscache"
	"hanzo.ai/o11y/pkg/emailing"
	"hanzo.ai/o11y/pkg/emailing/noopemailing"
	"hanzo.ai/o11y/pkg/emailing/smtpemailing"
	"hanzo.ai/o11y/pkg/factory"
	"hanzo.ai/o11y/pkg/flagger"
	"hanzo.ai/o11y/pkg/flagger/configflagger"
	"hanzo.ai/o11y/pkg/global"
	"hanzo.ai/o11y/pkg/global/o11yglobal"
	"hanzo.ai/o11y/pkg/identn"
	"hanzo.ai/o11y/pkg/identn/apikeyidentn"
	"hanzo.ai/o11y/pkg/identn/iamidentn"
	"hanzo.ai/o11y/pkg/identn/impersonationidentn"
	"hanzo.ai/o11y/pkg/meterreporter"
	"hanzo.ai/o11y/pkg/meterreporter/noopmeterreporter"
	"hanzo.ai/o11y/pkg/modules/organization"
	"hanzo.ai/o11y/pkg/modules/organization/implorganization"
	"hanzo.ai/o11y/pkg/modules/preference/implpreference"
	"hanzo.ai/o11y/pkg/modules/promote/implpromote"
	"hanzo.ai/o11y/pkg/modules/serviceaccount"
	"hanzo.ai/o11y/pkg/modules/user"
	"hanzo.ai/o11y/pkg/modules/user/impluser"
	"hanzo.ai/o11y/pkg/pprof"
	"hanzo.ai/o11y/pkg/pprof/httppprof"
	"hanzo.ai/o11y/pkg/pprof/nooppprof"
	"hanzo.ai/o11y/pkg/prometheus"
	"hanzo.ai/o11y/pkg/prometheus/datastoreprometheus"
	"hanzo.ai/o11y/pkg/querier"
	"hanzo.ai/o11y/pkg/querier/o11yquerier"
	"hanzo.ai/o11y/pkg/sharder"
	"hanzo.ai/o11y/pkg/sharder/noopsharder"
	"hanzo.ai/o11y/pkg/sharder/singlesharder"
	"hanzo.ai/o11y/pkg/sqlmigration"
	"hanzo.ai/o11y/pkg/sqlschema"
	"hanzo.ai/o11y/pkg/sqlschema/postgressqlschema"
	"hanzo.ai/o11y/pkg/sqlschema/sqlitesqlschema"
	"hanzo.ai/o11y/pkg/sqlstore"
	"hanzo.ai/o11y/pkg/sqlstore/postgressqlstore"
	"hanzo.ai/o11y/pkg/sqlstore/sqlitesqlstore"
	"hanzo.ai/o11y/pkg/sqlstore/sqlstorehook"
	"hanzo.ai/o11y/pkg/statsreporter"
	"hanzo.ai/o11y/pkg/statsreporter/analyticsstatsreporter"
	"hanzo.ai/o11y/pkg/statsreporter/noopstatsreporter"
	"hanzo.ai/o11y/pkg/telemetrystore"
	"hanzo.ai/o11y/pkg/telemetrystore/datastoretelemetrystore"
	"hanzo.ai/o11y/pkg/telemetrystore/telemetrystorehook"
	"hanzo.ai/o11y/pkg/types/alertmanagertypes"
	"hanzo.ai/o11y/pkg/types/featuretypes"
	"hanzo.ai/o11y/pkg/version"
	"hanzo.ai/o11y/pkg/web"
	"hanzo.ai/o11y/pkg/web/noopweb"
	"hanzo.ai/o11y/pkg/web/routerweb"
)

func NewAnalyticsProviderFactories() factory.NamedMap[factory.ProviderFactory[analytics.Analytics, analytics.Config]] {
	return factory.MustNewNamedMap(
		noopanalytics.NewFactory(),
		segmentanalytics.NewFactory(),
	)
}

func NewCacheProviderFactories() factory.NamedMap[factory.ProviderFactory[cache.Cache, cache.Config]] {
	return factory.MustNewNamedMap(
		memorycache.NewFactory(),
		rediscache.NewFactory(),
	)
}

func NewWebProviderFactories(globalConfig global.Config) factory.NamedMap[factory.ProviderFactory[web.Web, web.Config]] {
	return factory.MustNewNamedMap(
		routerweb.NewFactory(globalConfig),
		noopweb.NewFactory(),
	)
}

func NewPProfProviderFactories() factory.NamedMap[factory.ProviderFactory[pprof.PProf, pprof.Config]] {
	return factory.MustNewNamedMap(
		httppprof.NewFactory(),
		nooppprof.NewFactory(),
	)
}

func NewSQLStoreProviderFactories() factory.NamedMap[factory.ProviderFactory[sqlstore.SQLStore, sqlstore.Config]] {
	return factory.MustNewNamedMap(
		sqlitesqlstore.NewFactory(sqlstorehook.NewLoggingFactory(), sqlstorehook.NewInstrumentationFactory()),
		postgressqlstore.NewFactory(sqlstorehook.NewLoggingFactory(), sqlstorehook.NewInstrumentationFactory()),
	)
}

func NewSQLSchemaProviderFactories(sqlstore sqlstore.SQLStore) factory.NamedMap[factory.ProviderFactory[sqlschema.SQLSchema, sqlschema.Config]] {
	return factory.MustNewNamedMap(
		sqlitesqlschema.NewFactory(sqlstore),
		postgressqlschema.NewFactory(sqlstore),
	)
}

func NewSQLMigrationProviderFactories(
	sqlstore sqlstore.SQLStore,
	sqlschema sqlschema.SQLSchema,
	telemetryStore telemetrystore.TelemetryStore,
	providerSettings factory.ProviderSettings,
) factory.NamedMap[factory.ProviderFactory[sqlmigration.SQLMigration, sqlmigration.Config]] {
	return factory.MustNewNamedMap(
		sqlmigration.NewAddDataMigrationsFactory(),
		sqlmigration.NewAddOrganizationFactory(),
		sqlmigration.NewAddPreferencesFactory(),
		sqlmigration.NewAddDashboardsFactory(),
		sqlmigration.NewAddSavedViewsFactory(),
		sqlmigration.NewAddAgentsFactory(),
		sqlmigration.NewAddPipelinesFactory(),
		sqlmigration.NewAddIntegrationsFactory(),
		sqlmigration.NewAddLicensesFactory(),
		sqlmigration.NewAddPatsFactory(),
		sqlmigration.NewModifyDatetimeFactory(),
		sqlmigration.NewModifyOrgDomainFactory(),
		sqlmigration.NewUpdateOrganizationFactory(sqlstore),
		sqlmigration.NewAddAlertmanagerFactory(sqlstore),
		sqlmigration.NewUpdateDashboardAndSavedViewsFactory(sqlstore),
		sqlmigration.NewUpdatePatAndOrgDomainsFactory(sqlstore),
		sqlmigration.NewUpdatePipelines(sqlstore),
		sqlmigration.NewDropLicensesSitesFactory(sqlstore),
		sqlmigration.NewUpdateInvitesFactory(sqlstore),
		sqlmigration.NewUpdatePatFactory(sqlstore),
		sqlmigration.NewUpdateAlertmanagerFactory(sqlstore),
		sqlmigration.NewUpdatePreferencesFactory(sqlstore),
		sqlmigration.NewUpdateApdexTtlFactory(sqlstore),
		sqlmigration.NewUpdateResetPasswordFactory(sqlstore),
		sqlmigration.NewUpdateRulesFactory(sqlstore),
		sqlmigration.NewAddVirtualFieldsFactory(),
		sqlmigration.NewUpdateIntegrationsFactory(sqlstore),
		sqlmigration.NewUpdateOrganizationsFactory(sqlstore),
		sqlmigration.NewDropGroupsFactory(sqlstore),
		sqlmigration.NewCreateQuickFiltersFactory(sqlstore),
		sqlmigration.NewUpdateQuickFiltersFactory(sqlstore),
		sqlmigration.NewAuthRefactorFactory(sqlstore),
		sqlmigration.NewUpdateLicenseFactory(sqlstore),
		sqlmigration.NewMigratePATToFactorAPIKey(sqlstore),
		sqlmigration.NewUpdateApiMonitoringFiltersFactory(sqlstore),
		sqlmigration.NewAddKeyOrganizationFactory(sqlstore),
		sqlmigration.NewAddTraceFunnelsFactory(sqlstore),
		sqlmigration.NewUpdateDashboardFactory(sqlstore),
		sqlmigration.NewDropFeatureSetFactory(),
		sqlmigration.NewDropDeprecatedTablesFactory(),
		sqlmigration.NewUpdateAgentsFactory(sqlstore),
		sqlmigration.NewUpdateUsersFactory(sqlstore, sqlschema),
		sqlmigration.NewUpdateUserInviteFactory(sqlstore, sqlschema),
		sqlmigration.NewUpdateOrgDomainFactory(sqlstore, sqlschema),
		sqlmigration.NewAddFactorIndexesFactory(sqlstore, sqlschema),
		sqlmigration.NewQueryBuilderV5MigrationFactory(sqlstore, telemetryStore),
		sqlmigration.NewAddMeterQuickFiltersFactory(sqlstore, sqlschema),
		sqlmigration.NewUpdateTTLSettingForCustomRetentionFactory(sqlstore, sqlschema),
		sqlmigration.NewAddRoutePolicyFactory(sqlstore, sqlschema),
		sqlmigration.NewAddAuthTokenFactory(sqlstore, sqlschema),
		sqlmigration.NewAddAuthzFactory(sqlstore, sqlschema),
		sqlmigration.NewAddPublicDashboardsFactory(sqlstore, sqlschema),
		sqlmigration.NewAddRoleFactory(sqlstore, sqlschema),
		sqlmigration.NewUpdateAuthzFactory(sqlstore, sqlschema),
		sqlmigration.NewUpdateUserPreferenceFactory(sqlstore, sqlschema),
		sqlmigration.NewUpdateOrgPreferenceFactory(sqlstore, sqlschema),
		sqlmigration.NewRenameOrgDomainsFactory(sqlstore, sqlschema),
		sqlmigration.NewAddResetPasswordTokenExpiryFactory(sqlstore, sqlschema),
		sqlmigration.NewAddManagedRolesFactory(sqlstore, sqlschema),
		sqlmigration.NewAddAuthzIndexFactory(sqlstore, sqlschema),
		sqlmigration.NewMigrateRbacToAuthzFactory(sqlstore),
		sqlmigration.NewMigratePublicDashboardsFactory(sqlstore),
		sqlmigration.NewAddAnonymousPublicDashboardTransactionFactory(sqlstore),
		sqlmigration.NewAddRootUserFactory(sqlstore, sqlschema),
		sqlmigration.NewAddUserEmailOrgIDIndexFactory(sqlstore, sqlschema),
		sqlmigration.NewMigrateRulesV4ToV5Factory(sqlstore, telemetryStore),
		sqlmigration.NewAddStatusUserFactory(sqlstore, sqlschema),
		sqlmigration.NewDeprecateUserInviteFactory(sqlstore, sqlschema),
		sqlmigration.NewUpdateCloudIntegrationUniqueIndexFactory(sqlstore, sqlschema),
		sqlmigration.NewUpdatePlannedMaintenanceRuleFactory(sqlstore, sqlschema),
		sqlmigration.NewAddUserRoleFactory(sqlstore, sqlschema),
		sqlmigration.NewDropUserRoleColumnFactory(sqlstore, sqlschema),
		sqlmigration.NewAddServiceAccountFactory(sqlstore, sqlschema),
		sqlmigration.NewDeprecateAPIKeyFactory(sqlstore, sqlschema),
		sqlmigration.NewServiceAccountAuthzactory(sqlstore),
		sqlmigration.NewDropUserDeletedAtFactory(sqlstore, sqlschema),
		sqlmigration.NewMigrateAWSAllRegionsFactory(sqlstore),
		sqlmigration.NewAddServiceAccountManagedRoleTransactionsFactory(sqlstore),
		sqlmigration.NewAddSpanMapperFactory(sqlstore, sqlschema),
		sqlmigration.NewAddLLMPricingRulesFactory(sqlstore, sqlschema),
		sqlmigration.NewMigrateMetaresourcesTuplesFactory(sqlstore),
		sqlmigration.NewAddTagsFactory(sqlstore, sqlschema),
		sqlmigration.NewAddRoleCRUDTuplesFactory(sqlstore),
		sqlmigration.NewAddIntegrationDashboardFactory(sqlstore, sqlschema),
		sqlmigration.NewAddSourceToDashboardFactory(sqlstore, sqlschema),
		sqlmigration.NewMigrateCloudIntegrationDashboardsFactory(sqlstore),
		sqlmigration.NewAddScopeToPlannedMaintenanceFactory(sqlstore, sqlschema),
		sqlmigration.NewMigrateInstalledIntegrationDashboardsFactory(sqlstore),
		sqlmigration.NewAddDashboardNameFactory(sqlstore, sqlschema),
		sqlmigration.NewFixChangelogOperationTypeFactory(sqlstore, sqlschema),
		sqlmigration.NewCloudIntegrationRemoveCascadeDeleteFactory(sqlschema),
		sqlmigration.NewAddUserDashboardPreferenceFactory(sqlstore, sqlschema),
		sqlmigration.NewRecreateUserDashboardPreferenceFactory(sqlstore, sqlschema),
		sqlmigration.NewMigrateRecurrenceBoundsFactory(sqlstore),
		sqlmigration.NewAddDashboardViewFactory(sqlstore, sqlschema),
		sqlmigration.NewMigrateSSORoleMappingNamesFactory(sqlstore),
		sqlmigration.NewAddMetricReductionRulesFactory(sqlstore, sqlschema),
		sqlmigration.NewRemoveOrganizationTuplesFactory(sqlstore),
		sqlmigration.NewAddLLMObsFactory(sqlstore, sqlschema),
		sqlmigration.NewAddErrorTrackingFactory(sqlstore, sqlschema),
		sqlmigration.NewAddSentryProjectsFactory(sqlstore, sqlschema),
	)
}

func NewTelemetryStoreProviderFactories() factory.NamedMap[factory.ProviderFactory[telemetrystore.TelemetryStore, telemetrystore.Config]] {
	return factory.MustNewNamedMap(
		datastoretelemetrystore.NewFactory(
			telemetrystorehook.NewLoggingFactory(),
			// adding instrumentation factory before settings as we are starting the query span here
			telemetrystorehook.NewInstrumentationFactory(),
			telemetrystorehook.NewSettingsFactory(),
		),
	)
}

func NewPrometheusProviderFactories(telemetryStore telemetrystore.TelemetryStore) factory.NamedMap[factory.ProviderFactory[prometheus.Prometheus, prometheus.Config]] {
	return factory.MustNewNamedMap(
		datastoreprometheus.NewFactory(telemetryStore),
	)
}

func NewNotificationManagerProviderFactories(routeStore alertmanagertypes.RouteStore) factory.NamedMap[factory.ProviderFactory[nfmanager.NotificationManager, nfmanager.Config]] {
	return factory.MustNewNamedMap(
		rulebasednotification.NewFactory(routeStore),
	)
}

func NewAlertmanagerProviderFactories(
	sqlstore sqlstore.SQLStore,
	orgGetter organization.Getter,
	nfManager nfmanager.NotificationManager,
	maintenanceStore alertmanagertypes.MaintenanceStore,
) factory.NamedMap[factory.ProviderFactory[alertmanager.Alertmanager, alertmanager.Config]] {
	return factory.MustNewNamedMap(
		o11yalertmanager.NewFactory(sqlstore, orgGetter, nfManager, maintenanceStore),
	)
}

func NewEmailingProviderFactories() factory.NamedMap[factory.ProviderFactory[emailing.Emailing, emailing.Config]] {
	return factory.MustNewNamedMap(
		noopemailing.NewFactory(),
		smtpemailing.NewFactory(),
	)
}

func NewSharderProviderFactories() factory.NamedMap[factory.ProviderFactory[sharder.Sharder, sharder.Config]] {
	return factory.MustNewNamedMap(
		singlesharder.NewFactory(),
		noopsharder.NewFactory(),
	)
}

func NewStatsReporterProviderFactories(aggregator statsreporter.Aggregator, orgGetter organization.Getter, userGetter user.Getter, build version.Build, analyticsConfig analytics.Config) factory.NamedMap[factory.ProviderFactory[statsreporter.StatsReporter, statsreporter.Config]] {
	return factory.MustNewNamedMap(
		analyticsstatsreporter.NewFactory(aggregator, orgGetter, userGetter, build, analyticsConfig),
		noopstatsreporter.NewFactory(),
	)
}

func NewQuerierProviderFactories(telemetryStore telemetrystore.TelemetryStore, prometheus prometheus.Prometheus, cache cache.Cache, flagger flagger.Flagger) factory.NamedMap[factory.ProviderFactory[querier.Querier, querier.Config]] {
	return factory.MustNewNamedMap(
		o11yquerier.NewFactory(telemetryStore, prometheus, cache, flagger),
	)
}

func NewAPIServerProviderFactories(orgGetter organization.Getter, authz authz.AuthZ, modules Modules, handlers Handlers, globalConfig global.Config) factory.NamedMap[factory.ProviderFactory[apiserver.APIServer, apiserver.Config]] {
	return factory.MustNewNamedMap(
		o11yapiserver.NewFactory(
			orgGetter,
			authz,
			implorganization.NewHandler(modules.OrgGetter, modules.OrgSetter),
			impluser.NewHandler(),
			implpreference.NewHandler(modules.Preference),
			handlers.Global,
			implpromote.NewHandler(modules.Promote),
			handlers.FlaggerHandler,
			modules.Dashboard,
			handlers.Dashboard,
			handlers.MetricsExplorer,
			handlers.MetricReductionRule,
			handlers.InfraMonitoring,
			handlers.GatewayHandler,
			handlers.Fields,
			handlers.AuthzHandler,
			handlers.RawDataExport,
			handlers.ZeusHandler,
			handlers.QuerierHandler,
			handlers.ServiceAccountHandler,
			handlers.RegistryHandler,
			handlers.CloudIntegrationHandler,
			handlers.RuleStateHistory,
			handlers.SpanMapperHandler,
			handlers.AlertmanagerHandler,
			handlers.LLMPricingRuleHandler,
			handlers.TraceDetail,
			handlers.RulerHandler,
			handlers.StatsHandler,
			handlers.LLMObsHandler,
			handlers.ErrorTrackingHandler,
			handlers.SentryHandler,
		),
	)
}

func NewIdentNProviderFactories(serviceAccount serviceaccount.Module, orgGetter organization.Getter, orgSetter organization.Setter, authz authz.AuthZ, userGetter user.Getter, userSetter user.Setter, userConfig user.Config) factory.NamedMap[factory.ProviderFactory[identn.IdentN, identn.Config]] {
	return factory.MustNewNamedMap(
		iamidentn.NewFactory(orgGetter, orgSetter, authz, userGetter, userSetter),
		impersonationidentn.NewFactory(orgGetter, userGetter, userConfig),
		apikeyidentn.NewFactory(serviceAccount),
	)
}

func NewGlobalProviderFactories(identNConfig identn.Config) factory.NamedMap[factory.ProviderFactory[global.Global, global.Config]] {
	return factory.MustNewNamedMap(
		o11yglobal.NewFactory(identNConfig),
	)
}

func NewAuditorProviderFactories() factory.NamedMap[factory.ProviderFactory[auditor.Auditor, auditor.Config]] {
	return factory.MustNewNamedMap(
		noopauditor.NewFactory(),
	)
}

func NewMeterReporterProviderFactories() factory.NamedMap[factory.ProviderFactory[meterreporter.Reporter, meterreporter.Config]] {
	return factory.MustNewNamedMap(
		noopmeterreporter.NewFactory(),
	)
}

func NewFlaggerProviderFactories(registry featuretypes.Registry) factory.NamedMap[factory.ProviderFactory[flagger.FlaggerProvider, flagger.Config]] {
	return factory.MustNewNamedMap(
		configflagger.NewFactory(registry),
	)
}
