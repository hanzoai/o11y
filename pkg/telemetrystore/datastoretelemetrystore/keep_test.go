package datastoretelemetrystore_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"regexp"
	"strings"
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

// No schema, migration or statement in the tree gives telemetry an expiry.
func TestNothingSetsAnExpiry(t *testing.T) {
	set := regexp.MustCompile(`(?m)^\s*TTL .*(INTERVAL|toInterval)|MODIFY TTL`)
	seen := 0
	for _, dir := range []string{"../../../pkg", "../../../deploy/datastore"} {
		require.NoError(t, filepath.WalkDir(dir, func(path string, d os.DirEntry, err error) error {
			ext := filepath.Ext(path)
			if err != nil || d.IsDir() || (ext != ".go" && ext != ".sql") || strings.HasSuffix(path, "_test.go") {
				return err
			}
			text, err := os.ReadFile(path)
			if err == nil {
				seen++
				assert.False(t, set.Match(text), "%s sets an expiry", path)
			}
			return err
		}))
	}
	assert.Greater(t, seen, 100)
}
