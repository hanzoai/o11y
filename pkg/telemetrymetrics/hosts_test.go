package telemetrymetrics

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/hanzo-ds/go/lib/driver"
	dsmock "github.com/hanzo-ds/mock"
	"github.com/stretchr/testify/require"
	"hanzo.ai/o11y/pkg/errors"
	"hanzo.ai/o11y/pkg/types/authtypes"
	infra "hanzo.ai/o11y/pkg/types/inframonitoringtypes"
	"hanzo.ai/o11y/pkg/types/metrictypes"
	qb "hanzo.ai/o11y/pkg/types/querybuildertypes/querybuildertypesv5"
)

// Exercise the driver's row decoding and check the scope of every statement,
// including the retention seek, activity window and metadata.
type hostDB struct {
	driver.Conn
	t           *testing.T
	org         string
	first       int64
	queries     int
	unavailable bool
}

func (db *hostDB) scope(ctx context.Context, q string, args []any, position int) {
	db.t.Helper()
	_, bounded := ctx.Deadline()
	require.True(db.t, bounded)
	require.Contains(db.t, q, "FROM event.host")
	require.Contains(db.t, q, "WHERE org = ? AND unix_milli")
	require.NotContains(db.t, q, db.org)
	require.Equal(db.t, db.org, args[position])
	require.Equal(db.t, strings.Count(q, "?"), len(args))
}

func (db *hostDB) QueryRow(ctx context.Context, q string, args ...any) driver.Row {
	db.scope(ctx, q, args, 0)
	require.Contains(db.t, q, "ORDER BY unix_milli LIMIT 1")
	return dsmock.NewRow([]dsmock.ColumnType{{Name: "first", Type: "Int64"}}, []any{db.first})
}

func (db *hostDB) Query(ctx context.Context, q string, args ...any) (driver.Rows, error) {
	db.queries++
	if db.unavailable {
		return nil, context.DeadlineExceeded
	}
	single := []dsmock.ColumnType{{Name: "value", Type: "String"}}
	switch {
	case strings.Contains(q, "GROUP BY name, dimensions"):
		db.scope(ctx, q, args, 1)
		require.Equal(db.t, "host.name", args[0])
		require.Contains(db.t, q, "FROM event.host FINAL WHERE org = ? AND unix_milli >= ? AND unix_milli <= ?")
		require.Contains(db.t, q, "JSONExtractString(labels, 'mountpoint') = '/'")
		require.Contains(db.t, q, "LIMIT")
		require.Equal(db.t, int64(100), args[2])
		require.Equal(db.t, int64(200), args[3])
		cpu, disk := 0.125, 0.625
		if db.org == "org-west" {
			cpu, disk = 0.875, -1
		}
		return dsmock.NewRows([]dsmock.ColumnType{
			{Name: "name", Type: "String"}, {Name: "dimensions", Type: "Array(String)"}, {Name: "os", Type: "String"},
			{Name: "cpu", Type: "Float64"}, {Name: "memory", Type: "Float64"}, {Name: "load", Type: "Float64"}, {Name: "disk", Type: "Float64"},
		}, [][]any{{"shared", []string{"shared"}, "linux", cpu, 0.5, 1.25, disk}}), nil
	case strings.Contains(q, "max(unix_milli)"):
		db.scope(ctx, q, args, 0)
		require.Contains(db.t, q, "unix_milli >= ? AND unix_milli <= ?")
		require.Equal(db.t, (10 * time.Minute).Milliseconds(), args[2].(int64)-args[1].(int64))
		require.Equal(db.t, maxHosts+1, args[3])
		var values [][]any
		if db.org == "org-east" {
			// The sample exactly on the lower bound is active.
			values = [][]any{{"shared", args[1], "", ""}}
		}
		return dsmock.NewRows([]dsmock.ColumnType{
			{Name: "name", Type: "String"}, {Name: "last", Type: "Int64"},
			{Name: "cluster", Type: "String"}, {Name: "node", Type: "String"},
		}, values), nil
	case strings.Contains(q, "DISTINCT metric_name"):
		db.scope(ctx, q, args, 0)
		require.Equal(db.t, []any{HostCPU, HostMemory, HostLoad, HostDisk, HostDisk}, args[3:])
		require.Contains(db.t, q, "JSONExtractString(labels, 'mountpoint') = '/') LIMIT 4")
		require.Equal(db.t, hostWindow.Milliseconds(), args[2].(int64)-args[1].(int64))
		return dsmock.NewRows(single, [][]any{{HostCPU}, {HostLoad}}), nil
	case strings.Contains(q, "JSONExtractKeys"):
		db.scope(ctx, q, args, 0)
		return dsmock.NewRows(single, [][]any{{"host.name"}}), nil
	default:
		db.scope(ctx, q, args, 1)
		require.Equal(db.t, "key'?", args[0])
		require.Equal(db.t, hostWindow.Milliseconds(), args[3].(int64)-args[2].(int64))
		require.Equal(db.t, "search'?", args[4])
		require.Equal(db.t, 5, args[5])
		return dsmock.NewRows(single, [][]any{{"shared"}}), nil
	}
}

