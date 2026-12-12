package database

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"sync"
	"time"
)

// ─── page_daily: one site-local day's per-path counts, from either engine (PULSE-333) ──────────
//
// ComputePageDailyDay is the page_daily writer's only read of raw events (internal/aggregator's
// aggregatePageDaily). It returns the day's visible pageviews per path and the day's distinct
// sessions per path; the writer then upserts exactly those rows and prunes every other path.
//
// 🔴 ON POSTGRES THIS READ RE-AGGREGATES A WHOLE DAY OF EVENTS, ABOUT ONCE A MINUTE, FOR TODAY AND
// THE TWO DAYS BEFORE. Measured 06-10-2026 on the largest site's closed day: 18.3 s, 1.2 GB read
// from disk (424,762 pageviews → 51,513 paths); the same aggregate on ClickHouse took 0.19 s with
// the same result. At that site's day close the Postgres reads (with the prune's second pass)
// held the primary's disk for ~15 minutes and the CDC slot feeding ClickHouse fell 3.5-5.8 s
// behind, sending dashboard reads back to Postgres (pulse-backend#1032, #1058).

// CHPageDailySurface is the CH_READ_<SURFACE> name the page_daily writer registers — CH_READ_PAGE_DAILY.
const CHPageDailySurface = "page_daily"

// PageDailyRow is one path's counts for one site-local day: visible pageviews, and the day's
// distinct sessions on that path (within one site-local day a session IS the visitor).
type PageDailyRow struct {
	Path      string
	Pageviews int64
	Visitors  int64
}

// PageDailyCHArm reads one day's rows on ClickHouse, complete as of snapshotAt EXACTLY (no
// freshness tolerance): the writer's conviction self-heal trusts that every commit before its
// readStart is in the rows. Installed at boot (SetPageDailyCHArm).
type PageDailyCHArm func(ctx context.Context, siteID string, dayStart, dayEnd, snapshotAt time.Time) ([]PageDailyRow, error)

var (
	pageDailyCHArmMu sync.RWMutex
	pageDailyCHArm   PageDailyCHArm
)

// SetPageDailyCHArm installs the ClickHouse arm (cmd/server at boot). nil uninstalls.
func SetPageDailyCHArm(a PageDailyCHArm) {
	pageDailyCHArmMu.Lock()
	pageDailyCHArm = a
	pageDailyCHArmMu.Unlock()
}

// PageDailyCHArmInstalled reports whether SetPageDailyCHArm installed an arm — for a process's own
// wiring checks (cmd/recompute-daily-stats' test pins that its ClickHouse wiring installs one).
func PageDailyCHArmInstalled() bool { return currentPageDailyCHArm() != nil }

func currentPageDailyCHArm() PageDailyCHArm {
	pageDailyCHArmMu.RLock()
	defer pageDailyCHArmMu.RUnlock()
	return pageDailyCHArm
}

var errPageDailyCHUnconfigured = errors.New("page_daily: no ClickHouse arm installed")

// PageDailyRowsSQL is the Postgres row source: every pageview the product counts
// (`excluded = false AND cerberus_verdict_id IS NULL AND event_name = 'pageview'`), per path, with
// COUNT(DISTINCT session_id) as the day's people. SUM(pageviews) equals the day's pageview count,
// which PreviewRange (internal/aggregator/recompute.go) and the scheduled drift check verify.
func PageDailyRowsSQL() string {
	return `
		SELECT path, COUNT(*), COUNT(DISTINCT session_id)
		  FROM events
		 WHERE site_id = $1 AND excluded = false AND cerberus_verdict_id IS NULL` + HeldSessionsExcludedPG("events.") + `
		   AND event_name = 'pageview'
		   AND timestamp >= $2 AND timestamp < $3
		 GROUP BY path`
}

// PageDailyDayCHSQL is PageDailyRowsSQL on the CDC mirror: FINAL with `_deleted = 0` (each event
// its newest version, tombstones dropped), the same visibility, event and day filters (a NULL
// `excluded` drops as in Postgres), count() and uniqExact(session_id) per path.
func PageDailyDayCHSQL() string {
	return `
	SELECT path, toInt64(count()), toInt64(uniqExact(session_id))
	FROM pulse.events FINAL
	WHERE site_id = {site_id:UUID} AND _deleted = 0
		AND excluded = false` + MarkedRowsExcludedCH("") + HeldSessionsExcludedCH("", HoldsScopeSite) + `
		AND event_name = 'pageview'
		AND timestamp >= {day_start:DateTime64(6)} AND timestamp < {day_end:DateTime64(6)}
	GROUP BY path
	SETTINGS do_not_merge_across_partitions_select_final = 1`
}

// ComputePageDailyDay returns the site-local day [dayStart, dayEnd)'s rows. readStart is the
// writer's read start (database clock): the ClickHouse arm waits until the CDC watermark reaches it
// exactly, so a conviction committed before readStart is reflected and one after it is healed by
// the next pass (legacyAggregatorDuePolicy). With ctx tagged CHPageDailySurface and the surface on,
// the rows come from ClickHouse; any ClickHouse error, stale watermark or timeout reads Postgres.
//
// pgPrepare runs inside the Postgres leaf's read-only transaction before the SELECT, so the caller's
// memory bounds (SET LOCAL) apply to it as they did when the SELECT ran inside the write.
func (c *Client) ComputePageDailyDay(ctx context.Context, siteID string, dayStart, dayEnd, readStart time.Time, pgPrepare func(context.Context, *sql.Tx) error) ([]PageDailyRow, error) {
	return routeRead(ctx,
		func(ctx context.Context) ([]PageDailyRow, error) {
			tx, err := c.GetDB().BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
			if err != nil {
				return nil, fmt.Errorf("page_daily rows: begin: %w", err)
			}
			defer func() { _ = tx.Rollback() }()
			if pgPrepare != nil {
				if err := pgPrepare(ctx, tx); err != nil {
					return nil, fmt.Errorf("page_daily rows: %w", err)
				}
			}
			rows, err := tx.QueryContext(ctx, PageDailyRowsSQL(), siteID, dayStart, dayEnd)
			if err != nil {
				return nil, fmt.Errorf("page_daily rows: %w", err)
			}
			defer rows.Close()
			var out []PageDailyRow
			for rows.Next() {
				var r PageDailyRow
				if err := rows.Scan(&r.Path, &r.Pageviews, &r.Visitors); err != nil {
					return nil, fmt.Errorf("page_daily rows: scan: %w", err)
				}
				out = append(out, r)
			}
			if err := rows.Err(); err != nil {
				return nil, fmt.Errorf("page_daily rows: %w", err)
			}
			return out, tx.Commit()
		},
		func(ctx context.Context) ([]PageDailyRow, error) {
			arm := currentPageDailyCHArm()
			if arm == nil {
				return nil, errPageDailyCHUnconfigured
			}
			return arm(ctx, siteID, dayStart, dayEnd, readStart)
		})
}
