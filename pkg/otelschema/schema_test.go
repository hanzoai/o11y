package otelschema

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestJSONSubColumnIndexExprAndUnfold(t *testing.T) {
	tests := []struct {
		name           string
		baseCol        string
		path           string
		dataType       string
		wantExpr       string
		wantColumnExpr string
	}{
		{
			name:           "simple string",
			baseCol:        BodyV2Column,
			path:           "user.name",
			dataType:       "String",
			wantExpr:       "lower(assumeNotNull(dynamicElement(body_v2.user.name, 'String')))",
			wantColumnExpr: "body_v2.user.name",
		},
		{
			name:           "simple int64",
			baseCol:        BodyV2Column,
			path:           "user.address.zip",
			dataType:       "Int64",
			wantExpr:       "assumeNotNull(dynamicElement(body_v2.user.address.zip, 'Int64'))",
			wantColumnExpr: "body_v2.user.address.zip",
		},
		{
			name:           "hyphenated string",
			baseCol:        BodyV2Column,
			path:           "http-status",
			dataType:       "String",
			wantExpr:       "lower(assumeNotNull(dynamicElement(body_v2.`http-status`, 'String')))",
			wantColumnExpr: "body_v2.`http-status`",
		},
		{
			name:           "nested hyphenated float64",
			baseCol:        BodyPromotedColumn,
			path:           "response.time-taken",
			dataType:       "Float64",
			wantExpr:       "assumeNotNull(dynamicElement(body_promoted.response.`time-taken`, 'Float64'))",
			wantColumnExpr: "body_promoted.response.`time-taken`",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			expr := JSONSubColumnIndexExpr(tc.baseCol, tc.path, tc.dataType)
			require.Equal(t, tc.wantExpr, expr)

			colExpr, colType, err := UnfoldJSONSubColumnIndexExpr(expr)
			require.NoError(t, err)
			require.Equal(t, tc.wantColumnExpr, colExpr)
			require.Equal(t, tc.dataType, colType)
		})
	}
}

func TestAlterTableAddIndexSQL(t *testing.T) {
	stmt := AlterTableAddIndex{
		Database: "event",
		Table:    "log",
		Index: Index{
			Name:        JSONSubColumnIndexName(BodyV2Column, "user.name", "String", IndexTypeNGramBF),
			Expression:  JSONSubColumnIndexExpr(BodyV2Column, "user.name", "String"),
			Type:        "ngrambf_v1(4, 1024, 3, 0)",
			Granularity: 1,
		},
	}.OnCluster("cluster")

	require.Equal(t,
		"ALTER TABLE event.log ON CLUSTER cluster ADD INDEX IF NOT EXISTS body_v2_user_name_string_ngrambf_v1_idx lower(assumeNotNull(dynamicElement(body_v2.user.name, 'String'))) TYPE ngrambf_v1(4, 1024, 3, 0) GRANULARITY 1",
		stmt.ToSQL(),
	)
}

func TestIsCardinal(t *testing.T) {
	require.False(t, IsCardinal("user.name"))
	require.False(t, IsCardinal("http.status_code"))
	require.False(t, IsCardinal("service.version"))
	require.True(t, IsCardinal("users.550e8400-e29b-41d4-a716-446655440000.name"))
	require.True(t, IsCardinal("orders.12345.total"))
	require.True(t, IsCardinal("hosts.192.168.1.1"))
	require.True(t, IsCardinal("req.deadbeef01"))
	require.True(t, IsCardinal("user.alice@example.com"))
}
