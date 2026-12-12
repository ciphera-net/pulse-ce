package chdash

import (
	"context"
	"fmt"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2"

	"github.com/ciphera/pulse-backend/internal/database"
)

// GetOrgPageviewUsageCH is the billing_usage surface's ClickHouse arm (PULSE-236 Track H): an
// EXACT count() of pageview events across siteIDs — the org's current site roster, read by the
// caller from Postgres (ListAllSiteIDsByOrganizationID) — over the half-open window [start, end),
// identical in every predicate to GetOrgPageviewUsage's own Postgres query
// (OrgPageviewUsageClickHouseSQL's own doc comment has the clause-by-clause mapping).
//
// siteIDs empty (an org with no sites, or a Postgres read that found none) returns 0 with no
// query at all: ClickHouse's own `IN {site_ids:Array(UUID)}` on an empty array parameter is valid
// and correctly answers zero rows, but sending that round trip buys nothing over answering it
// here — the SAME "nothing to ask" short-circuit GetDashboardCH's own callers apply before
// calling in at all, just enforced on this side instead since this function has no caller-side
// eligibility gate of its own yet.
//
// 🔴 Deliberately runs with NO row-count guard (issue #981, measured 04-10-2026 — checkRowGuard's
// own dashboard-build row cap, DASHBOARD_CH_MAX_ROWS, used to be reused here via
// checkRowGuardMulti/estimateRowCountMulti, since deleted). That cap is sized for the
// DASHBOARD build's row-level materialisation (~1.4 KB per row in the resulting rows), which is
// not what this statement does: it is a single count() that ClickHouse streams at ~26 B per row
// read (measured: 38.6 MiB for 1,489,633 rows). Reusing the dashboard's cap here refused exactly
// the org that only ClickHouse could serve in time — the largest org's Postgres count runs to
// tens of seconds late in the month, while its ClickHouse count() measured 112 ms. This statement
// is instead bounded the same way every other ClickHouse query on this client already is: the
// per-query memory cap (withQuerySettings / max_memory_usage, c.maxQueryMemoryBytes) and the
// caller's own timeout/max_execution_time (chMaxExecutionTimeSeconds/appendMaxExecutionTime). Any
// error from either still falls back to Postgres through routeRead, exactly as before — nothing
// about the fallback contract changes, only the pre-flight refusal that was double-counting a
// cost this statement does not have.
//
// snapshotAt/watermarkBudget are threaded through to WaitForWatermark exactly as GetDashboardCH
// threads its own (its own doc comment: wait for the CDC watermark to reach snapshotAt, bounded by
// watermarkBudget, before trusting ClickHouse's copy of the data this would count) — the row-count
// guard is gone, but the watermark wait is not: a stale replica is still a stale replica
// regardless of how the row count is bounded. This is a single, stateless, connection-agnostic
// SELECT — no TEMPORARY TABLE sequence, no pinned connection — so it follows LateRowCount's
// simpler shape (c.db.QueryRowContext directly) rather than GetDashboardCH's c.db.Conn(ctx) dance,
// which exists solely for that statement's own multi-stage setup.
func (c *Client) GetOrgPageviewUsageCH(ctx context.Context, siteIDs []string, start, end, snapshotAt time.Time, watermarkBudget time.Duration) (n int64, err error) {
	if len(siteIDs) == 0 {
		return 0, nil
	}

	// recordQueryAvailability: the per-query half of the availability signal (GetDashboardCH's
	// own doc comment on the identical defer) — every early return below (the watermark wait, the
	// query itself, the scan) is covered with zero change to the control flow.
	defer func() { c.recordQueryAvailability(err) }()

	if err = c.WaitForWatermark(ctx, snapshotAt, watermarkBudget); err != nil {
		return 0, err
	}

	driverCtx, cancel := clampedExecutionCtx(ctx)
	defer cancel()
	settingsCtx := withQuerySettings(driverCtx, c.maxQueryMemoryBytes, c.maxQueryThreads)

	query := database.OrgPageviewUsageClickHouseSQL()
	if secs := chMaxExecutionTimeSeconds(ctx); secs > 0 {
		query = appendMaxExecutionTime(query, secs)
	}
	row := c.db.QueryRowContext(settingsCtx, query,
		clickhouse.Named("site_ids", siteIDs),
		clickhouse.Named("start", start.UTC()),
		clickhouse.Named("end", end.UTC()))
	if scanErr := row.Scan(&n); scanErr != nil {
		err = fmt.Errorf("chdash: org pageview usage: scan: %w", scanErr)
		return 0, err
	}
	return n, nil
}

