package telemetrymetrics

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"math"
	"slices"
	"sort"
	"strings"
	"time"

	datastore "github.com/hanzo-ds/go"
	"github.com/hanzo-ds/sqlbuilder"
	"hanzo.ai/o11y/pkg/datastoresql"
	"hanzo.ai/o11y/pkg/errors"
	"hanzo.ai/o11y/pkg/querybuilder"
	"hanzo.ai/o11y/pkg/types/authtypes"
	infra "hanzo.ai/o11y/pkg/types/inframonitoringtypes"
	"hanzo.ai/o11y/pkg/types/metrictypes"
	qb "hanzo.ai/o11y/pkg/types/querybuildertypes/querybuildertypesv5"
	"hanzo.ai/o11y/pkg/types/telemetrytypes"
)

const (
	hostTable  = DBName + "." + HostTableName
	maxHosts   = 20000
	hostWindow = 30 * 24 * time.Hour
)

// HostStore serves both generations of the host API. A zero value is an
// unavailable store. Every statement binds the authenticated tenant.
type HostStore struct {
	db datastore.Conn
}

func NewHostStore(db datastore.Conn) HostStore { return HostStore{db: db} }

type HostPage struct {
	infra.Hosts
	SentAny  bool
	Clusters []string
	Nodes    []string
}

func (s HostStore) owner(ctx context.Context) (string, error) {
	org, err := authtypes.TenantFromContext(ctx)
	if err != nil {
		return "", err
	}
	if s.db == nil {
		return "", ErrHostMetricsUnavailable
	}
	return org, nil
}

func hostError(ctx context.Context, err error) error {
	if ctx.Err() == nil {
		slog.ErrorContext(ctx, "host metrics read failed", errors.Attr(err))
	}
	return ErrHostMetricsUnavailable
}

// The first retained sample is a prefix seek on (org, unix_milli). An
// unavailable table is an error. Only a successful empty seek means no data.
func (s HostStore) first(ctx context.Context, org string, now int64) (int64, error) {
	var first int64
	err := s.db.QueryRow(ctx, "SELECT ifNull(minOrNull(unix_milli), toInt64(0)) FROM (SELECT unix_milli FROM "+hostTable+
		" WHERE org = ? AND unix_milli <= ? ORDER BY unix_milli LIMIT 1)", org, now).Scan(&first)
	if err != nil {
		return 0, hostError(ctx, err)
	}
	return first, nil
}

func (s HostStore) active(ctx context.Context, org string, now int64, page *HostPage) (map[string]bool, error) {
	rows, err := s.db.Query(ctx, `SELECT JSONExtractString(labels, 'host.name') AS name, max(unix_milli),
		argMax(JSONExtractString(labels, 'k8s.cluster.name'), unix_milli),
		argMax(JSONExtractString(labels, 'k8s.node.name'), unix_milli)
		FROM `+hostTable+` WHERE org = ? AND unix_milli >= ? AND unix_milli <= ?
		GROUP BY name LIMIT ?`, org, now-(10*time.Minute).Milliseconds(), now, maxHosts+1)
	if err != nil {
		return nil, hostError(ctx, err)
	}
	defer rows.Close()
	active := make(map[string]bool)
	clusters, nodes := make(map[string]bool), make(map[string]bool)
	for rows.Next() {
		var name, cluster, node string
		var last int64
		if err := rows.Scan(&name, &last, &cluster, &node); err != nil {
			return nil, hostError(ctx, err)
		}
		if len(active) >= maxHosts {
			return nil, ErrHostMetricsUnavailable
		}
		active[name] = true
		if last >= now-(5*time.Minute).Milliseconds() && strings.Contains(name, "-otel-agent") {
			if cluster != "" && !clusters[cluster] {
				page.Clusters = append(page.Clusters, cluster)
				clusters[cluster] = true
			}
			if node != "" && !nodes[node] {
				page.Nodes = append(page.Nodes, node)
				nodes[node] = true
			}
		}
	}
	if err := rows.Err(); err != nil {
		return nil, hostError(ctx, err)
	}
	slices.Sort(page.Clusters)
	slices.Sort(page.Nodes)
	return active, nil
}

