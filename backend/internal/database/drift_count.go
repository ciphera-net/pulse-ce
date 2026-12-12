package database

import (
	"context"
	"fmt"
	"sync"
	"time"
)

// VisiblePageviewsCHArm counts a site's visible pageviews in [start, end) on ClickHouse
// (chdash.Client.VisiblePageviewsCH). Installed by the command that runs the drift check
// (cmd/recompute-daily-stats) under INGEST_TARGET=clickhouse.
type VisiblePageviewsCHArm func(ctx context.Context, siteID string, start, end time.Time) (int, error)

var (
	visiblePageviewsCHArmMu sync.RWMutex
	visiblePageviewsCHArm   VisiblePageviewsCHArm
)

// SetVisiblePageviewsCHArm installs CountVisiblePageviews' ClickHouse read. nil uninstalls.
func SetVisiblePageviewsCHArm(a VisiblePageviewsCHArm) {
	visiblePageviewsCHArmMu.Lock()
	visiblePageviewsCHArm = a
	visiblePageviewsCHArmMu.Unlock()
}

// DriftCountStatementTimeout bounds ONE site-day's live pageview count in the page_daily drift
// check (aggregator.PreviewRange). The API's 15 s connection default is sized for a person waiting
// on a dashboard, not for a nightly batch scan: the largest site's day (~426k pageviews) counts in
// 9.6 s on a warm standby, and the 08-10-2026 05:50 UTC run on the primary timed out on it
// ("canceling statement due to statement timeout"), failing the whole check.
const DriftCountStatementTimeout = "120s"

// CountVisiblePageviews counts a site's visible pageviews (the product's own definition:
// excluded = false, not convicted, event_name = 'pageview') in [start, end) on POSTGRES — the
// independent side of the drift check, which compares it with page_daily (written from
// ClickHouse), so a CDC or writer fault shows up as disagreement. It runs in a READ ONLY
// transaction on the healthy read replica when one is configured (the nightly 90-day scan stays
// off the primary), else on the primary, with DriftCountStatementTimeout set for this
// transaction only.
//
// 🔑 Cut gate 9c (Phase 4 design §4A.14): after the ingest cut (PostgresEventsRetired) Postgres
// `events` holds nothing written since, so every day after the cut would count 0 and read as drift.
// The count then comes from ClickHouse pulse.events (VisiblePageviewsCHArm, the same predicate with
// the held-session anti-join), still independent of page_daily's stored rows; with no arm installed
// it is an error, never Postgres.
func (c *Client) CountVisiblePageviews(ctx context.Context, siteID string, start, end time.Time) (int, error) {
	if PostgresEventsRetired() {
		visiblePageviewsCHArmMu.RLock()
		arm := visiblePageviewsCHArm
		visiblePageviewsCHArmMu.RUnlock()
		if arm == nil {
			return 0, fmt.Errorf("count visible pageviews: no ClickHouse read installed: %w", ErrPostgresEventsRetired)
		}
		n, err := arm(ctx, siteID, start, end)
		if err != nil {
			return 0, fmt.Errorf("count visible pageviews: %w", err)
		}
		return n, nil
	}
	tx, err := c.readOnlyTx(WithReadReplica(ctx))
	if err != nil {
		return 0, fmt.Errorf("count visible pageviews: begin: %w", err)
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx, `SET LOCAL statement_timeout = '`+DriftCountStatementTimeout+`'`); err != nil {
		return 0, fmt.Errorf("count visible pageviews: statement timeout: %w", err)
	}
	var n int
	if err := tx.QueryRowContext(ctx, `
		SELECT COUNT(*) FROM events
		WHERE site_id = $1 AND excluded = false AND cerberus_verdict_id IS NULL`+HeldSessionsExcludedPG("events.")+` AND event_name = 'pageview'
		  AND timestamp >= $2 AND timestamp < $3`,
		siteID, start, end,
	).Scan(&n); err != nil {
		return 0, fmt.Errorf("count visible pageviews: %w", err)
	}
	return n, nil
}
