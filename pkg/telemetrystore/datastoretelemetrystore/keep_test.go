package datastoretelemetrystore_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"regexp"
	"testing"

	"github.com/DATA-DOG/go-sqlmock"
	dsmock "github.com/hanzo-ds/mock"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"hanzo.ai/o11y/pkg/telemetryplane"
	"hanzo.ai/o11y/pkg/telemetrystore"
	"hanzo.ai/o11y/pkg/telemetrystore/datastoretelemetrystore"
	"hanzo.ai/o11y/pkg/telemetrystore/telemetrystoretest"
)

var columns = []dsmock.ColumnType{{Name: "database", Type: "String"}, {Name: "name", Type: "String"}}

func TestKeepRemovesTheExpiryOfEveryTableThatHasOne(t *testing.T) {
	store := telemetrystoretest.New(telemetrystore.Config{}, sqlmock.QueryMatcherRegexp)
	mock := store.Mock()
	mock.ExpectQuery("FROM system.tables").
		WillReturnRows(dsmock.NewRows(columns, [][]any{{"event", "log"}, {telemetryplane.AuditDBName, "entry"}}))
	mock.ExpectExec(regexp.QuoteMeta("ALTER TABLE `event`.`log` REMOVE TTL"))
	mock.ExpectExec(regexp.QuoteMeta("ALTER TABLE `" + telemetryplane.AuditDBName + "`.`entry` REMOVE TTL"))

	n, err := datastoretelemetrystore.Keep(context.Background(), store.Datastore())
	require.NoError(t, err)
	assert.Equal(t, 2, n)
	require.NoError(t, mock.ExpectationsWereMet())
}

func TestKeepReportsATableItCouldNotChangeAndGoesOn(t *testing.T) {
	store := telemetrystoretest.New(telemetrystore.Config{}, sqlmock.QueryMatcherRegexp)
	mock := store.Mock()
	mock.ExpectQuery("FROM system.tables").
		WillReturnRows(dsmock.NewRows(columns, [][]any{{"event", "log"}, {"hanzo", "cloud_usage"}}))
	mock.ExpectExec("`event`.`log` REMOVE TTL").WillReturnError(errors.New("not enough privileges"))
	mock.ExpectExec("`hanzo`.`cloud_usage` REMOVE TTL")

	n, err := datastoretelemetrystore.Keep(context.Background(), store.Datastore())
	require.ErrorContains(t, err, "`event`.`log` still expires")
	assert.Equal(t, 1, n)
	require.NoError(t, mock.ExpectationsWereMet())
}

// No table definition or statement in the tree gives telemetry an expiry.
func TestNothingSetsAnExpiry(t *testing.T) {
	set := regexp.MustCompile(`(?m)^\s*TTL .*INTERVAL|MODIFY TTL`)
	for _, dir := range []string{"../../telemetrylogs", "../../telemetrymetrics", "../../poaireceipt", "../../query-service/app"} {
		require.NoError(t, filepath.WalkDir(dir, func(path string, d os.DirEntry, err error) error {
			if err != nil || d.IsDir() || (filepath.Ext(path) != ".go" && filepath.Ext(path) != ".sql") {
				return err
			}
			text, err := os.ReadFile(path)
			if err == nil {
				assert.NotRegexp(t, set, string(text), path)
			}
			return err
		}))
	}
}