// Filters run on an already scoped subquery. They can only see the row's
// own labels. No lookup of keys in unscoped series metadata is needed.
func hostFilter(ctx context.Context, expression string, start, end int64, variables map[string]qb.VariableItem) (*sqlbuilder.WhereClause, error) {
	if len(expression) > 4096 {
		return nil, errors.NewInvalidInputf(errors.CodeInvalidInput, "host filter is too long")
	}
	fields := map[string][]*telemetrytypes.TelemetryFieldKey{}
	for _, key := range querybuilder.QueryStringToKeysSelectors(expression) {
		field := key.FieldContext
		if field == telemetrytypes.FieldContextUnspecified {
			field = telemetrytypes.FieldContextResource
		}
		if field != telemetrytypes.FieldContextResource && field != telemetrytypes.FieldContextAttribute {
			continue
		}
		fields[key.Name] = []*telemetrytypes.TelemetryFieldKey{{
			Name: key.Name, FieldContext: field, FieldDataType: telemetrytypes.FieldDataTypeString,
		}}
	}
	mapper := NewFieldMapper()
	cond, err := querybuilder.PrepareWhereClause(expression, querybuilder.FilterExprVisitorOpts{
		Context: ctx, Logger: slog.Default(), FieldMapper: mapper, ConditionBuilder: NewConditionBuilder(mapper),
		FieldKeys: fields, Variables: variables, FullTextColumn: &telemetrytypes.TelemetryFieldKey{Name: "host.name", FieldContext: telemetrytypes.FieldContextResource},
		StartNs: querybuilder.ToNanoSecs(uint64(start)), EndNs: querybuilder.ToNanoSecs(uint64(end)),
	})
	if err != nil {
		return nil, err
	}
	if cond.IsEmpty() {
		return nil, errors.NewInvalidInputf(errors.CodeInvalidInput, "invalid host filter")
	}
	return cond.WhereClause, nil
}

func hostSamples(org string, start, end int64) *sqlbuilder.SelectBuilder {
	src := sqlbuilder.NewSelectBuilder()
	src.Select("labels", "metric_name", "value", "unix_milli").From(hostTable + " FINAL")
	src.Where(src.E("org", org), src.GE("unix_milli", start), src.LE("unix_milli", end))
	return src
}

func hostQuery(org string, start, end int64, keys []string, where *sqlbuilder.WhereClause) (string, []any) {
	src := hostSamples(org, start, end)
	sb := sqlbuilder.NewSelectBuilder()
	dimensions := make([]string, len(keys))
	for i, k := range keys {
		dimensions[i] = "JSONExtractString(labels, " + sb.Var(k) + ")"
	}
	sb.Select("JSONExtractString(labels, 'host.name') AS name", "["+strings.Join(dimensions, ", ")+"] AS dimensions",
		"argMax(JSONExtractString(labels, 'os.type'), unix_milli)",
		"ifNotFinite(avgIf(value, metric_name = '"+HostCPU+"'), -1)",
		"ifNotFinite(avgIf(value, metric_name = '"+HostMemory+"'), -1)",
		"ifNotFinite(avgIf(value, metric_name = '"+HostLoad+"'), -1)",
		"ifNotFinite(avgIf(value, metric_name = '"+HostDisk+"' AND JSONExtractString(labels, 'mountpoint') = '/'), -1)")
	sb.From(sb.BuilderAs(src, "samples"))
	if where != nil {
		sb.AddWhereClause(where)
	}
	sb.GroupBy("name", "dimensions").Limit(maxHosts + 1)
	return sb.BuildWithFlavor(datastoresql.Flavor)
}