func TestHostListAndMetadataBindTenant(t *testing.T) {
	for _, tc := range []struct {
		org    string
		cpu    float64
		disk   float64
		status infra.HostStatus
	}{
		{"org-east", 0.125, 0.625, infra.HostStatusActive},
		{"org-west", 0.875, -1, infra.HostStatusInactive},
	} {
		ctx := authtypes.NewContextWithTenant(t.Context(), tc.org)
		store := NewHostStore(&hostDB{t: t, org: tc.org, first: 110})
		req := &infra.PostableHosts{Start: 100, End: 200, Limit: 5}
		page, err := store.List(ctx, req, nil)
		require.NoError(t, err)
		require.True(t, page.SentAny)
		require.False(t, page.EndTimeBeforeRetention)
		require.Len(t, page.Records, 1)
		row := page.Records[0]
		require.Equal(t, "shared", row.HostName)
		require.Equal(t, tc.status, row.Status)
		require.Equal(t, tc.cpu, row.CPU)
		require.Equal(t, 0.5, row.Memory)
		require.Equal(t, 1.25, row.Load15)
		require.Equal(t, tc.disk, row.DiskUsage)
		require.Equal(t, -1.0, row.Wait)
		req.Filter = &infra.HostFilter{FilterByStatus: infra.HostStatusActive}
		page, err = store.List(ctx, req, nil)
		require.NoError(t, err)
		require.Equal(t, tc.status == infra.HostStatusActive, page.Total == 1)
		keys, err := store.Attributes(ctx, "", "", 0)
		require.NoError(t, err)
		require.Equal(t, []string{"host.name"}, keys)
		values, err := store.Attributes(ctx, "key'?", "search'?", 5)
		require.NoError(t, err)
		require.Equal(t, []string{"shared"}, values)
		metrics, attributes, err := store.Present(ctx)
		require.NoError(t, err)
		require.Equal(t, map[string]bool{HostCPU: true, HostLoad: true}, metrics)
		require.Equal(t, map[string]bool{"host.name": true}, attributes)
	}
}

func TestHostReadsDistinguishRetentionEmptyAndFailure(t *testing.T) {
	ctx := authtypes.NewContextWithTenant(t.Context(), "org-east")
	db := &hostDB{t: t, org: "org-east"}
	store := NewHostStore(db)
	req := &infra.PostableHosts{Start: 100, End: 200, Limit: 5}
	empty, err := store.List(ctx, req, nil)
	require.NoError(t, err)
	require.False(t, empty.SentAny)
	require.False(t, empty.EndTimeBeforeRetention)
	require.NotNil(t, empty.Records)
	db.first = 201
	old, err := store.List(ctx, req, nil)
	require.NoError(t, err)
	require.True(t, old.SentAny)
	require.True(t, old.EndTimeBeforeRetention)
	require.Zero(t, db.queries)

	db.first = 200
	db.unavailable = true
	page, err := store.List(ctx, req, nil)
	require.ErrorIs(t, err, ErrHostMetricsUnavailable)
	require.Nil(t, page)
	keys, err := store.Attributes(ctx, "", "", 0)
	require.ErrorIs(t, err, ErrHostMetricsUnavailable)
	require.Nil(t, keys)
	metrics, attrs, err := store.Present(ctx)
	require.ErrorIs(t, err, ErrHostMetricsUnavailable)
	require.Nil(t, metrics)
	require.Nil(t, attrs)
}

