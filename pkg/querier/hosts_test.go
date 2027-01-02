package querier

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/hanzo-ds/go/lib/driver"
	dsmock "github.com/hanzo-ds/mock"
	"github.com/stretchr/testify/require"
	"hanzo.ai/o11y/pkg/errors"
	"hanzo.ai/o11y/pkg/flagger/flaggertest"
	"hanzo.ai/o11y/pkg/instrumentation/instrumentationtest"
	"hanzo.ai/o11y/pkg/telemetrymetrics"
	"hanzo.ai/o11y/pkg/telemetrystore"
	"hanzo.ai/o11y/pkg/types/authtypes"
	"hanzo.ai/o11y/pkg/types/metrictypes"
	qb "hanzo.ai/o11y/pkg/types/querybuildertypes/querybuildertypesv5"
	"hanzo.ai/o11y/pkg/types/telemetrytypes"
	"hanzo.ai/o11y/pkg/valuer"
)

const hostStart int64 = 1704067200000

type hostStore struct {
	telemetrystore.TelemetryStore
	driver.Conn
	t       *testing.T
	org     string
	metric  string
	queries int
	fail    bool
}

func (s *hostStore) Datastore() driver.Conn { return s }

func (s *hostStore) Query(ctx context.Context, sql string, args ...any) (driver.Rows, error) {
	s.queries++
	t := s.t
	_, bounded := ctx.Deadline()
	require.True(t, bounded)
	require.Contains(t, sql, "FROM event.host FINAL WHERE org = ? AND unix_milli >= ? AND unix_milli <= ? AND metric_name = ?")
	require.NotContains(t, sql, "event.series")
	require.NotContains(t, sql, "event.metric")
	require.NotContains(t, sql, "shared")
	require.NotContains(t, sql, s.org)
	require.Contains(t, sql, "avg(value) AS per_series_value")
	require.Contains(t, sql, "avg(per_series_value) AS value")
	require.Equal(t, strings.Count(sql, "?"), len(args))
	require.Equal(t, []any{s.org, hostStart, hostStart + 299999, s.metric}, args[:4])
	require.Contains(t, args, "shared")
	if s.metric == telemetrymetrics.HostDisk {
		require.Contains(t, sql, "mountpoint")
		require.Contains(t, args, "/")
	} else {
		require.NotContains(t, sql, "mountpoint")
	}
	if s.fail {
		return nil, context.DeadlineExceeded
	}
	value := 0.75
	if s.metric == telemetrymetrics.HostLoad {
		value = 2.75
	}
	if s.org == "org-west" {
		value = 0.5
	}
	return dsmock.NewRows([]dsmock.ColumnType{{Name: "ts", Type: "DateTime"}, {Name: "value", Type: "Float64"}},
		[][]any{{time.UnixMilli(hostStart + 60000), value}}), nil
}

// Decode the same v1 payload sent by prepareQueryRangePayloadV5.
func hostChart(t *testing.T, metric string) *qb.QueryRangeRequest {
	t.Helper()
	filter := "host.name = 'shared'"
	if metric == telemetrymetrics.HostDisk {
		filter += " AND mountpoint = '/'"
	}
	body := fmt.Sprintf(`{
		"schemaVersion":"v1","start":%d,"end":%d,"requestType":"time_series",
		"compositeQuery":{"queries":[{"type":"builder_query","spec":{
			"name":"A","signal":"metrics","source":"","stepInterval":60,"disabled":false,
			"filter":{"expression":%q},
			"aggregations":[{"metricName":%q,"timeAggregation":"avg","spaceAggregation":"avg"}]
		}}]},
		"formatOptions":{"formatTableResultForUI":false,"fillGaps":false},"variables":{}
	}`, hostStart, hostStart+300000, filter, metric)
	var req qb.QueryRangeRequest
	require.NoError(t, json.Unmarshal([]byte(body), &req))
	return &req
}

// A nil metadata store and an unimplemented cache catch accidental fallback.
func TestHostQueryRange(t *testing.T) {
	for _, metric := range []string{telemetrymetrics.HostCPU, telemetrymetrics.HostMemory, telemetrymetrics.HostLoad, telemetrymetrics.HostDisk} {
		t.Run(metric, func(t *testing.T) {
			testHostQueryRange(t, metric)
		})
	}
}