// hostRange is the temporal step of a metrics builder query. The host
// table already has the series identity, so it needs no series join.
func (b *MetricQueryStatementBuilder) hostRange(ctx context.Context, start, end uint64, query qb.QueryBuilderQuery[qb.MetricAggregation], variables map[string]qb.VariableItem) (*qb.Statement, error) {
	org, err := authtypes.TenantFromContext(ctx)
	if err != nil {
		return nil, err
	}
	agg := query.Aggregations[0]
	step := uint64(query.StepInterval.Seconds())
	if step == 0 || step > uint64(hostWindow.Seconds()) || end > math.MaxInt64 || end <= start || end-start > uint64(hostWindow.Milliseconds()) || len(query.GroupBy) > 8 {
		return nil, errors.NewInvalidInputf(errors.CodeInvalidInput, "invalid host time range, step or group count")
	}
	if !agg.SpaceAggregation.IsValid() || agg.SpaceAggregation.IsPercentile() || agg.TimeAggregation == metrictypes.TimeAggregationRate || agg.TimeAggregation == metrictypes.TimeAggregationIncrease {
		return nil, errors.NewInvalidInputf(errors.CodeInvalidInput, "unsupported aggregation for a host gauge")
	}
	column, err := AggregationColumnForSamplesTable(HostTableName, metrictypes.Unspecified, agg.TimeAggregation)
	if err != nil {
		return nil, err
	}
	start, end = querybuilder.AdjustedMetricTimeRange(start, end, step, query)
	if end <= start {
		return nil, errors.NewInvalidInputf(errors.CodeInvalidInput, "empty host interval")
	}
	// Query range uses an exclusive upper bound. Host samples have exact
	// millisecond timestamps, unlike the hourly generic series rows.
	src := hostSamples(org, int64(start), min(int64(end)-1, time.Now().UnixMilli()))
	src.Where(src.E("metric_name", agg.MetricName))
	sb := sqlbuilder.NewSelectBuilder()
	sb.Select(fmt.Sprintf("toStartOfInterval(toDateTime(intDiv(unix_milli, 1000)), toIntervalSecond(%d)) AS ts", step))
	seen := map[string]bool{"ts": true, "labels": true, "value": true, "unix_milli": true, "metric_name": true, "per_series_value": true}
	for _, key := range query.GroupBy {
		if key.Name == "" || len(key.Name) > 255 || strings.ContainsAny(key.Name, "$?") || seen[key.Name] {
			return nil, errors.NewInvalidInputf(errors.CodeInvalidInput, "invalid host grouping key")
		}
		seen[key.Name] = true
		sb.SelectMore("JSONExtractString(labels, " + sb.Var(key.Name) + ") AS " + querybuilder.QuoteIdent(key.Name))
	}
	sb.SelectMore(column + " AS per_series_value")
	sb.From(sb.BuilderAs(src, "samples"))
	if query.Filter != nil && strings.TrimSpace(query.Filter.Expression) != "" {
		where, err := hostFilter(ctx, query.Filter.Expression, int64(start), int64(end), variables)
		if err != nil {
			return nil, err
		}
		sb.AddWhereClause(where)
	}
	sb.GroupBy("labels", "ts")
	sql, args := sb.BuildWithFlavor(datastoresql.Flavor)
	spatial, spatialArgs := b.buildSpatialAggregationCTE(ctx, start, end, query, nil)
	return b.BuildFinalSelect([]string{"__temporal_aggregation_cte AS (" + sql + ")", spatial}, [][]any{args, spatialArgs}, query)
}

type hostGroup struct {
	record infra.HostRecord
	total  [4]float64
	n      [4]int
}

func (g *hostGroup) add(active bool, values [4]float64) {
	if active {
		g.record.ActiveHostCount++
	} else {
		g.record.InactiveHostCount++
	}
	for i, v := range values {
		if v >= 0 {
			g.total[i] += v
			g.n[i]++
		}
	}
}

func (g *hostGroup) result() infra.HostRecord {
	r := g.record
	if r.HostName != "" {
		r.Status = infra.HostStatusInactive
		if g.record.ActiveHostCount > 0 {
			r.Status = infra.HostStatusActive
		}
	}
	for i, target := range []*float64{&r.CPU, &r.Memory, &r.Load15, &r.DiskUsage} {
		*target = -1
		if g.n[i] > 0 {
			*target = g.total[i] / float64(g.n[i])
		}
	}
	r.Wait = -1 // hanzod does not emit CPU wait.
	return r
}