func TestHostFilterInsideTenantScope(t *testing.T) {
	where, err := hostFilter(t.Context(), "host.name = 'shared' OR host.name = 'second'", 100, 200, nil)
	require.NoError(t, err)
	q, args := hostQuery("org-east", 100, 200, []string{"region'?", "zone"}, where)
	require.Contains(t, q, "FROM event.host FINAL WHERE org = ? AND unix_milli >= ? AND unix_milli <= ?) AS samples WHERE")
	require.Contains(t, q, " OR ")
	require.NotContains(t, q, "region")
	require.NotContains(t, q, "shared")
	require.Contains(t, args, "shared")
	require.Contains(t, args, "second")
	require.Equal(t, "region'?", args[0])
	require.Equal(t, "org-east", args[2])
}

func TestHostMetricBuilderUsesOwnedSamples(t *testing.T) {
	builder := &MetricQueryStatementBuilder{}
	ctx := authtypes.NewContextWithTenant(t.Context(), "org-east")
	const start, end = 1704067200000, 1704067500000
	query := qb.QueryBuilderQuery[qb.MetricAggregation]{
		StepInterval: qb.Step{Duration: time.Minute},
		Aggregations: []qb.MetricAggregation{{TimeAggregation: metrictypes.TimeAggregationLatest, SpaceAggregation: metrictypes.SpaceAggregationAvg}},
		GroupBy:      make([]qb.GroupByKey, 1),
	}
	query.GroupBy[0].Name = "host.name"
	for _, metric := range []string{HostCPU, HostMemory, HostDisk, HostLoad} {
		query.Aggregations[0].MetricName = metric
		stmt, err := builder.Build(ctx, start, end, qb.RequestTypeTimeSeries, query, nil)
		require.NoError(t, err)
		require.Contains(t, stmt.Query, "argMax(value, unix_milli) AS per_series_value")
		require.Contains(t, stmt.Query, "avg(per_series_value) AS value")
		require.Contains(t, stmt.Query, "FROM event.host FINAL WHERE org = ?")
		require.Contains(t, stmt.Query, "GROUP BY labels, ts")
		require.NotContains(t, stmt.Query, "JOIN")
		require.Equal(t, []any{"host.name", "org-east", int64(start), int64(end - 1), metric}, stmt.Args[:5])
	}
	_, err := builder.Build(t.Context(), start, end, qb.RequestTypeScalar, query, nil)
	require.True(t, errors.Ast(err, errors.TypeForbidden))
	_, err = builder.Build(ctx, start, end+uint64(hostWindow.Milliseconds()), qb.RequestTypeTimeSeries, query, nil)
	require.True(t, errors.Ast(err, errors.TypeInvalidInput))
	query.Aggregations[0].TimeAggregation = metrictypes.TimeAggregationRate
	_, err = builder.Build(ctx, start, end, qb.RequestTypeTimeSeries, query, nil)
	require.True(t, errors.Ast(err, errors.TypeInvalidInput))
	query.Aggregations[0].TimeAggregation = metrictypes.TimeAggregationAvg
	query.GroupBy[0].Name = "labels"
	_, err = builder.Build(ctx, start, end, qb.RequestTypeTimeSeries, query, nil)
	require.True(t, errors.Ast(err, errors.TypeInvalidInput))
}

func TestHostGroupsIgnoreAbsentGaugesAndSortTies(t *testing.T) {
	g := &hostGroup{}
	g.add(true, [4]float64{0.25, 0, 1, -1})
	g.add(false, [4]float64{-1, 1, 0, 0.5})
	row := g.result()
	require.Equal(t, 1, row.ActiveHostCount)
	require.Equal(t, 1, row.InactiveHostCount)
	require.Equal(t, 0.25, row.CPU)
	require.Equal(t, 0.5, row.Memory)
	require.Equal(t, 0.5, row.Load15)
	require.Equal(t, 0.5, row.DiskUsage)
	order := &qb.OrderBy{Direction: qb.OrderDirectionAsc}
	order.Key.Name = infra.HostsOrderByCPU
	groups := map[string]*hostGroup{}
	for _, name := range []string{"b", "a", "c"} {
		entry := &hostGroup{record: infra.HostRecord{HostName: name}}
		if name != "c" {
			entry.add(true, [4]float64{0.25, -1, -1, -1})
		}
		groups[name] = entry
	}
	out := hostRecords(groups, &infra.PostableHosts{OrderBy: order, Offset: 1, Limit: 2})
	require.Len(t, out, 2)
	require.Equal(t, "b", out[0].HostName)
	require.Equal(t, "c", out[1].HostName)
}
