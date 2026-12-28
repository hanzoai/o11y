package alertmanager

import (
	"context"
	"io"
	"runtime"
	"testing"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"hanzo.ai/o11y/pkg/alertmanager/alertmanagerserver"
	"hanzo.ai/o11y/pkg/alertmanager/nfmanager/nfmanagertest"
	"hanzo.ai/o11y/pkg/errors"
	"hanzo.ai/o11y/pkg/factory"
	"hanzo.ai/o11y/pkg/factory/factorytest"
	"hanzo.ai/o11y/pkg/modules/organization"
	"hanzo.ai/o11y/pkg/types"
	"hanzo.ai/o11y/pkg/types/alertmanagertypes"
	"hanzo.ai/o11y/pkg/types/alertmanagertypes/alertmanagertypestest"
	"hanzo.ai/o11y/pkg/valuer"
)

// once names the one store call that fails, the first time it is made.
type once struct{ call string }

func (o *once) fail(call string) error {
	if o.call != call {
		return nil
	}
	o.call = ""
	return io.ErrUnexpectedEOF
}

type stateStore struct {
	*alertmanagertypestest.StateStore
	once *once
}

func (s stateStore) Get(ctx context.Context, orgID string) (*alertmanagertypes.StoreableState, error) {
	if err := s.once.fail("state"); err != nil {
		return nil, err
	}
	return s.StateStore.Get(ctx, orgID)
}

type configStore struct {
	alertmanagertypes.ConfigStore
	once *once
}

func (s configStore) Get(context.Context, string) (*alertmanagertypes.Config, error) {
	return nil, errors.Newf(errors.TypeNotFound, errors.CodeNotFound, "no config")
}

func (s configStore) Set(context.Context, *alertmanagertypes.Config, ...alertmanagertypes.StoreOption) error {
	return s.once.fail("set")
}

func (s configStore) ListChannels(context.Context, string) ([]*alertmanagertypes.Channel, error) {
	return nil, s.once.fail("channels")
}

func (s configStore) GetMatchers(context.Context, string) (map[string][]string, error) {
	return nil, s.once.fail("matchers")
}

type orgs struct {
	organization.Getter
	org *types.Organization
}

func (o orgs) ListByOwnedKeyRange(context.Context) ([]*types.Organization, error) {
	return []*types.Organization{o.org}, nil
}

type orgList struct {
	organization.Getter
	list []*types.Organization
}

func (o orgList) ListByOwnedKeyRange(context.Context) ([]*types.Organization, error) {
	return o.list, nil
}

func TestSyncServersMultipleOrgsDoNotPanic(t *testing.T) {
	ctx := context.Background()
	fault := &once{}
	settings := factory.NewScopedProviderSettings(factorytest.NewSettings(), "alertmanager")
	orgA := &types.Organization{}
	orgA.ID = valuer.GenerateUUID()
	orgB := &types.Organization{}
	orgB.ID = valuer.GenerateUUID()
	service := New(settings, alertmanagerserver.NewConfig(), stateStore{alertmanagertypestest.NewStateStore(), fault},
		configStore{once: fault}, orgList{list: []*types.Organization{orgA, orgB}}, nfmanagertest.NewMock(), nil)

	require.NoError(t, service.SyncServers(ctx))
	require.NoError(t, service.SyncServers(ctx))
	require.Len(t, service.servers, 2)
	families, err := settings.PrometheusRegisterer().(prometheus.Gatherer).Gather()
	require.NoError(t, err)
	assert.NotEmpty(t, families)
	require.NoError(t, service.Stop(ctx))
}

func TestSyncServersStartsAfterAFailure(t *testing.T) {
	for _, call := range []string{"state", "channels", "matchers", "set"} {
		t.Run(call, func(t *testing.T) {
			ctx := context.Background()
			fault := &once{call: call}
			settings := factory.NewScopedProviderSettings(factorytest.NewSettings(), "alertmanager")
			org := &types.Organization{}
			org.ID = valuer.GenerateUUID()
			service := New(settings, alertmanagerserver.NewConfig(), stateStore{alertmanagertypestest.NewStateStore(), fault},
				configStore{once: fault}, orgs{org: org}, nfmanagertest.NewMock(), nil)
			registry := settings.PrometheusRegisterer().(prometheus.Gatherer)
			goroutines := runtime.NumGoroutine()

			require.NoError(t, service.SyncServers(ctx))
			require.Empty(t, fault.call, "the fault was not reached")
			require.Empty(t, service.servers)
			families, err := registry.Gather()
			require.NoError(t, err)
			assert.Empty(t, families)
			assert.LessOrEqual(t, runtime.NumGoroutine(), goroutines, "goroutines left behind")

			require.NoError(t, service.SyncServers(ctx))
			require.Len(t, service.servers, 1)
			require.NoError(t, service.Stop(ctx))
		})
	}
}
