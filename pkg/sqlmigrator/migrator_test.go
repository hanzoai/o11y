package sqlmigrator

import (
	"context"
	"database/sql/driver"
	"errors"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/stretchr/testify/require"
	"github.com/uptrace/bun"
	"github.com/uptrace/bun/migrate"

	"hanzo.ai/o11y/pkg/factory"
	"hanzo.ai/o11y/pkg/factory/factorytest"
	"hanzo.ai/o11y/pkg/instrumentation/instrumentationtest"
	"hanzo.ai/o11y/pkg/sqlmigration"
	"hanzo.ai/o11y/pkg/sqlmigration/sqlmigrationtest"
	"hanzo.ai/o11y/pkg/sqlstore"
	"hanzo.ai/o11y/pkg/sqlstore/sqlstoretest"
)

func TestMigratorWithSqliteAndNoopMigration(t *testing.T) {
	ctx := context.Background()
	sqlstoreConfig := sqlstore.Config{
		Provider: "sqlite",
	}

	migrationConfig := Config{
		Lock: Lock{
			Timeout:  10 * time.Second,
			Interval: 1 * time.Second,
		},
	}

	providerSettings := instrumentationtest.New().ToProviderSettings()
	sqlstore := sqlstoretest.New(sqlstoreConfig, sqlmock.QueryMatcherRegexp)
	migrator := New(
		ctx,
		providerSettings,
		sqlstore,
		sqlmigration.MustNew(ctx, providerSettings, sqlmigration.Config{}, factory.MustNewNamedMap(sqlmigrationtest.NoopMigrationFactory())),
		migrationConfig,
	)

	sqlstore.Mock().ExpectExec("CREATE TABLE IF NOT EXISTS migration (.+)").WillReturnResult(driver.ResultNoRows)
	sqlstore.Mock().ExpectExec("CREATE TABLE IF NOT EXISTS migration_lock (.+)").WillReturnResult(driver.ResultNoRows)
	sqlstore.Mock().ExpectQuery("(.+) FROM migration").WillReturnRows(sqlstore.Mock().NewRows([]string{"id"}))
	sqlstore.Mock().ExpectQuery("INSERT INTO migration_lock (.+)").WillReturnRows(sqlstore.Mock().NewRows([]string{"id"}).AddRow(1))
	sqlstore.Mock().ExpectQuery("(.+) FROM migration").WillReturnRows(sqlstore.Mock().NewRows([]string{"id"}).AddRow(1))
	sqlstore.Mock().ExpectQuery("INSERT INTO migration (.+)").WillReturnRows(sqlstore.Mock().NewRows([]string{"id", "migrated_at"}).AddRow(1, time.Now()))

	sqlstore.Mock().ExpectExec("DELETE FROM migration_lock WHERE table_name = .migration. AND id = 1").WillReturnResult(sqlmock.NewResult(0, 1))

	require.NoError(t, migrator.Migrate(ctx))
	require.NoError(t, sqlstore.Mock().ExpectationsWereMet())
}

func TestReplicaStartupDoesNotLockWithoutPendingMigrations(t *testing.T) {
	for _, fail := range []bool{false, true} {
		ctx := context.Background()
		settings := instrumentationtest.New().ToProviderSettings()
		store := sqlstoretest.New(sqlstore.Config{Provider: "postgres"}, sqlmock.QueryMatcherRegexp)
		migrations := sqlmigration.MustNew(ctx, settings, sqlmigration.Config{}, factory.MustNewNamedMap(sqlmigrationtest.NoopMigrationFactory()))
		m := New(ctx, settings, store, migrations, Config{Lock: Lock{Timeout: time.Second, Interval: time.Millisecond}})
		db := store.Mock()
		db.ExpectExec("CREATE TABLE IF NOT EXISTS migration (.+)").WillReturnResult(driver.ResultNoRows)
		db.ExpectExec("CREATE TABLE IF NOT EXISTS migration_lock (.+)").WillReturnResult(driver.ResultNoRows)
		read := db.ExpectQuery("(.+) FROM migration")
		if fail {
			unavailable := errors.New("schema read failed")
			read.WillReturnError(unavailable)
			require.ErrorIs(t, m.Migrate(ctx), unavailable)
		} else {
			read.WillReturnRows(db.NewRows([]string{"id", "name"}).AddRow(1, migrations.Sorted()[0].Name))
			require.NoError(t, m.Migrate(ctx))
		}
		require.NoError(t, db.ExpectationsWereMet())
	}
}

