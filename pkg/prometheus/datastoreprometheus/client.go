package datastoreprometheus

import (
	"context"
	"fmt"
	"math"
	"strconv"
	"strings"
	"sync"

	"github.com/prometheus/prometheus/model/labels"
	promValue "github.com/prometheus/prometheus/model/value"
	"github.com/prometheus/prometheus/storage"
	"hanzo.ai/o11y/pkg/errors"
	"hanzo.ai/o11y/pkg/factory"
	"hanzo.ai/o11y/pkg/query-service/constants"
	"hanzo.ai/o11y/pkg/telemetrystore"
	"hanzo.ai/o11y/pkg/types/ctxtypes"
	"hanzo.ai/o11y/pkg/types/instrumentationtypes"
	"hanzo.ai/o11y/pkg/types/telemetrytypes"
)

type client struct {
	settings       factory.ScopedProviderSettings
	telemetryStore telemetrystore.TelemetryStore
	seriesCache    *seriesCache
}

func newClient(settings factory.ScopedProviderSettings, telemetryStore telemetrystore.TelemetryStore) *client {
	return &client{
		settings:       settings,
		telemetryStore: telemetryStore,
		seriesCache:    newSeriesCache(defaultSeriesCacheMaxEntries, defaultSeriesCacheTTL),
	}
}

// NewQueryable returns a native storage.Queryable backed directly by the datastore.
func NewQueryable(settings factory.ScopedProviderSettings, telemetryStore telemetrystore.TelemetryStore) storage.Queryable {
	return &queryable{reader: newClient(settings, telemetryStore)}
}

func (client *client) Read(ctx context.Context, q *query, sortSeries bool) (storage.SeriesSet, error) {
	if len(q.Matchers) == 2 {
		var hasJob bool
		var queryString string
		for _, m := range q.Matchers {
			if m.Type == labels.MatchEqual && m.Name == "job" && m.Value == "rawsql" {
				hasJob = true
			}
			if m.Type == labels.MatchEqual && m.Name == "query" {
				queryString = m.Value
			}
		}

		if hasJob && queryString != "" {
			res, err := client.queryRaw(ctx, queryString, q.EndTimestampMs)
			if err != nil {
				return nil, err
			}

			return toSeriesSet(sortSeries, res), nil
		}
	}

	var metricName string
	for _, matcher := range q.Matchers {
		if matcher.Name == "__name__" {
			metricName = matcher.Value
		}
	}

	datastoreQuery, args, err := client.queryToDatastoreQuery(ctx, q, metricName, false)
	if err != nil {
		return nil, err
	}

	var fingerprints map[uint64][]labels.Label
	if client.seriesCache != nil {
		start, end, tableName := getStartAndEndAndTableName(q.StartTimestampMs, q.EndTimestampMs)
		cacheKey := buildSeriesCacheKey(ctx, metricName, tableName, start, end, !constants.IsDotMetricsEnabled, q.Matchers)
		fingerprints, err = client.seriesCache.getOrLoad(ctx, cacheKey, func(loadCtx context.Context) (map[uint64][]labels.Label, error) {
			return client.getFingerprintsFromDatastoreQuery(loadCtx, datastoreQuery, args)
		})
	} else {
		fingerprints, err = client.getFingerprintsFromDatastoreQuery(ctx, datastoreQuery, args)
	}
	if err != nil {
		return nil, err
	}
	if len(fingerprints) == 0 {
		return storage.EmptySeriesSet(), nil
	}

	datastoreSubQuery, args, err := client.queryToDatastoreQuery(ctx, q, metricName, true)
	if err != nil {
		return nil, err
	}

	timeseries, err := client.querySamples(ctx, q.StartTimestampMs, q.EndTimestampMs, fingerprints, metricName, datastoreSubQuery, args)
	if err != nil {
		return nil, err
	}

	return toSeriesSet(sortSeries, timeseries), nil
}

