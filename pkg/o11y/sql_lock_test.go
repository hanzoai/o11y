package o11y

import (
	"context"
	"database/sql"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/uptrace/bun"
	bunmigrate "github.com/uptrace/bun/migrate"

	apperrors "hanzo.ai/o11y/pkg/errors"
	"hanzo.ai/o11y/pkg/factory/factorytest"
	"hanzo.ai/o11y/pkg/sqlmigrator"
)

// Exercise old and new binaries against the same database. Set the pool
// budget to one so any extra connection held across a migration deadlocks
// until the test deadline instead of silently spending a second session.
func TestSQLMigrationOwnership(t *testing.T) {
	for _, engine := range engines() {
		t.Run(engine.name, func(t *testing.T) {
			store, _ := engine.open(t)
			db := store.SQLDB()
			db.SetMaxOpenConns(1)
			t.Cleanup(func() { require.NoError(t, db.Close()) })
			ctx, stop := context.WithTimeout(t.Context(), 15*time.Second)
			defer stop()
			cfg := sqlmigrator.Config{Lock: sqlmigrator.Lock{Timeout: 250 * time.Millisecond, Interval: 20 * time.Millisecond}}
			var action bunmigrate.MigrationFunc
			step := func(ctx context.Context, b *bun.DB) error { return action(ctx, b) }
			migrations := bunmigrate.NewMigrations()
			migrations.Add(bunmigrate.Migration{Name: "001", Up: step, Down: step})
			old := bunmigrate.NewMigrator(store.BunDB(), migrations, bunmigrate.WithTableName("migration"), bunmigrate.WithLocksTableName("migration_lock"))
			current := sqlmigrator.New(ctx, factorytest.NewSettings(), store, migrations, cfg)
			require.NoError(t, old.Init(ctx))
			owner := func() int64 {
				t.Helper()
				var id int64
				require.NoError(t, db.QueryRowContext(ctx, "SELECT id FROM migration_lock WHERE table_name = 'migration'").Scan(&id))
				return id
			}
			free := func() {
				t.Helper()
				var id int64
				require.ErrorIs(t, db.QueryRowContext(ctx, "SELECT id FROM migration_lock WHERE table_name = 'migration'").Scan(&id), sql.ErrNoRows)
			}

			// No automatic stale-row eviction, even if the competing binary
			// is on the old Bun protocol and no progress is apparent.
			require.NoError(t, old.Lock(ctx))
			first := owner()
			action = func(context.Context, *bun.DB) error { t.Fatal("ran under another owner"); return nil }
			lockErr := current.Migrate(ctx)
			require.True(t, apperrors.Asc(lockErr, apperrors.CodeTimeout), "lock result: %v", lockErr)
			require.Equal(t, first, owner())
			require.NoError(t, old.Unlock(ctx))

			for i, run := range []func(context.Context) error{current.Migrate, current.Rollback} {
				cancelled, cancel := context.WithCancel(ctx)
				action = func(context.Context, *bun.DB) error {
					owner()
					require.Error(t, old.Lock(ctx))
					cancel()
					return cancelled.Err()
				}
				require.ErrorIs(t, run(cancelled), context.Canceled)
				cancel()
				free()
				action = func(context.Context, *bun.DB) error { owner(); return nil }
				require.NoError(t, run(ctx))
				free()
				if i == 0 {
					// With a current schema even a competing writer must not
					// force startup to wait or modify the existing lock.
					require.NoError(t, old.Lock(ctx))
					existing := owner()
					require.NoError(t, current.Migrate(ctx))
					require.Equal(t, existing, owner())
					require.NoError(t, old.Unlock(ctx))
				}
			}

			// Simulate a lost owner and a new admission in this disposable
			// schema. Returning from the old callback must not delete the new row.
			var replacement int64
			callbackErr := errors.New("migration failed")
			action = func(context.Context, *bun.DB) error {
				require.NoError(t, old.Unlock(ctx))
				require.NoError(t, old.Lock(ctx))
				replacement = owner()
				return callbackErr
			}
			err := current.Migrate(ctx)
			require.ErrorIs(t, err, callbackErr)
			require.Equal(t, replacement, owner())
			require.ErrorContains(t, err, "release migration lock")
			require.NoError(t, old.Unlock(ctx))
		})
	}
}