func testHostQueryRange(t *testing.T, metric string) {
	settings := instrumentationtest.New().ToProviderSettings()
	flags := flaggertest.New(t)
	store := &hostStore{t: t, metric: metric}
	mapper := telemetrymetrics.NewFieldMapper()
	builder := telemetrymetrics.NewMetricQueryStatementBuilder(settings, nil, mapper, telemetrymetrics.NewConditionBuilder(mapper), flags)
	q := New(settings, store, nil, nil, nil, nil, nil, builder, nil, nil, struct{ BucketCache }{}, flags, 0)
	id := valuer.GenerateUUID()
	_, err := q.QueryRange(t.Context(), id, hostChart(t, metric))
	require.True(t, errors.Ast(err, errors.TypeForbidden))
	require.Zero(t, store.queries)
	east := 0.75
	if metric == telemetrymetrics.HostLoad {
		east = 2.75
	}
	for _, tc := range []struct {
		org   string
		value float64
	}{{"org-east", east}, {"org-west", 0.5}} {
		store.org = tc.org
		ctx := authtypes.NewContextWithTenant(t.Context(), tc.org)
		preview, err := q.QueryRangePreview(ctx, id, hostChart(t, metric), qb.QueryRangePreviewOptions{})
		require.NoError(t, err)
		require.Contains(t, preview.CompositeQuery, "A")
		require.NoError(t, preview.CompositeQuery["A"].Error)
		resp, err := q.QueryRange(ctx, id, hostChart(t, metric))
		require.NoError(t, err)
		require.Len(t, resp.Data.Results, 1)
		series := resp.Data.Results[0].(*qb.TimeSeriesData)
		require.Len(t, series.Aggregations, 1)
		require.Len(t, series.Aggregations[0].Series, 1)
		points := series.Aggregations[0].Series[0].Values
		require.Len(t, points, 1)
		require.Equal(t, tc.value, points[0].Value)
	}
	require.Equal(t, 2, store.queries)
	store.fail = true
	resp, err := q.QueryRange(authtypes.NewContextWithTenant(t.Context(), store.org), id, hostChart(t, metric))
	require.Nil(t, resp)
	require.ErrorIs(t, err, telemetrymetrics.ErrHostMetricsUnavailable)
}

type hostMetadata struct {
	telemetrytypes.MetadataStore
	names []string
}

func (m *hostMetadata) FetchTemporalityAndTypeMulti(_ context.Context, _ valuer.UUID, _, _ uint64, names ...string) (map[string]metrictypes.Temporality, map[string]metrictypes.Type, map[string]bool, error) {
	m.names = names
	types := map[string]metrictypes.Type{}
	for _, name := range names {
		types[name] = metrictypes.GaugeType
	}
	return nil, types, nil, nil
}

func TestHostResolutionSkipsOnlyNativeGauges(t *testing.T) {
	m := &hostMetadata{}
	q := &querier{metadataStore: m, logger: instrumentationtest.New().Logger()}
	ctx := authtypes.NewContextWithTenant(t.Context(), "org-east")
	queries := hostChart(t, telemetrymetrics.HostLoad).CompositeQuery.Queries
	for _, name := range []string{"system.cpu.load_average.1m", "system.cpu.load_average.5m"} {
		queries = append(queries, qb.QueryEnvelope{Type: qb.QueryTypeBuilder, Spec: qb.QueryBuilderQuery[qb.MetricAggregation]{Name: name, Signal: telemetrytypes.SignalMetrics, Aggregations: []qb.MetricAggregation{{MetricName: name}}}})
	}
	missing, warnings, err := q.resolveMetricMetadata(ctx, valuer.GenerateUUID(), queries, 100, 200)
	require.NoError(t, err)
	require.Empty(t, missing)
	require.Empty(t, warnings)
	require.Equal(t, []string{"system.cpu.load_average.1m", "system.cpu.load_average.5m"}, m.names)
	agg := queries[0].Spec.(qb.QueryBuilderQuery[qb.MetricAggregation]).Aggregations[0]
	require.Equal(t, metrictypes.GaugeType, agg.Type)
	require.Equal(t, metrictypes.Unspecified, agg.Temporality)
	require.False(t, agg.Reduced)
}
