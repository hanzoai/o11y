package app

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/hanzo-ds/go/lib/driver"
	dsmock "github.com/hanzo-ds/mock"
	"github.com/stretchr/testify/require"
	"hanzo.ai/o11y/pkg/factory"
	"hanzo.ai/o11y/pkg/http/render"
	"hanzo.ai/o11y/pkg/modules/inframonitoring"
	"hanzo.ai/o11y/pkg/modules/inframonitoring/implinframonitoring"
	"hanzo.ai/o11y/pkg/query-service/app/inframetrics"
	"hanzo.ai/o11y/pkg/query-service/interfaces"
	"hanzo.ai/o11y/pkg/telemetrymetrics"
	"hanzo.ai/o11y/pkg/types/authtypes"
)

type hostReader struct {
	interfaces.Reader
	driver.Conn
	t *testing.T
}

func (r *hostReader) HostMetrics() telemetrymetrics.HostStore {
	return telemetrymetrics.NewHostStore(r)
}

func (r *hostReader) QueryRow(_ context.Context, _ string, args ...any) driver.Row {
	require.Equal(r.t, "east", args[0])
	return dsmock.NewRow([]dsmock.ColumnType{{Name: "first", Type: "Int64"}}, []any{int64(100)})
}

func (r *hostReader) Query(_ context.Context, sql string, args ...any) (driver.Rows, error) {
	if strings.Contains(sql, "max(unix_milli)") {
		require.Equal(r.t, "east", args[0])
		return dsmock.NewRows([]dsmock.ColumnType{
			{Name: "name", Type: "String"}, {Name: "last", Type: "Int64"},
			{Name: "cluster", Type: "String"}, {Name: "node", Type: "String"},
		}, [][]any{{"shared", args[2], "", ""}}), nil
	}
	require.Equal(r.t, []any{"host.name", "east", int64(100), int64(200)}, args[:4])
	return dsmock.NewRows([]dsmock.ColumnType{
		{Name: "name", Type: "String"}, {Name: "dimensions", Type: "Array(String)"}, {Name: "os", Type: "String"},
		{Name: "cpu", Type: "Float64"}, {Name: "memory", Type: "Float64"}, {Name: "load", Type: "Float64"}, {Name: "disk", Type: "Float64"},
	}, [][]any{{"shared", []string{"shared"}, "linux", 0.0, 0.5, 1.25, 0.625}}), nil
}

// Platform omits the optional limit. A missing metric differs from a real zero.
func TestHostListReturnsNativeGauges(t *testing.T) {
	api := &APIHandler{hostsRepo: inframetrics.NewHostsRepo(&hostReader{t: t})}
	ctx := authtypes.NewContextWithClaims(t.Context(), authtypes.Claims{OrgID: "00000000-0000-4000-8000-000000000001"})
	ctx = authtypes.NewContextWithTenant(ctx, "east")
	body := `{"start":100,"end":200,"filters":{"op":"AND","items":[]}}`
	req := httptest.NewRequestWithContext(ctx, http.MethodPost, "/v1/o11y/hosts/list", strings.NewReader(body))
	req.Header.Set("X-Org-Id", "west")
	out := httptest.NewRecorder()
	api.getHostList(out, req)
	require.Equal(t, http.StatusOK, out.Code, out.Body.String())
	var response struct {
		Data struct {
			Records []json.RawMessage `json:"records"`
		} `json:"data"`
	}
	require.NoError(t, json.Unmarshal(out.Body.Bytes(), &response))
	require.Len(t, response.Data.Records, 1)
	require.JSONEq(t, `{
		"hostName":"shared","active":true,"os":"linux","cpu":0,"memory":0.5,"wait":-1,
		"load15":1.25,"diskUsage":0.625,"meta":{"host.name":"shared","os.type":"linux"}
	}`, string(response.Data.Records[0]))
}

// Both APIs must refuse before any storage read, including enrichment and
// setup checks. Nil stores turn an attempted read into a test failure.
func TestHostReadsRequireScopedMetrics(t *testing.T) {
	api := &APIHandler{hostsRepo: inframetrics.NewHostsRepo(nil)}
	module := implinframonitoring.NewModule(nil, nil, nil, nil, factory.ProviderSettings{}, inframonitoring.Config{})
	infra := implinframonitoring.NewHandler(module)
	const body = `{"start":1,"end":2,"limit":10}`
	for _, op := range []struct {
		method, path string
		handler      http.HandlerFunc
	}{
		{http.MethodGet, "/hosts/attribute_keys?dataSource=metrics", api.getHostAttributeKeys},
		{http.MethodGet, "/hosts/attribute_values?dataSource=metrics&attributeKey=host.name&searchText=shared", api.getHostAttributeValues},
		{http.MethodPost, "/hosts/list", api.getHostList},
		{http.MethodPost, "/infra_monitoring/hosts", infra.ListHosts},
		{http.MethodGet, "/infra_monitoring/checks?type=hosts", infra.GetChecks},
	} {
		t.Run(op.path, func(t *testing.T) {
			for _, tc := range []struct {
				tenant, org string
				want        int
				code        string
			}{
				{"", "", http.StatusUnauthorized, "unauthenticated"},
				{"east", "malformed", http.StatusBadRequest, "invalid_valuer"},
				{"", "00000000-0000-4000-8000-000000000001", http.StatusForbidden, "forbidden"},
				{"edge", "00000000-0000-4000-8000-000000000001", http.StatusServiceUnavailable, "host_metrics_unavailable"},
				{"cloud", "00000000-0000-4000-8000-000000000002", http.StatusServiceUnavailable, "host_metrics_unavailable"},
			} {
				ctx := t.Context()
				if tc.org != "" {
					ctx = authtypes.NewContextWithClaims(ctx, authtypes.Claims{OrgID: tc.org})
				}
				if tc.tenant != "" {
					ctx = authtypes.NewContextWithTenant(ctx, tc.tenant)
				}
				req := httptest.NewRequestWithContext(ctx, op.method, "/v1/o11y"+op.path, strings.NewReader(body))
				req.Header.Set("X-Org-Id", "admin")
				out := httptest.NewRecorder()
				op.handler(out, req)

				require.Equal(t, tc.want, out.Code, out.Body.String())
				require.Equal(t, tc.code, render.ErrorCodeFromBody(out.Body.Bytes()))
				require.NotContains(t, out.Body.String(), `"data"`)
				require.NotContains(t, out.Body.String(), "shared")
				require.NotContains(t, out.Body.String(), "metric_attribute")
			}
		})
	}
}