// GetOrgEventsByMonthCH is a team's billed events per calendar month (UTC) over [start, end): Warden's events history
// (28-11-2026). The same envelope as GetOrgPageviewUsageCH above, the meter it must agree with: the empty roster
// answers nothing without a query, the CDC watermark is waited for, and the statement runs under the per-query memory
// cap and the caller's deadline. The statement is the meter's own clauses grouped by month
// (database.OrgEventsByMonthClickHouseSQL), so a month's figure here is the meter's count of that month. Months with no
// events have no entry; ordering is by month.
func (c *Client) GetOrgEventsByMonthCH(ctx context.Context, siteIDs []string, start, end, snapshotAt time.Time, watermarkBudget time.Duration) (out []database.OrgMonthEvents, err error) {
	if len(siteIDs) == 0 {
		return nil, nil
	}
	defer func() { c.recordQueryAvailability(err) }()

	if err = c.WaitForWatermark(ctx, snapshotAt, watermarkBudget); err != nil {
		return nil, err
	}

	driverCtx, cancel := clampedExecutionCtx(ctx)
	defer cancel()
	settingsCtx := withQuerySettings(driverCtx, c.maxQueryMemoryBytes, c.maxQueryThreads)

	query := database.OrgEventsByMonthClickHouseSQL()
	if secs := chMaxExecutionTimeSeconds(ctx); secs > 0 {
		query = appendMaxExecutionTime(query, secs)
	}
	rows, qErr := c.db.QueryContext(settingsCtx, query,
		clickhouse.Named("site_ids", siteIDs),
		clickhouse.Named("start", start.UTC()),
		clickhouse.Named("end", end.UTC()))
	if qErr != nil {
		err = fmt.Errorf("chdash: org events by month: %w", qErr)
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var m database.OrgMonthEvents
		var n uint64
		if scanErr := rows.Scan(&m.Month, &n); scanErr != nil {
			err = fmt.Errorf("chdash: org events by month: scan: %w", scanErr)
			return nil, err
		}
		// A Date has no zone; the month is read from the value's own fields, so the key is the same first-of-month
		// instant in UTC whatever location the driver decoded it in.
		m.Month = time.Date(m.Month.Year(), m.Month.Month(), 1, 0, 0, 0, 0, time.UTC)
		m.Events = int64(n)
		out = append(out, m)
	}
	if rErr := rows.Err(); rErr != nil {
		err = fmt.Errorf("chdash: org events by month: %w", rErr)
		return nil, err
	}
	return out, nil
}

// GetSiteEventsCH is each listed site's billed events over [start, end), by site id: Warden's Sites page (30-11-2026),
// over the current UTC calendar month. The same envelope as GetOrgPageviewUsageCH, the meter it must agree with: the
// empty list answers nothing without a query, the CDC watermark is waited for, and the statement runs under the
// per-query memory cap and the caller's deadline. The statement is the meter's own clauses grouped by site
// (database.SiteEventsClickHouseSQL). A site with no events in the window has no entry.
func (c *Client) GetSiteEventsCH(ctx context.Context, siteIDs []string, start, end, snapshotAt time.Time, watermarkBudget time.Duration) (out map[string]int64, err error) {
	if len(siteIDs) == 0 {
		return map[string]int64{}, nil
	}
	defer func() { c.recordQueryAvailability(err) }()

	if err = c.WaitForWatermark(ctx, snapshotAt, watermarkBudget); err != nil {
		return nil, err
	}

	driverCtx, cancel := clampedExecutionCtx(ctx)
	defer cancel()
	settingsCtx := withQuerySettings(driverCtx, c.maxQueryMemoryBytes, c.maxQueryThreads)

	query := database.SiteEventsClickHouseSQL()
	if secs := chMaxExecutionTimeSeconds(ctx); secs > 0 {
		query = appendMaxExecutionTime(query, secs)
	}
	rows, qErr := c.db.QueryContext(settingsCtx, query,
		clickhouse.Named("site_ids", siteIDs),
		clickhouse.Named("start", start.UTC()),
		clickhouse.Named("end", end.UTC()))
	if qErr != nil {
		err = fmt.Errorf("chdash: site events: %w", qErr)
		return nil, err
	}
	defer rows.Close()
	out = make(map[string]int64, len(siteIDs))
	for rows.Next() {
		var site string
		var n uint64
		if scanErr := rows.Scan(&site, &n); scanErr != nil {
			err = fmt.Errorf("chdash: site events: scan: %w", scanErr)
			return nil, err
		}
		out[site] = int64(n)
	}
	if rErr := rows.Err(); rErr != nil {
		err = fmt.Errorf("chdash: site events: %w", rErr)
		return nil, err
	}
	return out, nil
}
