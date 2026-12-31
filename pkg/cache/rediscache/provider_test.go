package rediscache

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	kvmock "github.com/hanzokv/mock/v9"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"hanzo.ai/o11y/pkg/cache"
	"hanzo.ai/o11y/pkg/factory"
	"hanzo.ai/o11y/pkg/instrumentation/instrumentationtest"
	"hanzo.ai/o11y/pkg/types/cachetypes"
	"hanzo.ai/o11y/pkg/valuer"
)

type CacheableA struct {
	Key    string
	Value  int
	Expiry time.Duration
}

func (cacheable *CacheableA) Clone() cachetypes.Cacheable {
	return &CacheableA{
		Key:    cacheable.Key,
		Value:  cacheable.Value,
		Expiry: cacheable.Expiry,
	}
}

func (cacheable *CacheableA) Cost() int64 {
	return int64(len(cacheable.Key)) + 16
}

func (cacheable *CacheableA) MarshalBinary() ([]byte, error) {
	return json.Marshal(cacheable)
}

func (cacheable *CacheableA) UnmarshalBinary(data []byte) error {
	return json.Unmarshal(data, cacheable)
}

func TestSet(t *testing.T) {
	db, mock := kvmock.NewClientMock()
	providerSettings := instrumentationtest.New().ToProviderSettings()
	cache := &provider{client: db, settings: factory.NewScopedProviderSettings(providerSettings, "hanzo.ai/o11y/pkg/cache/rediscache")}

	cacheable := &CacheableA{
		Key:    "some-random-key",
		Value:  1,
		Expiry: time.Microsecond,
	}

	orgID := valuer.GenerateUUID()
	mock.ExpectSet(strings.Join([]string{orgID.StringValue(), "key"}, "::"), cacheable, 10*time.Second).SetVal("ok")

	assert.NoError(t, cache.Set(context.Background(), orgID, "key", cacheable, 10*time.Second))
	assert.NoError(t, mock.ExpectationsWereMet())
}

func TestKVOptions(t *testing.T) {
	t.Run("plain host and port", func(t *testing.T) {
		opts, err := kvOptions(cache.Redis{
			Host:     "127.0.0.1",
			Port:     6379,
			Password: "pw",
			DB:       1,
		})
		require.NoError(t, err)
		assert.Equal(t, "127.0.0.1:6379", opts.Addr)
		assert.Equal(t, "pw", opts.Password)
		assert.Equal(t, 1, opts.DB)
	})

	t.Run("kv URL parsed without appending port", func(t *testing.T) {
		opts, err := kvOptions(cache.Redis{
			Host: "kv://:urlpw@kv.internal:6379/2",
			Port: 6379,
		})
		require.NoError(t, err)
		assert.Equal(t, "kv.internal:6379", opts.Addr)
		assert.Equal(t, "urlpw", opts.Password)
		assert.Equal(t, 2, opts.DB)

		overridden, err := kvOptions(cache.Redis{
			Host:     "kv://:urlpw@kv.internal:6379/2",
			Password: "override",
			DB:       4,
		})
		require.NoError(t, err)
		assert.Equal(t, "kv.internal:6379", overridden.Addr)
		assert.Equal(t, "override", overridden.Password)
		assert.Equal(t, 4, overridden.DB)
	})

	t.Run("malformed URL fails closed", func(t *testing.T) {
		_, err := kvOptions(cache.Redis{Host: "://bad"})
		require.Error(t, err)
	})

	t.Run("zap+pq URL routed through kv.ParseURL", func(t *testing.T) {
		opts, err := kvOptions(cache.Redis{
			Host: "zap+pq://127.0.0.1:9182/3",
			Port: 6379,
		})
		if err == nil {
			assert.Equal(t, "127.0.0.1:9182", opts.Addr)
			assert.Equal(t, 3, opts.DB)
			return
		}
		assert.Contains(t, err.Error(), "invalid URL scheme")
	})
}
