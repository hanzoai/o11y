package datastoretelemetrystore

import (
	"context"
	"fmt"
	"time"

	datastore "github.com/hanzo-ds/go"
	"hanzo.ai/backoff"
	"hanzo.ai/o11y/pkg/errors"
)

// expiring names every table of the warehouse that deletes its own rows. The
// server's logs about itself (system) are not the warehouse.
const expiring = "SELECT database, name FROM system.tables WHERE database NOT IN ('system', 'information_schema', 'INFORMATION_SCHEMA') AND endsWith(engine, 'MergeTree') AND position(engine_full, ' TTL ') > 0 ORDER BY database, name"

// Keep removes the expiry from every table that has one and returns how many it
// changed. This store is the warehouse of every org: no table deletes a row
// because of its age. The tables are replicated, so one replica's ALTER is all of
// theirs. A table that refuses does not stop the rest.
func Keep(ctx context.Context, conn datastore.Conn) (int, error) {
	rows, err := conn.Query(ctx, expiring)
	if err != nil {
		return 0, err
	}
	defer rows.Close()

	var tables []string
	for rows.Next() {
		var database, name string
		if err := rows.Scan(&database, &name); err != nil {
			return 0, err
		}
		tables = append(tables, fmt.Sprintf("`%s`.`%s`", database, name))
	}
	if err := rows.Err(); err != nil {
		return 0, err
	}

	var refused []error
	for _, table := range tables {
		if err := conn.Exec(ctx, "ALTER TABLE "+table+" REMOVE TTL"); err != nil {
			refused = append(refused, fmt.Errorf("%s still expires: %w", table, err))
		}
	}
	return len(tables) - len(refused), errors.Join(refused...)
}

// keep runs Keep until it succeeds: a datastore that is down when the process
// starts still loses its expiry when it answers.
func (p *provider) keep(ctx context.Context) {
	wait := backoff.Policy{Initial: time.Second, Max: 5 * time.Minute}
	for attempt := 0; ; attempt++ {
		n, err := Keep(ctx, p.datastoreConn)
		if err == nil {
			if n > 0 {
				p.settings.Logger().InfoContext(ctx, "telemetry no longer expires", "tables", n)
			}
			return
		}
		p.settings.Logger().WarnContext(ctx, "telemetry may still expire", errors.Attr(err), "attempt", attempt)
		if err := wait.Sleep(ctx, attempt); err != nil {
			return
		}
	}
}