func (c *client) ReadMultiple(ctx context.Context, queries []*query, sortSeries bool) (storage.SeriesSet, error) {
	if len(queries) == 0 {
		return storage.EmptySeriesSet(), nil
	}
	if len(queries) == 1 {
		return c.Read(ctx, queries[0], sortSeries)
	}

	type result struct {
		ss  storage.SeriesSet
		err error
	}

	results := make([]result, len(queries))
	var wg sync.WaitGroup
	wg.Add(len(queries))
	for i, q := range queries {
		go func(i int, q *query) {
			defer wg.Done()
			ss, err := c.Read(ctx, q, sortSeries)
			results[i] = result{ss, err}
		}(i, q)
	}
	wg.Wait()

	sets := make([]storage.SeriesSet, 0, len(queries))
	for _, r := range results {
		if r.err != nil {
			return nil, r.err
		}
		sets = append(sets, r.ss)
	}
	return storage.NewMergeSeriesSet(sets, 0, storage.ChainedSeriesMerge), nil
}

func (client *client) queryToDatastoreQuery(_ context.Context, q *query, metricName string, subQuery bool) (string, []any, error) {
	var datastoreQuery string
	var conditions []string
	var argCount = 0
	var selectString = "fingerprint, any(labels)"
	if subQuery {
		argCount = 1
		selectString = "fingerprint"
	}

	start, end, tableName := getStartAndEndAndTableName(q.StartTimestampMs, q.EndTimestampMs)

	var args []any
	conditions = append(conditions, fmt.Sprintf("metric_name = $%d", argCount+1))
	conditions = append(conditions, "temporality IN ['Cumulative', 'Unspecified']")
	conditions = append(conditions, fmt.Sprintf("unix_milli >= %d AND unix_milli < %d", start, end))

	normalized := !constants.IsDotMetricsEnabled

	conditions = append(conditions, fmt.Sprintf("__normalized = %v", normalized))

	args = append(args, metricName)
	for _, m := range q.Matchers {
		switch m.Type {
		case labels.MatchEqual:
			conditions = append(conditions, fmt.Sprintf("JSONExtractString(labels, $%d) = $%d", argCount+2, argCount+3))
		case labels.MatchNotEqual:
			conditions = append(conditions, fmt.Sprintf("JSONExtractString(labels, $%d) != $%d", argCount+2, argCount+3))
		case labels.MatchRegexp:
			conditions = append(conditions, fmt.Sprintf("match(JSONExtractString(labels, $%d), $%d)", argCount+2, argCount+3))
		case labels.MatchNotRegexp:
			conditions = append(conditions, fmt.Sprintf("not match(JSONExtractString(labels, $%d), $%d)", argCount+2, argCount+3))
		default:
			return "", nil, errors.NewInvalidInputf(errors.CodeInvalidInput, "unsupported or invalid matcher type: %s", m.Type.String())
		}
		args = append(args, m.Name, m.Value)
		argCount += 2
	}

	whereClause := strings.Join(conditions, " AND ")

	datastoreQuery = fmt.Sprintf(`SELECT %s FROM %s.%s WHERE %s GROUP BY fingerprint`, selectString, databaseName, tableName, whereClause)

	return datastoreQuery, args, nil
}

