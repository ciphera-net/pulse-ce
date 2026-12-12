package chdash

import (
	"context"
	"fmt"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2"

	"github.com/ciphera/pulse-backend/internal/database"
)

// RealtimeWindow is the "visitors right now" window: database.GetRealtimeVisitorsCount's
// `timestamp > NOW() - INTERVAL '5 minutes'`, shared so the two engines cannot drift.
const RealtimeWindow = 5 * time.Minute

// realtimeVisitorsSQL is database.GetRealtimeVisitorsCount's ClickHouse twin (PUL-17): distinct
// sessions with a counted pageview in the last RealtimeWindow. FINAL, because the window is the
// newest, least-merged slice of the ReplacingMergeTree — exactly where an engagement update or a
// Cerberus conviction has a newer row version not yet merged over the old one, and the OLD version
// (unconvicted, not excluded) would still match the predicate without it. The range is a primary-key
// slice of one site's last five minutes: measured on production 09-10-2026, busiest site, 6–7 ms,
// ~2,800 rows, ~330 KiB read.
func realtimeVisitorsSQL() string {
	return `SELECT uniqExact(session_id) FROM pulse.events FINAL
 WHERE site_id = {site_id:UUID} AND _deleted = 0
   AND excluded = false` + database.MarkedRowsExcludedCH("") + database.HeldSessionsExcludedCH("", database.HoldsScopeSite) + `
   AND event_name = 'pageview' AND timestamp > {since:DateTime64(6)}
SETTINGS do_not_merge_across_partitions_select_final = 1`
}

// RealtimeVisitorsCH counts the visitors on siteID right now (the RealtimeWindow before now),
// after waiting up to watermarkBudget for the CDC watermark to reach now — a lag inside the
// tolerance serves at once (WaitForWatermark), a stuck CDC stream is an error, never an
// undercount presented as current.
func (c *Client) RealtimeVisitorsCH(ctx context.Context, siteID string, now time.Time, watermarkBudget time.Duration) (n int, err error) {
	defer func() { c.recordQueryAvailability(err) }()

	if err = c.WaitForWatermark(ctx, now, watermarkBudget); err != nil {
		return 0, err
	}

	driverCtx, cancel := clampedExecutionCtx(ctx)
	defer cancel()
	settingsCtx := withQuerySettings(driverCtx, c.maxQueryMemoryBytes, c.maxQueryThreads)

	query := realtimeVisitorsSQL()
	if secs := chMaxExecutionTimeSeconds(ctx); secs > 0 {
		query = appendMaxExecutionTime(query, secs)
	}
	row := c.db.QueryRowContext(settingsCtx, query,
		clickhouse.Named("site_id", siteID),
		clickhouse.Named("since", now.Add(-RealtimeWindow).UTC()))
	var count uint64
	if scanErr := row.Scan(&count); scanErr != nil {
		err = fmt.Errorf("chdash: realtime visitors: %w", scanErr)
		return 0, err
	}
	return int(count), nil
}

// RealtimePage is one path's visitors in the RealtimeWindow: distinct sessions with a counted
// pageview on it.
type RealtimePage struct {
	Path     string
	Visitors int
}

// realtimePagesSQL is realtimeVisitorsSQL broken down by path (14-11-2026): the live pages list,
// the public API's top_paths and the MCP tool's top_pages, under the same visibility as the count
// and every dashboard read, so a session Cerberus convicts leaves the list the moment it leaves the
// view. Until then they read the Redis per-page sets, which keep a session Cerberus convicted after
// it was counted (an internal note). A session
// counts on every path it viewed in the window, as it did there. Ties sort by path, so the order
// is stable. The parameter is limit_n, never limit: event_properties.go records the native parser
// failing on a parameter named limit after LIMIT.
func realtimePagesSQL() string {
	return `SELECT path, uniqExact(session_id) AS visitors FROM pulse.events FINAL
 WHERE site_id = {site_id:UUID} AND _deleted = 0
   AND excluded = false` + database.MarkedRowsExcludedCH("") + database.HeldSessionsExcludedCH("", database.HoldsScopeSite) + `
   AND event_name = 'pageview' AND timestamp > {since:DateTime64(6)}
 GROUP BY path ORDER BY visitors DESC, path ASC
 LIMIT {limit_n:UInt64}
SETTINGS do_not_merge_across_partitions_select_final = 1`
}

// RealtimePagesCH lists the paths people are on right now (the RealtimeWindow before now), most
// visitors first and at most limit of them, after the same watermark wait as RealtimeVisitorsCH.
func (c *Client) RealtimePagesCH(ctx context.Context, siteID string, now time.Time, limit int, watermarkBudget time.Duration) (pages []RealtimePage, err error) {
	defer func() { c.recordQueryAvailability(err) }()

	if limit <= 0 {
		err = fmt.Errorf("chdash: realtime pages: limit must be positive, got %d", limit)
		return nil, err
	}
	if err = c.WaitForWatermark(ctx, now, watermarkBudget); err != nil {
		return nil, err
	}

	driverCtx, cancel := clampedExecutionCtx(ctx)
	defer cancel()
	settingsCtx := withQuerySettings(driverCtx, c.maxQueryMemoryBytes, c.maxQueryThreads)

	query := realtimePagesSQL()
	if secs := chMaxExecutionTimeSeconds(ctx); secs > 0 {
		query = appendMaxExecutionTime(query, secs)
	}
	rows, qerr := c.db.QueryContext(settingsCtx, query,
		clickhouse.Named("site_id", siteID),
		clickhouse.Named("since", now.Add(-RealtimeWindow).UTC()),
		clickhouse.Named("limit_n", uint64(limit)))
	if qerr != nil {
		err = fmt.Errorf("chdash: realtime pages: %w", qerr)
		return nil, err
	}
	defer rows.Close()

	pages = make([]RealtimePage, 0, limit)
	for rows.Next() {
		var p RealtimePage
		var visitors uint64
		if scanErr := rows.Scan(&p.Path, &visitors); scanErr != nil {
			err = fmt.Errorf("chdash: realtime pages: %w", scanErr)
			return nil, err
		}
		p.Visitors = int(visitors)
		pages = append(pages, p)
	}
	if rowsErr := rows.Err(); rowsErr != nil {
		err = fmt.Errorf("chdash: realtime pages: %w", rowsErr)
		return nil, err
	}
	return pages, nil
}