func (s HostStore) List(ctx context.Context, req *infra.PostableHosts, where *sqlbuilder.WhereClause) (*HostPage, error) {
	org, err := s.owner(ctx)
	if err != nil {
		return nil, err
	}
	if err := req.Validate(); err != nil {
		return nil, err
	}
	if req.End-req.Start > hostWindow.Milliseconds() || len(req.GroupBy) > 8 {
		return nil, errors.NewInvalidInputf(errors.CodeInvalidInput, "host queries allow at most 30 days and 8 group keys")
	}
	if req.Filter != nil && strings.TrimSpace(req.Filter.Expression) != "" {
		where, err = hostFilter(ctx, req.Filter.Expression, req.Start, req.End, nil)
		if err != nil {
			return nil, err
		}
	}
	page := &HostPage{Hosts: infra.Hosts{Type: infra.ResponseTypeList, Records: []infra.HostRecord{}}}
	keys := []string{infra.HostNameAttrKey}
	if len(req.GroupBy) > 0 {
		page.Type = infra.ResponseTypeGroupedList
		keys = make([]string, len(req.GroupBy))
		for i, key := range req.GroupBy {
			if key.Name == "" || len(key.Name) > 255 {
				return nil, errors.NewInvalidInputf(errors.CodeInvalidInput, "invalid host group key")
			}
			keys[i] = key.Name
		}
	}

	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	now := time.Now().UnixMilli()
	first, err := s.first(ctx, org, now)
	if err != nil {
		return nil, err
	}
	page.SentAny = first > 0
	page.EndTimeBeforeRetention = page.SentAny && req.End < first
	if !page.SentAny || page.EndTimeBeforeRetention {
		return page, nil
	}
	active, err := s.active(ctx, org, now, page)
	if err != nil {
		return nil, err
	}
	query, args := hostQuery(org, req.Start, min(req.End, now), keys, where)
	rows, err := s.db.Query(ctx, query, args...)
	if err != nil {
		return nil, hostError(ctx, err)
	}
	defer rows.Close()
	groups := map[string]*hostGroup{}
	read := 0
	for rows.Next() {
		read++
		if read > maxHosts {
			return nil, errors.NewInvalidInputf(errors.CodeInvalidInput, "narrow the host query")
		}
		var host, os string
		var dimensions []string
		var values [4]float64
		if err := rows.Scan(&host, &dimensions, &os, &values[0], &values[1], &values[2], &values[3]); err != nil {
			return nil, hostError(ctx, err)
		}
		if host == "" || len(dimensions) != len(keys) {
			return nil, ErrHostMetricsUnavailable
		}
		if req.Filter != nil && !req.Filter.FilterByStatus.IsZero() && (req.Filter.FilterByStatus == infra.HostStatusActive) != active[host] {
			continue
		}
		key := dimensions[0]
		if len(dimensions) > 1 {
			encoded, err := json.Marshal(dimensions)
			if err != nil {
				return nil, hostError(ctx, err)
			}
			key = string(encoded)
		}
		g := groups[key]
		if g == nil {
			meta := make(map[string]string, len(keys)+1)
			for i, k := range keys {
				meta[k] = dimensions[i]
			}
			if os != "" {
				meta["os.type"] = os
			}
			g = &hostGroup{record: infra.HostRecord{Meta: meta, HostName: meta[infra.HostNameAttrKey]}}
			groups[key] = g
		} else if g.record.Meta["os.type"] != os {
			delete(g.record.Meta, "os.type")
		}
		g.add(active[host], values)
	}
	if err := rows.Err(); err != nil {
		return nil, hostError(ctx, err)
	}
	page.Total = len(groups)
	page.Records = hostRecords(groups, req)
	return page, nil
}

