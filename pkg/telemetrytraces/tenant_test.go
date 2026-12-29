package telemetrytraces

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"hanzo.ai/o11y/pkg/errors"
	"hanzo.ai/o11y/pkg/flagger/flaggertest"
	"hanzo.ai/o11y/pkg/instrumentation/instrumentationtest"
	"hanzo.ai/o11y/pkg/querybuilder"
	"hanzo.ai/o11y/pkg/types/authtypes"
	qbtypes "hanzo.ai/o11y/pkg/types/querybuildertypes/querybuildertypesv5"
	"hanzo.ai/o11y/pkg/types/telemetrytypes"
	"hanzo.ai/o11y/pkg/types/telemetrytypes/telemetrytypestest"
)

// testTenant is the org the statement tests read as; every event.span read
// they build binds it as `org = ?`.
const testTenant = "acme"

func tenantCtx() context.Context {
	return authtypes.NewContextWithTenant(context.Background(), testTenant)
}

// Every request type reads event.span for exactly one org, and none reads it
// for no org. The trace request type reads spans twice (matching traces and
// their root spans), and both reads are scoped.
func TestSpanReadsAreScopedToTheTenant(t *testing.T) {
	fl := flaggertest.New(t)
	store := telemetrytypestest.NewMockMetadataStore()
	store.KeysMap = buildCompleteFieldKeyMap(time.Date(2024, 1, 15, 10, 0, 0, 0, time.UTC))
	fm := NewFieldMapper()
	cb := NewConditionBuilder(fm)
	rewriter := querybuilder.NewAggExprRewriter(instrumentationtest.New().ToProviderSettings(), nil, fm, cb, nil, fl)
	b := NewTraceQueryStatementBuilder(instrumentationtest.New().ToProviderSettings(), store, fm, cb, rewriter, nil, fl, false, 100000)

	query := qbtypes.QueryBuilderQuery[qbtypes.TraceAggregation]{
		Signal:       telemetrytypes.SignalTraces,
		StepInterval: qbtypes.Step{Duration: 30e9},
		Aggregations: []qbtypes.TraceAggregation{{Expression: "count()"}},
		Limit:        10,
	}
	cases := map[qbtypes.RequestType]int{
		qbtypes.RequestTypeRaw:        1,
		qbtypes.RequestTypeTimeSeries: 1,
		qbtypes.RequestTypeScalar:     1,
		qbtypes.RequestTypeTrace:      2,
	}
	for rt, reads := range cases {
		t.Run(rt.StringValue(), func(t *testing.T) {
			stmt, err := b.Build(tenantCtx(), 1747947419000, 1747983448000, rt, query, nil)
			require.NoError(t, err)
			require.GreaterOrEqual(t, countOf(stmt.Args, testTenant), reads)

			_, err = b.Build(context.Background(), 1747947419000, 1747983448000, rt, query, nil)
			require.Error(t, err)
			require.True(t, errors.Ast(err, errors.TypeForbidden), "a read with no tenant is refused as forbidden, got %v", err)
		})
	}
}

func TestObservationFiltersBeforeMetadata(t *testing.T) {
	fl := flaggertest.New(t)
	store := telemetrytypestest.NewMockMetadataStore()
	fm := NewFieldMapper()
	cb := NewConditionBuilder(fm)
	settings := instrumentationtest.New().ToProviderSettings()
	rewriter := querybuilder.NewAggExprRewriter(settings, nil, fm, cb, nil, fl)
	b := NewTraceQueryStatementBuilder(settings, store, fm, cb, rewriter, nil, fl, false, 100000)
	query := qbtypes.QueryBuilderQuery[qbtypes.TraceAggregation]{
		Signal:       telemetrytypes.SignalTraces,
		SelectFields: []telemetrytypes.TelemetryFieldKey{{Name: "trace_id", FieldContext: telemetrytypes.FieldContextSpan}},
		Filter:       &qbtypes.Filter{Expression: "gen_ai.system EXISTS AND gen_ai.hanzo.org_id = $1"},
		Limit:        10,
	}
	vars := map[string]qbtypes.VariableItem{"1": {Type: qbtypes.DynamicVariableType, Value: "bound-slug"}}
	build := func(ctx context.Context) (*qbtypes.Statement, error) {
		return b.Build(ctx, 1747947419000, 1747983448000, qbtypes.RequestTypeRaw, query, vars)
	}
	stmt, err := build(tenantCtx())
	require.NoError(t, err)
	require.Contains(t, stmt.Query, "mapContains(attributes, 'gen_ai.system')")
	require.Contains(t, stmt.Query, "attributes['gen_ai.hanzo.org_id']")
	require.NotContains(t, stmt.Query, "bound-slug")
	require.Contains(t, stmt.Args, "bound-slug")
	require.Contains(t, stmt.Args, testTenant)

	_, err = build(context.Background())
	require.True(t, errors.Ast(err, errors.TypeForbidden))
	query.Filter.Expression += " AND gen_ai.unknown EXISTS"
	_, err = build(tenantCtx())
	require.True(t, errors.Ast(err, errors.TypeInvalidInput))
}

func TestScalarSpanReadAppliesOffset(t *testing.T) {
	fl := flaggertest.New(t)
	store := telemetrytypestest.NewMockMetadataStore()
	store.KeysMap = buildCompleteFieldKeyMap(time.Date(2024, 1, 15, 10, 0, 0, 0, time.UTC))
	fm := NewFieldMapper()
	cb := NewConditionBuilder(fm)
	rewriter := querybuilder.NewAggExprRewriter(instrumentationtest.New().ToProviderSettings(), nil, fm, cb, nil, fl)
	b := NewTraceQueryStatementBuilder(instrumentationtest.New().ToProviderSettings(), store, fm, cb, rewriter, nil, fl, false, 100000)

	query := qbtypes.QueryBuilderQuery[qbtypes.TraceAggregation]{
		Signal:       telemetrytypes.SignalTraces,
		Aggregations: []qbtypes.TraceAggregation{{Expression: "count()"}},
		Limit:        10,
		Offset:       20,
	}
	stmt, err := b.Build(tenantCtx(), 1747947419000, 1747983448000, qbtypes.RequestTypeScalar, query, nil)
	require.NoError(t, err)
	require.Contains(t, stmt.Query, "LIMIT ? OFFSET ?")
	require.Equal(t, []any{10, 20}, stmt.Args[len(stmt.Args)-2:])
	require.GreaterOrEqual(t, countOf(stmt.Args, testTenant), 1)
}

func countOf(args []any, v any) int {
	n := 0
	for _, a := range args {
		if a == v {
			n++
		}
	}
	return n
}
