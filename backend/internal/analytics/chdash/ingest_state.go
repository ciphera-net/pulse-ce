package chdash

import (
	"context"
	"database/sql"
	"fmt"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2"
)

// Phase 4 step 3 (an internal note §4A.3, §4A.9): the freshness
// signal of the direct ClickHouse writer, and the count the hourly drift check compares with
// Postgres' accepted counter.

// PreCutWatermark reads a watermark in pulse-cdc's WAL-LSN domain: the (lsn, commit time) a pre-cut
// fixture stamped. 🔴 TEST FIXTURES ONLY (Config.PreCutWatermark). Since the ingest cut (Phase 4 step
// 7) the ingest writer's watermark is the only freshness signal production has: pulse-cdc is retired
// (§4A.15) and nothing writes its watermark any more. A suite that loads Postgres-shaped rows straight
// into pulse.events, with WAL-LSN versions and markers ("the pre-cut way", internal/cdc), passes its own
// reader (internal/cdc/precut.Watermark) so its reads keep the domain those rows are in. An error that
// wraps sql.ErrNoRows means nothing is stamped yet: a wait reads it as the zero time (stale).
type PreCutWatermark func(ctx context.Context, db *sql.DB) (lsn uint64, commitTime time.Time, err error)

// IngestWatermarkTarget is the ingest_state target readers wait on after the cut: the table they
// read. The shadow lane writes its rows under 'events_shadow', which therefore never gates a read.
const IngestWatermarkTarget = "events"

// IngestStateFreshness is how recent a pod's ingest_state row must be to count. Each running lane
// rewrites its row every second; a pod that died stops holding the watermark back after this long
// (its unacknowledged rows are in ingest_spool, counted through every other pod's row, or lost).
const IngestStateFreshness = 30 * time.Second

// ingestWatermarkQuery reads each pod's newest row (argMax on updated_at, correct over unmerged
// parts, so no FINAL) and takes the minimum acked_through over the pods that are live (not retired
// by a graceful stop) and fresh on ClickHouse's own clock. With no such pod the count is 0 and the
// watermark is the zero time: stale against any snapshot.
const ingestWatermarkQuery = `SELECT countIf(live = 1 AND fresh), minIf(acked_through, live = 1 AND fresh)
  FROM (SELECT argMax(acked_through, updated_at) AS acked_through,
               argMax(live, updated_at)          AS live,
               max(updated_at) >= now64(9, 'UTC') - toIntervalMillisecond({fresh_ms:UInt32}) AS fresh
          FROM pulse.ingest_state
         WHERE target = {target:String}
         GROUP BY pod)`

// IngestWatermark is the ingest writer's freshness signal for the table readers read
// (IngestWatermarkTarget): every wait's, unless a test fixture passed Config.PreCutWatermark. The zero
// time when there is nothing to go by (no live, fresh pod), which is stale against any snapshot.
func (c *Client) IngestWatermark(ctx context.Context) (time.Time, error) {
	return c.IngestWatermarkFor(ctx, IngestWatermarkTarget)
}

// IngestWatermarkFor reads target's watermark: every batch the writer formed before it is in
// ClickHouse (acknowledged), on every live pod.
func (c *Client) IngestWatermarkFor(ctx context.Context, target string) (time.Time, error) {
	// The same max_execution_time handling as every dashboard statement (GetDashboardCH): clamp what
	// the driver derives from the deadline (the profile's MAX 60 refuses a larger auto-injected value
	// before the inline clause is read), and carry the real budget in the statement.
	driverCtx, cancel := clampedExecutionCtx(ctx)
	defer cancel()
	query := ingestWatermarkQuery
	if secs := chMaxExecutionTimeSeconds(ctx); secs > 0 {
		query = appendMaxExecutionTime(query, secs)
	}
	var live uint64
	var acked time.Time
	if err := c.db.QueryRowContext(driverCtx, query,
		clickhouse.Named("target", target),
		clickhouse.Named("fresh_ms", uint32(IngestStateFreshness.Milliseconds())),
	).Scan(&live, &acked); err != nil {
		return time.Time{}, fmt.Errorf("chdash: read ingest watermark: %w", err)
	}
	if live == 0 {
		return time.Time{}, nil
	}
	return acked.UTC(), nil
}

// driftTables are the tables CountRowsPerSite may count: the shadow, and pulse.events after the cut.
var driftTables = map[string]bool{"events_shadow": true, "events": true}

// CountRowsPerSite counts table's rows FINAL per site with timestamp in [from, to): every row the
// table holds, convicted (cerberus_verdict_id set) and excluded (page rules) included — the drift
// check compares it with the events Postgres accepted, which are counted before either is decided.
// A deleted row (a tombstone's newest version) is not counted: FINAL drops it.
func (c *Client) CountRowsPerSite(ctx context.Context, table string, from, to time.Time) (map[string]uint64, error) {
	if !driftTables[table] {
		return nil, fmt.Errorf("chdash: CountRowsPerSite: table %q not allowed", table)
	}
	driverCtx, cancel := clampedExecutionCtx(ctx)
	defer cancel()
	settingsCtx := withQuerySettings(driverCtx, c.maxQueryMemoryBytes, c.maxQueryThreads)
	query := `SELECT toString(site_id), count() FROM pulse.` + table + ` FINAL
 WHERE timestamp >= {from:DateTime64(6)} AND timestamp < {to:DateTime64(6)}
 GROUP BY site_id
SETTINGS do_not_merge_across_partitions_select_final = 1`
	if secs := chMaxExecutionTimeSeconds(ctx); secs > 0 {
		query = appendMaxExecutionTime(query, secs)
	}
	rows, err := c.db.QueryContext(settingsCtx, query,
		clickhouse.Named("from", from.UTC()), clickhouse.Named("to", to.UTC()))
	if err != nil {
		return nil, fmt.Errorf("chdash: count rows per site in %s: %w", table, err)
	}
	defer rows.Close()
	out := map[string]uint64{}
	for rows.Next() {
		var site string
		var n uint64
		if err := rows.Scan(&site, &n); err != nil {
			return nil, fmt.Errorf("chdash: scan row count: %w", err)
		}
		out[site] = n
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("chdash: row counts: %w", err)
	}
	return out, nil
}