func hostRecords(groups map[string]*hostGroup, req *infra.PostableHosts) []infra.HostRecord {
	column, ascending := infra.HostsOrderByCPU, false
	if req.OrderBy != nil {
		column, ascending = req.OrderBy.Key.Name, req.OrderBy.Direction == qb.OrderDirectionAsc
	}
	score := func(r infra.HostRecord) float64 {
		switch column {
		case infra.HostsOrderByMemory:
			return r.Memory
		case infra.HostsOrderByLoad15:
			return r.Load15
		case infra.HostsOrderByDiskUsage:
			return r.DiskUsage
		case infra.HostsOrderByWait:
			return r.Wait
		default:
			return r.CPU
		}
	}
	ids := make([]string, 0, len(groups))
	for id, group := range groups {
		ids = append(ids, id)
		group.record = group.result()
	}
	sort.Slice(ids, func(i, j int) bool {
		a, b := groups[ids[i]].record, groups[ids[j]].record
		if column == infra.HostNameAttrKey {
			if a.HostName == b.HostName {
				return ids[i] < ids[j]
			}
			return (a.HostName < b.HostName) == ascending
		}
		x, y := score(a), score(b)
		if x == y {
			return ids[i] < ids[j]
		}
		if x < 0 || y < 0 {
			return y < 0
		}
		return (x < y) == ascending
	})
	offset := min(req.Offset, len(ids))
	ids = ids[offset:min(offset+req.Limit, len(ids))]
	records := make([]infra.HostRecord, 0, len(ids))
	for _, id := range ids {
		records = append(records, groups[id].record)
	}
	return records
}

// Attributes lists recent keys, or the values for one key. All user input
// is bound as data, including the JSON path and substring.
func (s HostStore) Attributes(ctx context.Context, key, search string, limit int) ([]string, error) {
	org, err := s.owner(ctx)
	if err != nil {
		return nil, err
	}
	if limit == 0 {
		limit = 50
	}
	if limit < 0 || limit > 1000 || len(key) > 255 || len(search) > 512 {
		return nil, errors.NewInvalidInputf(errors.CodeInvalidInput, "invalid host attribute query")
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	now := time.Now()
	field := "arrayJoin(JSONExtractKeys(labels))"
	var args []any
	if key != "" {
		field = "JSONExtractString(labels, ?)"
		args = append(args, key)
	}
	query := "SELECT DISTINCT attr FROM (SELECT " + field + " AS attr FROM " + hostTable +
		" WHERE org = ? AND unix_milli BETWEEN ? AND ?) WHERE attr != '' AND positionCaseInsensitiveUTF8(attr, ?) > 0 ORDER BY attr LIMIT ?"
	args = append(args, org, now.Add(-hostWindow).UnixMilli(), now.UnixMilli(), search, limit)
	rows, err := s.db.Query(ctx, query, args...)
	if err != nil {
		return nil, hostError(ctx, err)
	}
	defer rows.Close()
	out := []string{}
	for rows.Next() {
		var value string
		if err := rows.Scan(&value); err != nil {
			return nil, hostError(ctx, err)
		}
		out = append(out, value)
	}
	if err := rows.Err(); err != nil {
		return nil, hostError(ctx, err)
	}
	return out, nil
}

func (s HostStore) Present(ctx context.Context) (map[string]bool, map[string]bool, error) {
	org, err := s.owner(ctx)
	if err != nil {
		return nil, nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	now := time.Now()
	// Stop once every gauge has been found. A separate data volume cannot
	// satisfy the root filesystem check.
	rows, err := s.db.Query(ctx, "SELECT DISTINCT metric_name FROM "+hostTable+
		" WHERE org = ? AND unix_milli BETWEEN ? AND ? AND metric_name IN (?, ?, ?, ?)"+
		" AND (metric_name != ? OR JSONExtractString(labels, 'mountpoint') = '/') LIMIT 4",
		org, now.Add(-hostWindow).UnixMilli(), now.UnixMilli(), HostCPU, HostMemory, HostLoad, HostDisk, HostDisk)
	if err != nil {
		return nil, nil, hostError(ctx, err)
	}
	defer rows.Close()
	metrics := make(map[string]bool)
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			return nil, nil, hostError(ctx, err)
		}
		if IsHostMetric(name) {
			metrics[name] = true
		}
	}
	if err := rows.Err(); err != nil {
		return nil, nil, hostError(ctx, err)
	}
	return metrics, map[string]bool{infra.HostNameAttrKey: len(metrics) > 0}, nil
}
