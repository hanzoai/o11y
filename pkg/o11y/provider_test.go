package o11y

import (
	"context"
	"testing"

	"github.com/DATA-DOG/go-sqlmock"
	"hanzo.ai/o11y/pkg/alertmanager/alertmanagerstore/sqlalertmanagerstore"
	"hanzo.ai/o11y/pkg/alertmanager/nfmanager/nfmanagertest"
	"hanzo.ai/o11y/pkg/analytics"
	"hanzo.ai/o11y/pkg/factory/factorytest"
	"hanzo.ai/o11y/pkg/flagger"
	"hanzo.ai/o11y/pkg/global"
	"hanzo.ai/o11y/pkg/instrumentation/instrumentationtest"
	"hanzo.ai/o11y/pkg/modules/organization/implorganization"
	"hanzo.ai/o11y/pkg/modules/user/impluser"
	"hanzo.ai/o11y/pkg/sqlschema"
	"hanzo.ai/o11y/pkg/sqlschema/sqlschematest"
	"hanzo.ai/o11y/pkg/sqlstore"
	"hanzo.ai/o11y/pkg/sqlstore/sqlstoretest"
	"hanzo.ai/o11y/pkg/statsreporter"
	"hanzo.ai/o11y/pkg/telemetrystore"
	"hanzo.ai/o11y/pkg/telemetrystore/telemetrystoretest"
	"hanzo.ai/o11y/pkg/version"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// This is a test to ensure that provider factories can be created without panicking since
// we are using the factory.MustNewNamedMap function to initialize the provider factories.
// It also helps us catch these errors during testing instead of runtime.
func TestNewProviderFactories(t *testing.T) {
	assert.NotPanics(t, func() {
		NewCacheProviderFactories()
	})

	assert.NotPanics(t, func() {
		NewWebProviderFactories(global.Config{})
	})

	assert.NotPanics(t, func() {
		NewSQLStoreProviderFactories()
	})

	assert.NotPanics(t, func() {
		NewTelemetryStoreProviderFactories()
	})

	assert.NotPanics(t, func() {
		NewSQLMigrationProviderFactories(
			sqlstoretest.New(sqlstore.Config{Provider: "sqlite"}, sqlmock.QueryMatcherEqual),
			sqlschematest.New(map[string]*sqlschema.Table{}, map[string][]*sqlschema.UniqueConstraint{}, map[string]sqlschema.Index{}),
			telemetrystoretest.New(telemetrystore.Config{Provider: "datastore"}, sqlmock.QueryMatcherEqual),
			instrumentationtest.New().ToProviderSettings(),
		)
	})

	assert.NotPanics(t, func() {
		NewPrometheusProviderFactories(telemetrystoretest.New(telemetrystore.Config{Provider: "datastore"}, sqlmock.QueryMatcherEqual))
	})

	assert.NotPanics(t, func() {
		store := sqlstoretest.New(sqlstore.Config{Provider: "sqlite"}, sqlmock.QueryMatcherEqual)
		orgGetter := implorganization.NewGetter(implorganization.NewStore(store), nil)
		notificationManager := nfmanagertest.NewMock()
		maintenanceStore := sqlalertmanagerstore.NewMaintenanceStore(store, factorytest.NewSettings())
		NewAlertmanagerProviderFactories(store, orgGetter, notificationManager, maintenanceStore)
	})

	assert.NotPanics(t, func() {
		NewEmailingProviderFactories()
	})

	assert.NotPanics(t, func() {
		NewSharderProviderFactories()
	})

	assert.NotPanics(t, func() {
		providerSettings := instrumentationtest.New().ToProviderSettings()
		ss := sqlstoretest.New(sqlstore.Config{Provider: "sqlite"}, sqlmock.QueryMatcherEqual)
		userRoleStore := impluser.NewUserRoleStore(ss, providerSettings)
		flagger, err := flagger.New(context.Background(), providerSettings, flagger.Config{}, flagger.MustNewRegistry())
		require.NoError(t, err)

		userGetter := impluser.NewGetter(impluser.NewStore(sqlstoretest.New(sqlstore.Config{Provider: "sqlite"}, sqlmock.QueryMatcherEqual), instrumentationtest.New().ToProviderSettings()), userRoleStore, flagger)
		orgGetter := implorganization.NewGetter(implorganization.NewStore(sqlstoretest.New(sqlstore.Config{Provider: "sqlite"}, sqlmock.QueryMatcherEqual)), nil)
		statsAggregator := statsreporter.NewAggregator(providerSettings, []statsreporter.StatsCollector{})
		NewStatsReporterProviderFactories(statsAggregator, orgGetter, userGetter, version.Build{}, analytics.Config{Enabled: true})
	})

	assert.NotPanics(t, func() {
		NewAPIServerProviderFactories(
			implorganization.NewGetter(implorganization.NewStore(sqlstoretest.New(sqlstore.Config{Provider: "sqlite"}, sqlmock.QueryMatcherEqual)), nil),
			nil,
			Modules{},
			Handlers{},
			global.Config{},
		)
	})
}
