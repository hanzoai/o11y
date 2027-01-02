package datastorereader

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"hanzo.ai/o11y/pkg/errors"
	"hanzo.ai/o11y/pkg/types/authtypes"
)

func TestHostMetricsRequireTenant(t *testing.T) {
	r := &DatastoreReader{}
	store := r.HostMetrics()
	_, err := store.Attributes(context.Background(), "", "", 10)
	require.True(t, errors.Ast(err, errors.TypeForbidden))
	_, _, err = store.Present(context.Background())
	require.True(t, errors.Ast(err, errors.TypeForbidden))
	_, err = store.List(context.Background(), nil, nil)
	require.True(t, errors.Ast(err, errors.TypeForbidden))
	_, err = store.Attributes(authtypes.NewContextWithTenant(t.Context(), "acme"), "", "", 10)
	require.True(t, errors.Ast(err, errors.TypeUnavailable))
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
