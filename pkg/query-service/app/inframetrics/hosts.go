package inframetrics

import (
	"context"
	"slices"
	"strings"

	"github.com/hanzo-ds/sqlbuilder"
	"hanzo.ai/o11y/pkg/errors"
	"hanzo.ai/o11y/pkg/query-service/interfaces"
	"hanzo.ai/o11y/pkg/query-service/model"
	v3 "hanzo.ai/o11y/pkg/query-service/model/v3"
	"hanzo.ai/o11y/pkg/telemetrymetrics"
	infra "hanzo.ai/o11y/pkg/types/inframonitoringtypes"
	qb "hanzo.ai/o11y/pkg/types/querybuildertypes/querybuildertypesv5"
	"hanzo.ai/o11y/pkg/types/telemetrytypes"
	"hanzo.ai/o11y/pkg/valuer"
)

// Resource suggestions omit point attributes.
var pointAttrsToIgnore = []string{
	"state",
	"cpu",
	"device",
	"direction",
	"mode",
	"mountpoint",
	"type",
	GetDotMetrics("os_type"),
	GetDotMetrics("process_cgroup"),
	GetDotMetrics("process_command"),
	GetDotMetrics("process_command_line"),
	GetDotMetrics("process_executable_name"),
	GetDotMetrics("process_executable_path"),
	GetDotMetrics("process_owner"),
	GetDotMetrics("process_parent_pid"),
	GetDotMetrics("process_pid"),
}

type HostsRepo struct {
	reader interfaces.Reader
}

func NewHostsRepo(reader interfaces.Reader) *HostsRepo {
	return &HostsRepo{reader: reader}
}

func (h *HostsRepo) hosts() telemetrymetrics.HostStore {
	if h.reader == nil {
		return telemetrymetrics.HostStore{}
	}
	return h.reader.HostMetrics()
}

func (h *HostsRepo) GetHostAttributeKeys(ctx context.Context, _ valuer.UUID, req v3.FilterAttributeKeyRequest) (*v3.FilterAttributeKeyResponse, error) {
	keys, err := h.hosts().Attributes(ctx, "", req.SearchText, req.Limit)
	if err != nil {
		return nil, err
	}
	out := &v3.FilterAttributeKeyResponse{AttributeKeys: []v3.AttributeKey{}}
	for _, key := range keys {
		if !slices.Contains(pointAttrsToIgnore, key) {
			out.AttributeKeys = append(out.AttributeKeys, v3.AttributeKey{
				Key: key, Type: v3.AttributeKeyTypeResource, DataType: v3.AttributeKeyDataTypeString,
			})
		}
	}
	return out, nil
}

func (h *HostsRepo) GetHostAttributeValues(ctx context.Context, _ valuer.UUID, req v3.FilterAttributeValueRequest) (*v3.FilterAttributeValueResponse, error) {
	if req.FilterAttributeKey == "" {
		return nil, errors.NewInvalidInputf(errors.CodeInvalidInput, "attributeKey is required")
	}
	values, err := h.hosts().Attributes(ctx, req.FilterAttributeKey, req.SearchText, req.Limit)
	if err != nil {
		return nil, err
	}
	if req.FilterAttributeKey == infra.HostNameAttrKey {
		values = slices.DeleteFunc(values, func(value string) bool {
			return strings.Contains(value, "k8s-infra-otel-agent")
		})
	}
	return &v3.FilterAttributeValueResponse{StringAttributeValues: values}, nil
}

var hostOperators = map[v3.FilterOperator]qb.FilterOperator{
	v3.FilterOperatorEqual:           qb.FilterOperatorEqual,
	v3.FilterOperatorNotEqual:        qb.FilterOperatorNotEqual,
	v3.FilterOperatorGreaterThan:     qb.FilterOperatorGreaterThan,
	v3.FilterOperatorGreaterThanOrEq: qb.FilterOperatorGreaterThanOrEq,
	v3.FilterOperatorLessThan:        qb.FilterOperatorLessThan,
	v3.FilterOperatorLessThanOrEq:    qb.FilterOperatorLessThanOrEq,
	v3.FilterOperatorIn:              qb.FilterOperatorIn,
	v3.FilterOperatorNotIn:           qb.FilterOperatorNotIn,
	v3.FilterOperatorContains:        qb.FilterOperatorContains,
	v3.FilterOperatorNotContains:     qb.FilterOperatorNotContains,
	v3.FilterOperatorRegex:           qb.FilterOperatorRegexp,
	v3.FilterOperatorNotRegex:        qb.FilterOperatorNotRegexp,
	v3.FilterOperatorLike:            qb.FilterOperatorLike,
	v3.FilterOperatorNotLike:         qb.FilterOperatorNotLike,
	v3.FilterOperatorILike:           qb.FilterOperatorILike,
	v3.FilterOperatorNotILike:        qb.FilterOperatorNotILike,
	v3.FilterOperatorExists:          qb.FilterOperatorExists,
	v3.FilterOperatorNotExists:       qb.FilterOperatorNotExists,
}

