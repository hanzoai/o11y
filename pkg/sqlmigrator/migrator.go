package sqlmigrator

import (
	"context"
	"database/sql"
	"fmt"
	"log/slog"
	"time"

	"github.com/uptrace/bun"
	"github.com/uptrace/bun/migrate"

	"hanzo.ai/o11y/pkg/errors"
	"hanzo.ai/o11y/pkg/factory"
	"hanzo.ai/o11y/pkg/sqlstore"
)

const (
	migrationTableName     string = "migration"
	migrationLockTableName string = "migration_lock"
)

type migrator struct {
	settings factory.ScopedProviderSettings
	config   Config
	migrator *migrate.Migrator
	db       *bun.DB
	dialect  string
}

func New(ctx context.Context, providerSettings factory.ProviderSettings, sqlstore sqlstore.SQLStore, migrations *migrate.Migrations, config Config) SQLMigrator {
	return &migrator{
		db: sqlstore.BunDB(),
		migrator: migrate.NewMigrator(
			sqlstore.BunDB(),
			migrations,
			migrate.WithTableName(migrationTableName),
			migrate.WithLocksTableName(migrationLockTableName),
			// This is to ensure that the migration is marked as applied only on success. If the migration fails, no entry is made in the migration table
			// and the migration will be retried.
			migrate.WithMarkAppliedOnSuccess(true),
		),
		settings: factory.NewScopedProviderSettings(providerSettings, "hanzo.ai/o11y/pkg/sqlmigrator"),
		config:   config,
		dialect:  sqlstore.BunDB().Dialect().Name().String(),
	}
}

func (migrator *migrator) Migrate(ctx context.Context) (err error) {
	migrator.settings.Logger().InfoContext(ctx, "starting sqlstore migrations", slog.String("dialect", migrator.dialect))
	if err := migrator.migrator.Init(ctx); err != nil {
		return err
	}

	// Replicas with a current schema have no migration work. Only a
	// confirmed pending migration needs the writer lock. Bun rechecks
	// applied migrations under that lock before running any changes.
	if err := migrator.Check(ctx); err == nil || !errors.Asc(err, ErrCodePendingSQLMigrations) {
		return err
	}

	id, err := migrator.acquire(ctx)
	if err != nil {
		return err
	}

	defer migrator.release(ctx, id, &err)
	if err := ctx.Err(); err != nil {
		return err
	}

	group, err := migrator.migrator.Migrate(ctx)
	if err != nil {
		return err
	}

	if group.IsZero() {
		migrator.settings.Logger().InfoContext(ctx, "no new migrations to run (database is up to date)", slog.String("dialect", migrator.dialect))
		return nil
	}

	migrator.settings.Logger().InfoContext(ctx, "migrated to", slog.String("group", group.String()), slog.String("dialect", migrator.dialect))
	return nil
}

func (migrator *migrator) Check(ctx context.Context) error {
	migrator.settings.Logger().InfoContext(ctx, "checking sqlstore migrations", slog.String("dialect", migrator.dialect))

	migrations, err := migrator.migrator.MigrationsWithStatus(ctx)
	if err != nil {
		return err
	}

	unapplied := migrations.Unapplied()
	if len(unapplied) == 0 {
		migrator.settings.Logger().InfoContext(ctx, "no pending migrations (database is up to date)", slog.String("dialect", migrator.dialect))
		return nil
	}

	names := make([]string, 0, len(unapplied))
	for _, migration := range unapplied {
		names = append(names, migration.Name)
	}

	return errors.Newf(errors.TypeNotFound, ErrCodePendingSQLMigrations, "%d pending migration(s): %v", len(unapplied), names)
}

func (migrator *migrator) Rollback(ctx context.Context) (err error) {
	id, err := migrator.acquire(ctx)
	if err != nil {
		return err
	}
	defer migrator.release(ctx, id, &err)
	if err := ctx.Err(); err != nil {
		return err
	}

	group, err := migrator.migrator.Rollback(ctx)
	if err != nil {
		return err
	}

	if group.IsZero() {
		migrator.settings.Logger().InfoContext(ctx, "no groups to roll back", slog.String("dialect", migrator.dialect))
		return nil
	}

	migrator.settings.Logger().InfoContext(ctx, "rolled back", slog.String("group", group.String()), slog.String("dialect", migrator.dialect))
	return nil
}

// Keep the exact durable lock row Bun uses. Only a conflict on table_name
// means an existing owner. Bun's Lock wraps every INSERT error as "already
// locked", and Unlock by table_name alone can delete a replacement owner's
// row. PostgreSQL and SQLite both support this targeted conflict clause.
func (m *migrator) acquire(ctx context.Context) (int64, error) {
	cfg := m.config.Lock
	if cfg.Interval <= 0 || cfg.Timeout <= 0 {
		return 0, errors.New(errors.TypeInvalidInput, ErrCodeInvalidSQLMigratorConfig, "migration lock timeout and interval must be positive")
	}
	wait, cancel := context.WithTimeout(ctx, cfg.Timeout)
	defer cancel()
	for wait.Err() == nil {
		// Let an in-flight statement report ownership even if the caller
		// cancels. Never retry an ambiguous transport failure. The caller
		// installs cleanup before observing cancellation again.
		// Timeout bounds contention polling. Never squeeze a final INSERT
		// into its last microseconds: losing its reply can strand the row.
		attempt, stop := context.WithTimeout(context.WithoutCancel(ctx), min(cfg.Timeout, lockAttemptTimeout))
		var id int64
		err := m.db.QueryRowContext(attempt,
			"INSERT INTO "+migrationLockTableName+" (table_name) VALUES (?) ON CONFLICT (table_name) DO NOTHING RETURNING id",
			migrationTableName).Scan(&id)
		stop()
		if err == nil {
			m.settings.Logger().InfoContext(ctx, "acquired migration lock", slog.String("dialect", m.dialect))
			return id, nil
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return 0, fmt.Errorf("acquire migration lock: %w", err)
		}
		select {
		case <-wait.Done():
		case <-time.After(cfg.Interval):
		}
	}
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	return 0, errors.New(errors.TypeTimeout, errors.CodeTimeout, "timed out waiting for lock")
}

const (
	lockAttemptTimeout = 5 * time.Second
	lockReleaseTimeout = 10 * time.Second
)

// The database pool belongs to the host. A cancelled startup context must
// not cancel cleanup, but shutdown cannot wait forever for a busy pool.
func (m *migrator) release(ctx context.Context, id int64, result *error) {
	cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), lockReleaseTimeout)
	defer cancel()
	res, err := m.db.ExecContext(cleanup,
		"DELETE FROM "+migrationLockTableName+" WHERE table_name = ? AND id = ?", migrationTableName, id)
	if err == nil {
		var n int64
		n, err = res.RowsAffected()
		if err == nil && n != 1 {
			err = fmt.Errorf("owner row missing or replaced")
		}
	}
	if err != nil {
		failure := fmt.Errorf("release migration lock: %w", err)
		m.settings.Logger().ErrorContext(cleanup, "cannot release migration lock", errors.Attr(failure), slog.String("dialect", m.dialect))
		*result = errors.Join(*result, failure)
	}
}
