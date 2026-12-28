package alertmanagerserver

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"testing"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"hanzo.ai/o11y/pkg/alertmanager/nfmanager/nfmanagertest"
	"hanzo.ai/o11y/pkg/types/alertmanagertypes"
	"hanzo.ai/o11y/pkg/types/alertmanagertypes/alertmanagertypestest"
)

// flakyStateStore fails its first read.
type flakyStateStore struct {
	*alertmanagertypestest.StateStore
	failed bool
}

func (s *flakyStateStore) Get(ctx context.Context, orgID string) (*alertmanagertypes.StoreableState, error) {
	if !s.failed {
		s.failed = true
		return nil, io.ErrUnexpectedEOF
	}
	return s.StateStore.Get(ctx, orgID)
}

func TestNewAgainAfterFailedStateRead(t *testing.T) {
	registry := prometheus.NewRegistry()
	store := &flakyStateStore{StateStore: alertmanagertypestest.NewStateStore()}
	start := func() (*Server, error) {
		return New(context.Background(), slog.New(slog.DiscardHandler), registry, NewConfig(), "1", store, nfmanagertest.NewMock(), newTestMaintenanceStore())
	}

	_, err := start()
	require.True(t, errors.Is(err, io.ErrUnexpectedEOF), "got %v", err)
	families, err := registry.Gather()
	require.NoError(t, err)
	assert.Empty(t, families)

	server, err := start()
	require.NoError(t, err)
	require.NoError(t, server.Stop(context.Background()))
}

func TestNewDispatcherMetricsIsIdempotent(t *testing.T) {
	registry := prometheus.NewRegistry()
	wrapped := prometheus.WrapRegistererWith(prometheus.Labels{"component": "alertmanager"}, registry)

	first := NewDispatcherMetrics(true, wrapped)
	second := NewDispatcherMetrics(true, wrapped)
	require.Same(t, first.aggrGroups, second.aggrGroups)
	require.Same(t, first.processingDuration, second.processingDuration)
	require.Same(t, first.aggrGroupLimitReached, second.aggrGroupLimitReached)
}
