package chdash

import (
	"context"
	"fmt"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2"

	"github.com/ciphera/pulse-backend/internal/database"
)

// visiblePageviewsSQL is database.CountVisiblePageviews' ClickHouse twin (cut gate 9c): a site's
// visible pageviews in [start, end) — not excluded, not convicted, not in a held session, a pageview —
// for the page_daily drift check's live side after the ingest cut. FINAL and `_deleted = 0` for the
// newest version of each row; the held-session anti-join is the one every visible ClickHouse read
// carries.
func visiblePageviewsSQL() string {
	return `SELECT count() FROM pulse.events FINAL
 WHERE site_id = {site_id:UUID} AND _deleted = 0
   AND excluded = false` + database.MarkedRowsExcludedCH("") + database.HeldSessionsExcludedCH("", database.HoldsScopeSite) + `
   AND event_name = 'pageview' AND timestamp >= {start:DateTime64(6)} AND timestamp < {end:DateTime64(6)}
SETTINGS do_not_merge_across_partitions_select_final = 1`
}

// VisiblePageviewsCH counts siteID's visible pageviews in [start, end), after waiting up to
// watermarkBudget for the freshness watermark to reach the read's snapshot: a day still being written is counted
// whole, a stuck stream is an error, never an undercount reported as drift.
func (c *Client) VisiblePageviewsCH(ctx context.Context, siteID string, start, end time.Time, watermarkBudget time.Duration) (n int, err error) {
	defer func() { c.recordQueryAvailability(err) }()
	if err = c.WaitForWatermark(ctx, database.ReadSnapshotAt(ctx), watermarkBudget); err != nil {
		return 0, err
	}
	driverCtx, cancel := clampedExecutionCtx(ctx)
	defer cancel()
	settingsCtx := withQuerySettings(driverCtx, c.maxQueryMemoryBytes, c.maxQueryThreads)
	query := visiblePageviewsSQL()
	if secs := chMaxExecutionTimeSeconds(ctx); secs > 0 {
		query = appendMaxExecutionTime(query, secs)
	}
	var count uint64
	if serr := c.db.QueryRowContext(settingsCtx, query,
		clickhouse.Named("site_id", siteID),
		clickhouse.Named("start", start.UTC()),
		clickhouse.Named("end", end.UTC())).Scan(&count); serr != nil {
		err = fmt.Errorf("chdash: visible pageviews: %w", serr)
		return 0, err
	}
	return int(count), nil
}

// VisiblePageviewsCHArm adapts VisiblePageviewsCH to database.VisiblePageviewsCHArm, each call
// bounded by timeout.
func (c *Client) VisiblePageviewsCHArm(timeout, watermarkBudget time.Duration) database.VisiblePageviewsCHArm {
	return func(ctx context.Context, siteID string, start, end time.Time) (int, error) {
		cctx, cancel := context.WithTimeout(ctx, timeout)
		defer cancel()
		return c.VisiblePageviewsCH(cctx, siteID, start, end, watermarkBudget)
	}
}