func hostFilters(ctx context.Context, filters *v3.FilterSet) (*sqlbuilder.WhereClause, error) {
	if filters == nil || len(filters.Items) == 0 {
		return nil, nil
	}
	if len(filters.Items) > 32 || filters.Validate() != nil {
		return nil, errors.NewInvalidInputf(errors.CodeInvalidInput, "invalid host filters")
	}
	sb := sqlbuilder.NewSelectBuilder()
	conditions := telemetrymetrics.NewConditionBuilder(telemetrymetrics.NewFieldMapper())
	parts := make([]string, 0, len(filters.Items))
	for _, item := range filters.Items {
		op, ok := hostOperators[v3.FilterOperator(strings.ToLower(string(item.Operator)))]
		if !ok || item.Key.Key == "" || len(item.Key.Key) > 255 {
			return nil, errors.NewInvalidInputf(errors.CodeInvalidInput, "invalid host filter")
		}
		field := &telemetrytypes.TelemetryFieldKey{Name: item.Key.Key, FieldContext: telemetrytypes.FieldContextResource, FieldDataType: telemetrytypes.FieldDataTypeString}
		clause, err := conditions.ConditionFor(ctx, 0, 0, field, op, item.Value, sb)
		if err != nil {
			return nil, err
		}
		parts = append(parts, clause)
	}
	join := sb.And
	if filters.Operator == "OR" {
		join = sb.Or
	}
	return sqlbuilder.NewWhereClause().AddWhereExpr(sb.Args, join(parts...)), nil
}

// The older route translates its request and response only. Both host
// surfaces read exactly the same tenant, time range, activity and gauges.
func (h *HostsRepo) GetHostList(ctx context.Context, _ valuer.UUID, req model.HostListRequest) (model.HostListResponse, error) {
	out := model.HostListResponse{}
	where, err := hostFilters(ctx, req.Filters)
	if err != nil {
		return out, err
	}
	in := &infra.PostableHosts{Start: req.Start, End: req.End, Limit: req.Limit, Offset: req.Offset}
	if in.Limit == 0 {
		in.Limit = 10
	}
	for _, key := range req.GroupBy {
		in.GroupBy = append(in.GroupBy, qb.GroupByKey{TelemetryFieldKey: telemetrytypes.TelemetryFieldKey{Name: key.Key}})
	}
	if req.OrderBy != nil {
		in.OrderBy = &qb.OrderBy{Direction: qb.OrderDirectionDesc}
		in.OrderBy.Key.Name = req.OrderBy.ColumnName
		if req.OrderBy.Order == v3.DirectionAsc {
			in.OrderBy.Direction = qb.OrderDirectionAsc
		}
	}
	page, err := h.hosts().List(ctx, in, where)
	if err != nil {
		return out, err
	}
	out.Type = model.ResponseTypeList
	if len(req.GroupBy) != 0 {
		out.Type = model.ResponseTypeGroupedList
	}
	out.SentAnyHostMetricsData = page.SentAny
	out.EndTimeBeforeRetention = page.EndTimeBeforeRetention
	out.ClusterNames, out.NodeNames = page.Clusters, page.Nodes
	out.IsSendingK8SAgentMetrics = len(page.Clusters)+len(page.Nodes) > 0
	out.Total = page.Total
	out.Records = make([]model.HostListRecord, 0, len(page.Records))
	for _, row := range page.Records {
		out.Records = append(out.Records, model.HostListRecord{
			HostName: row.HostName, Active: row.Status == infra.HostStatusActive,
			OS: row.Meta["os.type"], CPU: row.CPU, Memory: row.Memory,
			Wait: row.Wait, Load15: row.Load15, DiskUsage: row.DiskUsage, Meta: row.Meta,
		})
	}
	return out, nil
}