func TestUnlockAfterCancellation(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	settings := instrumentationtest.New().ToProviderSettings()
	store := sqlstoretest.New(sqlstore.Config{Provider: "postgres"}, sqlmock.QueryMatcherRegexp)
	migrations := sqlmigration.MustNew(ctx, settings, sqlmigration.Config{}, factory.MustNewNamedMap(sqlmigrationtest.NoopMigrationFactory()))
	m := New(ctx, settings, store, migrations, Config{}).(*migrator)
	cancel()
	release := errors.New("release failed")
	store.Mock().ExpectExec("DELETE FROM migration_lock WHERE table_name = .migration. AND id = 1").WillReturnError(release)
	result := ctx.Err()
	m.release(ctx, 1, &result)
	require.ErrorIs(t, result, context.Canceled)
	require.ErrorIs(t, result, release)
	require.NoError(t, store.Mock().ExpectationsWereMet())
}

// Query errors cannot be identified by Bun's "already locked" wrapper.
// A real error must survive without another attempt or a DELETE.
func TestMigrationLockAcquisitionError(t *testing.T) {
	db := sqlstoretest.New(sqlstore.Config{Provider: "postgres"}, sqlmock.QueryMatcherRegexp)
	mock := db.Mock()
	fault := errors.New("write refused")
	mock.ExpectQuery("INSERT INTO migration_lock").WillReturnError(fault)
	mock.ExpectClose()
	m := New(t.Context(), factorytest.NewSettings(), db, migrate.NewMigrations(), Config{Lock: Lock{Timeout: time.Second, Interval: time.Millisecond}})
	require.ErrorIs(t, m.Rollback(t.Context()), fault)
	require.NoError(t, db.SQLDB().Close())
	require.NoError(t, mock.ExpectationsWereMet())
}

type lockHook struct {
	cancel  context.CancelFunc
	bounded bool
}

func (h *lockHook) BeforeQuery(ctx context.Context, event *bun.QueryEvent) context.Context {
	switch event.Operation() {
	case "INSERT":
		// Cancel the caller as an INSERT is being sent. It can still
		// succeed, so allow its owner ID to come back before returning.
		h.cancel()
	case "DELETE":
		deadline, ok := ctx.Deadline()
		h.bounded = ok && ctx.Err() == nil && time.Until(deadline) <= lockReleaseTimeout
	}
	return ctx
}
func (*lockHook) AfterQuery(context.Context, *bun.QueryEvent) {}

func TestMigrationLockReleaseOnCancellationDuringInsert(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	db := sqlstoretest.New(sqlstore.Config{Provider: "postgres"}, sqlmock.QueryMatcherRegexp)
	hook := &lockHook{cancel: cancel}
	db.BunDB().AddQueryHook(hook)
	mock := db.Mock()
	fault := errors.New("cleanup refused")
	mock.ExpectQuery("INSERT INTO migration_lock").WillReturnRows(mock.NewRows([]string{"id"}).AddRow(42))
	mock.ExpectExec("DELETE FROM migration_lock WHERE table_name = 'migration' AND id = 42").WillReturnError(fault)
	mock.ExpectClose()
	m := New(ctx, factorytest.NewSettings(), db, migrate.NewMigrations(), Config{Lock: Lock{Timeout: time.Second, Interval: time.Millisecond}})
	err := m.Rollback(ctx)
	require.ErrorIs(t, err, context.Canceled)
	require.ErrorIs(t, err, fault)
	require.True(t, hook.bounded)
	require.NoError(t, db.SQLDB().Close())
	require.NoError(t, mock.ExpectationsWereMet())
}
