package rediscache

import (
	"context"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/hanzokv/go/extra/kvotel/v9"
	kv "github.com/hanzokv/go/v9"

	"hanzo.ai/o11y/pkg/cache"
	"hanzo.ai/o11y/pkg/errors"
	"hanzo.ai/o11y/pkg/factory"
	"hanzo.ai/o11y/pkg/types/cachetypes"
	"hanzo.ai/o11y/pkg/valuer"
)

type provider struct {
	client   *kv.Client
	settings factory.ScopedProviderSettings
}

func NewFactory() factory.ProviderFactory[cache.Cache, cache.Config] {
	return factory.NewProviderFactory(factory.MustNewName("redis"), New)
}

func kvOptions(cfg cache.Redis) (*kv.Options, error) {
	host := strings.TrimSpace(cfg.Host)
	if strings.Contains(host, "://") {
		opts, err := kv.ParseURL(host)
		if err != nil {
			return nil, err
		}
		if cfg.Password != "" {
			opts.Password = cfg.Password
		}
		if cfg.DB != 0 {
			opts.DB = cfg.DB
		}
		return opts, nil
	}

	return &kv.Options{
		Addr:     strings.Join([]string{host, fmt.Sprint(cfg.Port)}, ":"),
		Password: cfg.Password,
		DB:       cfg.DB,
	}, nil
}

func New(ctx context.Context, providerSettings factory.ProviderSettings, config cache.Config) (cache.Cache, error) {
	settings := factory.NewScopedProviderSettings(providerSettings, "hanzo.ai/o11y/pkg/cache/rediscache")
	opts, err := kvOptions(config.Redis)
	if err != nil {
		return nil, err
	}
	client := kv.NewClient(opts)

	if err := client.Ping(ctx).Err(); err != nil {
		_ = client.Close()
		return nil, err
	}

	if err := kvotel.InstrumentTracing(client, kvotel.WithTracerProvider(providerSettings.TracerProvider), kvotel.WithDBStatement(true)); err != nil {
		return nil, err
	}

	if err := kvotel.InstrumentMetrics(client, kvotel.WithMeterProvider(providerSettings.MeterProvider)); err != nil {
		return nil, err
	}

	return &provider{client: client, settings: settings}, nil
}

func (c *provider) Set(ctx context.Context, orgID valuer.UUID, cacheKey string, data cachetypes.Cacheable, ttl time.Duration) error {
	return c.client.Set(ctx, strings.Join([]string{orgID.StringValue(), cacheKey}, "::"), data, ttl).Err()
}

func (c *provider) Get(ctx context.Context, orgID valuer.UUID, cacheKey string, dest cachetypes.Cacheable) error {
	err := c.client.Get(ctx, strings.Join([]string{orgID.StringValue(), cacheKey}, "::")).Scan(dest)
	if err != nil {
		if errors.Is(err, kv.Nil) {
			return errors.Newf(errors.TypeNotFound, errors.CodeNotFound, "key miss")
		}

		return err
	}

	return nil
}

func (c *provider) Delete(ctx context.Context, orgID valuer.UUID, cacheKey string) {
	c.DeleteMany(ctx, orgID, []string{cacheKey})
}

func (c *provider) DeleteMany(ctx context.Context, orgID valuer.UUID, cacheKeys []string) {
	updatedCacheKeys := []string{}
	for _, cacheKey := range cacheKeys {
		updatedCacheKeys = append(updatedCacheKeys, strings.Join([]string{orgID.StringValue(), cacheKey}, "::"))
	}

	if err := c.client.Del(ctx, updatedCacheKeys...).Err(); err != nil {
		c.settings.Logger().ErrorContext(ctx, "error deleting cache keys", slog.Any("cache_keys", cacheKeys), errors.Attr(err))
	}
}
