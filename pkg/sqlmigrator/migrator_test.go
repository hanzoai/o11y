package sqlmigrator

import (
	"context"
	"database/sql/driver"
	"errors"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/stretchr/testify/require"
	"hanzo.ai/o11y/pkg/factory"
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

	sqlstore.Mock().ExpectExec("DELETE FROM migration_lock").WillReturnResult(sqlmock.NewResult(0, 1))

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
	store.Mock().ExpectExec("DELETE FROM migration_lock").WillReturnError(release)
	result := ctx.Err()
	m.unlock(ctx, &result)
	require.ErrorIs(t, result, context.Canceled)
	require.ErrorIs(t, result, release)
	require.NoError(t, store.Mock().ExpectationsWereMet())
}
