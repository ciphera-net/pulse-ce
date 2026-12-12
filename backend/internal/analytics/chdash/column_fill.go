package chdash

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2"

	"github.com/ciphera/pulse-backend/internal/analytics/chevents"
)

// Phase 4 step 8 (an internal note §4A.15): the column-fill
// canary's sample of the system of record. Under the ingest cut Postgres `events` takes no writes, so
// the canary (internal/dataquality) reads pulse.events here, as the read-only dashboard identity
// (SELECT ON pulse.*: no grant beyond what every dashboard read already holds).

// EventColumnFill is one sample: the rows of pulse.events in the window (FINAL, not deleted) and, for
// every requested column the table has, how many of them carry a value (count(col), i.e. not NULL —
// what Postgres' COUNT(col) counts). A requested column the table does not have is listed in Missing
// rather than counted: the canary reports it instead of watching nothing.
type EventColumnFill struct {
	Rows    uint64
	Filled  map[string]uint64
	Missing []string
}

// EventColumnFill samples pulse.events FINAL with `_deleted = 0` and timestamp in (since, until]. Two
// statements: the table's columns (`SELECT * … LIMIT 0`, which needs only the SELECT the count needs
// and reads no row), then one count over the window for every column it has. The count takes its rows
// from chevents.Source in the process's engagement read mode, like every reader of the measures: after
// the cut a new row's duration lives in pulse.event_engagement only (Join, which the cut forces), so the
// row's own column would report it as never written.
func (c *Client) EventColumnFill(ctx context.Context, columns []string, since, until time.Time) (EventColumnFill, error) {
	out := EventColumnFill{Filled: make(map[string]uint64, len(columns))}
	driverCtx, cancel := clampedExecutionCtx(ctx)
	defer cancel()
	settingsCtx := withQuerySettings(driverCtx, c.maxQueryMemoryBytes, c.maxQueryThreads)

	have, err := c.eventsColumns(settingsCtx)
	if err != nil {
		return out, err
	}
	var present []string
	for _, name := range columns {
		if have[name] {
			present = append(present, name)
		} else {
			out.Missing = append(out.Missing, name)
		}
	}

	query := eventColumnFillSQL(chevents.Current(), present)
	if secs := chMaxExecutionTimeSeconds(ctx); secs > 0 {
		query = appendMaxExecutionTime(query, secs)
	}
	counts := make([]uint64, len(present))
	dest := make([]any, 0, len(present)+1)
	dest = append(dest, &out.Rows)
	for i := range counts {
		dest = append(dest, &counts[i])
	}
	if err := c.db.QueryRowContext(settingsCtx, query,
		clickhouse.Named("since", since.UTC()), clickhouse.Named("until", until.UTC())).Scan(dest...); err != nil {
		return out, fmt.Errorf("chdash: column fill of pulse.events: %w", err)
	}
	for i, name := range present {
		out.Filled[name] = counts[i]
	}
	return out, nil
}

// eventColumnFillSQL counts the window's rows and each present column's values, the rows taken from
// chevents.Source(m), scoped to the window on both sides of its join.
func eventColumnFillSQL(m chevents.Mode, present []string) string {
	var sb strings.Builder
	sb.WriteString("SELECT count()")
	for _, name := range present {
		// * Only a name the table itself returned reaches the statement.
		sb.WriteString(", count(`" + name + "`)")
	}
	sb.WriteString("\n  FROM " + chevents.Source(m, "", chevents.Scope{
		Time: chevents.Between("{since:DateTime64(6)}", "{until:DateTime64(6)}")}))
	sb.WriteString(`
 WHERE _deleted = 0 AND timestamp > {since:DateTime64(6)} AND timestamp <= {until:DateTime64(6)}
SETTINGS do_not_merge_across_partitions_select_final = 1`)
	return sb.String()
}

// eventsColumns is pulse.events' column set, read from the result header of a query that returns no
// row: system.columns is out of the dashboard identity's reach (its grants name pulse.* only).
func (c *Client) eventsColumns(ctx context.Context) (map[string]bool, error) {
	rows, err := c.db.QueryContext(ctx, "SELECT * FROM pulse.events LIMIT 0")
	if err != nil {
		return nil, fmt.Errorf("chdash: columns of pulse.events: %w", err)
	}
	defer rows.Close()
	names, err := rows.Columns()
	if err != nil {
		return nil, fmt.Errorf("chdash: columns of pulse.events: %w", err)
	}
	have := make(map[string]bool, len(names))
	for _, n := range names {
		have[n] = true
	}
	return have, nil
}
