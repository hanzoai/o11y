package datastorereader

import (
	"context"
	"testing"

	"github.com/DATA-DOG/go-sqlmock"
	datastore "github.com/hanzo-ds/go"
	dsmock "github.com/hanzo-ds/mock"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"hanzo.ai/o11y/pkg/errors"
	"hanzo.ai/o11y/pkg/instrumentation/instrumentationtest"
	"hanzo.ai/o11y/pkg/telemetrystore"
	"hanzo.ai/o11y/pkg/telemetrystore/telemetrystoretest"
	"hanzo.ai/o11y/pkg/types/authtypes"
)

func TestHostMetricsUseTenantAttributes(t *testing.T) {
	store := telemetrystoretest.New(telemetrystore.Config{}, sqlmock.QueryMatcherEqual)
	r := &DatastoreReader{db: store.Datastore(), logger: instrumentationtest.New().Logger()}
	names := []string{"system.cpu.time"}
	ctx := authtypes.NewContextWithTenant(context.Background(), "acme")
	org := datastore.Named("org", "acme")

	store.Mock().ExpectQuery("SELECT DISTINCT attr_string_value FROM event.metric_attribute WHERE org = @org AND metric_name IN @metricNames AND attr_name = @attrName AND last_reported_unix_milli >= @sinceUnixMilli").
		WithArgs(org, datastore.Named("metricNames", names), datastore.Named("attrName", "host.name"), datastore.Named("sinceUnixMilli", int64(10))).
		WillReturnRows(dsmock.NewRows([]dsmock.ColumnType{{Name: "attr_string_value", Type: "String"}}, [][]any{{"host-a"}}))
	active, err := r.GetActiveHostsFromMetricMetadata(ctx, names, "host.name", 10)
	require.NoError(t, err)
	require.Equal(t, map[string]bool{"host-a": true}, active)

	store.Mock().ExpectQuery("SELECT count(*) AS cnt, min(first_reported_unix_milli) AS min_first_reported FROM event.metric_attribute WHERE org = @org AND metric_name IN @metric_names").
		WithArgs(org, datastore.Named("metric_names", names)).
		WillReturnRows(dsmock.NewRows([]dsmock.ColumnType{{Name: "cnt", Type: "UInt64"}, {Name: "min_first_reported", Type: "UInt64"}}, [][]any{{uint64(1), uint64(7)}}))
	count, first, err := r.GetMetricsExistenceAndEarliestTime(ctx, names)
	require.NoError(t, err)
	require.Equal(t, uint64(1), count)
	require.Equal(t, uint64(7), first)
	require.NoError(t, store.Mock().ExpectationsWereMet())
}

func TestHostMetricsRequireTenant(t *testing.T) {
	r := &DatastoreReader{}
	names := []string{"system.cpu.time"}
	_, err := r.GetActiveHostsFromMetricMetadata(context.Background(), names, "host.name", 10)
	require.True(t, errors.Ast(err, errors.TypeForbidden))
	_, _, err = r.GetMetricsExistenceAndEarliestTime(context.Background(), names)
	require.True(t, errors.Ast(err, errors.TypeForbidden))
}

type GetStatusFiltersTest struct {
	query        string
	statusParams []string
	excludeMap   map[string]struct{}
	expected     string
}

func TestGetStatusFilters(t *testing.T) {
	assert := assert.New(t)
	var tests = []GetStatusFiltersTest{
		{"", make([]string, 0), map[string]struct{}{}, ""},
		{"test", []string{"error"}, map[string]struct{}{}, "test AND hasError = true"},
		{"test", []string{"ok"}, map[string]struct{}{}, "test AND hasError = false"},
		{"test", []string{"error"}, map[string]struct{}{"status": {}}, "test AND hasError = false"},
		{"test", []string{"ok"}, map[string]struct{}{"status": {}}, "test AND hasError = true"},
		{"test", []string{"error", "ok"}, map[string]struct{}{}, "test"},
	}
	for _, test := range tests {
		assert.Equal(getStatusFilters(test.query, test.statusParams, test.excludeMap), test.expected)
	}
}
