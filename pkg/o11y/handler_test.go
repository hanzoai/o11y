package o11y

import (
	"context"
	"reflect"
	"testing"

	"github.com/DATA-DOG/go-sqlmock"
	"hanzo.ai/o11y/pkg/alertmanager"
	"hanzo.ai/o11y/pkg/alertmanager/alertmanagerstore/sqlalertmanagerstore"
	"hanzo.ai/o11y/pkg/alertmanager/nfmanager/nfmanagertest"
	"hanzo.ai/o11y/pkg/alertmanager/o11yalertmanager"
	"hanzo.ai/o11y/pkg/emailing/emailingtest"
	"hanzo.ai/o11y/pkg/factory"
	"hanzo.ai/o11y/pkg/factory/factorytest"
	"hanzo.ai/o11y/pkg/flagger"
	"hanzo.ai/o11y/pkg/instrumentation/instrumentationtest"
	"hanzo.ai/o11y/pkg/modules/dashboard/impldashboard"
	"hanzo.ai/o11y/pkg/modules/organization/implorganization"
	"hanzo.ai/o11y/pkg/modules/retention/implretention"
	"hanzo.ai/o11y/pkg/modules/tag/impltag"
	"hanzo.ai/o11y/pkg/modules/user/impluser"
	"hanzo.ai/o11y/pkg/querier"
	"hanzo.ai/o11y/pkg/queryparser"
	"hanzo.ai/o11y/pkg/sharder"
	"hanzo.ai/o11y/pkg/sharder/noopsharder"
	"hanzo.ai/o11y/pkg/sqlstore"
	"hanzo.ai/o11y/pkg/sqlstore/sqlstoretest"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// This is a test to ensure that all fields of the handlers are initialized.
// It also helps us catch these errors at compile time instead of runtime.
func TestNewHandlers(t *testing.T) {
	sqlstore := sqlstoretest.New(sqlstore.Config{Provider: "sqlite"}, sqlmock.QueryMatcherEqual)
	providerSettings := factorytest.NewSettings()
	sharder, err := noopsharder.New(context.TODO(), providerSettings, sharder.Config{})
	require.NoError(t, err)
	orgGetter := implorganization.NewGetter(implorganization.NewStore(sqlstore), sharder)
	notificationManager := nfmanagertest.NewMock()
	require.NoError(t, err)
	maintenanceStore := sqlalertmanagerstore.NewMaintenanceStore(sqlstore, providerSettings)
	alertmanager, err := o11yalertmanager.New(providerSettings, alertmanager.Config{}, sqlstore, orgGetter, notificationManager, maintenanceStore)
	require.NoError(t, err)
	emailing := emailingtest.New()
	queryParser := queryparser.New(providerSettings)
	require.NoError(t, err)
	tagModule := impltag.NewModule(impltag.NewStore(sqlstore))
	dashboardModule := impldashboard.NewModule(impldashboard.NewStore(sqlstore), providerSettings, nil, orgGetter, queryParser, tagModule)

	flagger, err := flagger.New(context.Background(), instrumentationtest.New().ToProviderSettings(), flagger.Config{}, flagger.MustNewRegistry())
	require.NoError(t, err)

	userRoleStore := impluser.NewUserRoleStore(sqlstore, providerSettings)

	userGetter := impluser.NewGetter(impluser.NewStore(sqlstore, providerSettings), userRoleStore, flagger)

	retentionGetter := implretention.NewGetter(implretention.NewStore(sqlstore))
	modules := NewModules(sqlstore, emailing, providerSettings, orgGetter, alertmanager, nil, nil, nil, nil, nil, nil, queryParser, Config{}, dashboardModule, userGetter, userRoleStore, nil, nil, retentionGetter, flagger, tagModule, nil)

	querierHandler := querier.NewHandler(providerSettings, nil, nil)
	registryHandler := factory.NewHandler(nil)
	handlers := NewHandlers(modules, providerSettings, nil, querierHandler, nil, nil, nil, nil, nil, nil, nil, registryHandler, alertmanager, nil, nil)
	reflectVal := reflect.ValueOf(handlers)
	for i := 0; i < reflectVal.NumField(); i++ {
		f := reflectVal.Field(i)
		assert.False(t, f.IsZero(), "%s handler has not been initialized", reflectVal.Type().Field(i).Name)
	}
}