func (client *client) getFingerprintsFromDatastoreQuery(ctx context.Context, query string, args []any) (map[uint64][]labels.Label, error) {
	ctx = client.withDatastorePrometheusContext(ctx, "getFingerprintsFromDatastoreQuery")
	rows, err := client.telemetryStore.Datastore().Query(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	fingerprints := make(map[uint64][]labels.Label)

	var fingerprint uint64
	var labelString string
	for rows.Next() {
		if err = rows.Scan(&fingerprint, &labelString); err != nil {
			return nil, err
		}

		lbls, _, err := unmarshalLabels(labelString, fingerprint)
		if err != nil {
			return nil, err
		}

		fingerprints[fingerprint] = lbls
	}

	if err := rows.Err(); err != nil {
		return nil, err
	}

	return fingerprints, nil
}

// buildSamplesQuery renders the samples SQL (and args) that fetches data
// points for the series selected by subQuery.
func buildSamplesQuery(start int64, end int64, metricName string, subQuery string, args []any) (string, []any) {
	argCount := len(args)

	query := fmt.Sprintf(`
		SELECT metric_name, fingerprint, unix_milli, value, flags
			FROM %s.%s
			WHERE metric_name = $1 AND fingerprint GLOBAL IN (%s) AND unix_milli >= $%s AND unix_milli <= $%s ORDER BY fingerprint, unix_milli;`,
		databaseName, samplesTableName, subQuery, strconv.Itoa(argCount+2), strconv.Itoa(argCount+3))
	query = strings.TrimSpace(query)

	allArgs := append([]any{metricName}, args...)
	allArgs = append(allArgs, start, end)
	return query, allArgs
}

func (client *client) querySamples(ctx context.Context, start int64, end int64, fingerprints map[uint64][]labels.Label, metricName string, subQuery string, args []any) ([]*timeSeries, error) {
	ctx = client.withDatastorePrometheusContext(ctx, "querySamples")

	query, allArgs := buildSamplesQuery(start, end, metricName, subQuery, args)

	rows, err := client.telemetryStore.Datastore().Query(ctx, query, allArgs...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var res []*timeSeries
	var ts *timeSeries
	var fingerprint, prevFingerprint uint64
	var timestampMs, prevTimestamp int64
	var value float64
	var flags uint32

	prevTimestamp = math.MinInt64

	for rows.Next() {
		if err := rows.Scan(&metricName, &fingerprint, &timestampMs, &value, &flags); err != nil {
			return nil, err
		}

		if fingerprint != prevFingerprint {
			prevFingerprint = fingerprint
			if ts != nil {
				res = append(res, ts)
			}

			ts = &timeSeries{
				Labels: fingerprints[fingerprint],
			}
			prevTimestamp = math.MinInt64
		}

		if flags&1 == 1 {
			value = math.Float64frombits(promValue.StaleNaN)
		}

		if timestampMs == prevTimestamp {
			continue
		}
		prevTimestamp = timestampMs

		ts.Samples = append(ts.Samples, floatSample{
			Timestamp: timestampMs,
			Value:     value,
		})
	}

	if ts != nil {
		res = append(res, ts)
	}

	if err := rows.Err(); err != nil {
		return nil, err
	}

	return res, nil
}

func (client *client) queryRaw(ctx context.Context, query string, ts int64) ([]*timeSeries, error) {
	ctx = client.withDatastorePrometheusContext(ctx, "queryRaw")

	rows, err := client.telemetryStore.Datastore().Query(ctx, query)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	columns := rows.Columns()
	var res []*timeSeries
	targets := make([]any, len(columns))
	for i := range targets {
		targets[i] = new(scanner)
	}

	for rows.Next() {
		if err = rows.Scan(targets...); err != nil {
			return nil, err
		}

		lbls := make([]labels.Label, 0, len(columns))
		var value float64
		for i, c := range columns {
			v := targets[i].(*scanner)
			switch c {
			case "value":
				value = v.f
			default:
				lbls = append(lbls, labels.Label{
					Name:  c,
					Value: v.s,
				})
			}
		}

		res = append(res, &timeSeries{
			Labels: lbls,
			Samples: []floatSample{{
				Value:     value,
				Timestamp: ts,
			}},
		})
	}
	if err = rows.Err(); err != nil {
		return nil, err
	}

	return res, nil
}

func (client *client) withDatastorePrometheusContext(ctx context.Context, functionName string) context.Context {
	comments := map[string]string{
		instrumentationtypes.TelemetrySignal:  telemetrytypes.SignalMetrics.StringValue(),
		instrumentationtypes.CodeNamespace:    "datastore-prometheus",
		instrumentationtypes.CodeFunctionName: functionName,
	}
	return ctxtypes.NewContextWithCommentVals(ctx, comments)
}
