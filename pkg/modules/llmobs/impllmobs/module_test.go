package impllmobs

import (
	"testing"

	"hanzo.ai/o11y/pkg/flagger/flaggertest"
	"hanzo.ai/o11y/pkg/instrumentation/instrumentationtest"
	"hanzo.ai/o11y/pkg/querybuilder"
	"hanzo.ai/o11y/pkg/telemetrytraces"
	"hanzo.ai/o11y/pkg/types/authtypes"
	"hanzo.ai/o11y/pkg/types/llmobstypes"
	qbtypes "hanzo.ai/o11y/pkg/types/querybuildertypes/querybuildertypesv5"
	"hanzo.ai/o11y/pkg/types/telemetrytypes/telemetrytypestest"
)

func TestViewsWithoutIndexedFields(t *testing.T) {
	fields := telemetrytraces.NewFieldMapper()
	conditions := telemetrytraces.NewConditionBuilder(fields)
	settings := instrumentationtest.New().ToProviderSettings()
	flags := flaggertest.New(t)
	aggs := querybuilder.NewAggExprRewriter(settings, nil, fields, conditions, nil, flags)
	builder := telemetrytraces.NewTraceQueryStatementBuilder(settings, telemetrytypestest.NewMockMetadataStore(), fields, conditions, aggs, nil, flags, false, 0)
	ctx := authtypes.NewContextWithTenant(t.Context(), "test")
	q := &llmobstypes.ViewQuery{OrgSlug: "test"}
	for name, req := range map[string]*qbtypes.QueryRangeRequest{
		"observations": buildObservationsQuery(q),
		"traces":       buildTracesQuery(q),
		"sessions":     buildSessionsQuery(q),
		"users":        buildUsersQuery(q),
	} {
		t.Run(name, func(t *testing.T) {
			spec := req.CompositeQuery.Queries[0].Spec.(qbtypes.QueryBuilderQuery[qbtypes.TraceAggregation])
			_, err := builder.Build(ctx, req.Start, req.End, req.RequestType, spec, req.Variables)
			if err != nil {
				t.Fatal(err)
			}
		})
	}
}
