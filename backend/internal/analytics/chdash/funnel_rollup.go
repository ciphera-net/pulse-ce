package chdash

import (
	"context"
	"fmt"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2"

	"github.com/ciphera/pulse-backend/internal/database"
)

// ─── the saved-funnel readers' stored days on pulse.funnel_daily (PUL-17 Phase 2) ─────────────
//
// pulse.funnel_daily is written by the funnels rollup writer (chwriter), not the CDC stream, so
// this read waits for no watermark: the readers ask only for days rollup_state confirms, and the
// writer commits that confirmation after its ClickHouse write landed
// (database/funnel_daily_ch.go's header).

// FunnelRollupRowsCH reads one funnel's stored rows on dates (site-local YYYY-MM-DD): with their
// samples (database.FunnelDailyCHRowsSQL) or counts only (database.FunnelDailyCHCountsSQL).
func (c *Client) FunnelRollupRowsCH(ctx context.Context, siteID, funnelID string, dates []string, samples bool) (out []database.FunnelDailyStoredRow, err error) {
	defer func() { c.recordQueryAvailability(err) }()
	driverCtx, cancel := clampedExecutionCtx(ctx)
	defer cancel()
	settingsCtx := withQuerySettings(driverCtx, c.maxQueryMemoryBytes, c.maxQueryThreads)
	q := database.FunnelDailyCHCountsSQL
	if samples {
		q = database.FunnelDailyCHRowsSQL
	}
	if secs := chMaxExecutionTimeSeconds(ctx); secs > 0 {
		q = appendMaxExecutionTime(q, secs)
	}
	rows, qerr := c.db.QueryContext(settingsCtx, q,
		clickhouse.Named("site_id", siteID),
		clickhouse.Named("funnel_id", funnelID),
		clickhouse.Named("dates", dates))
	if qerr != nil {
		err = fmt.Errorf("chdash: funnel rollup: %w", qerr)
		return nil, err
	}
	defer rows.Close()
	out = []database.FunnelDailyStoredRow{}
	for rows.Next() {
		var (
			r      database.FunnelDailyStoredRow
			stepNo int64
			serr   error
		)
		if samples {
			serr = rows.Scan(&r.Date, &stepNo, &r.Reached, &r.FromPrev, &r.FromEntry)
		} else {
			serr = rows.Scan(&r.Date, &stepNo, &r.Reached)
		}
		if serr != nil {
			err = fmt.Errorf("chdash: funnel rollup: scan: %w", serr)
			return nil, err
		}
		r.StepNo = int(stepNo)
		out = append(out, r)
	}
	if rerr := rows.Err(); rerr != nil {
		err = fmt.Errorf("chdash: funnel rollup: %w", rerr)
		return nil, err
	}
	return out, nil
}

// FunnelRollupCHArm adapts FunnelRollupRowsCH to database.FunnelRollupCHArm, each call bounded by
// timeout (the dashboard engine's per-attempt budget: the readers are request paths).
func (c *Client) FunnelRollupCHArm(timeout time.Duration) database.FunnelRollupCHArm {
	return func(ctx context.Context, siteID, funnelID string, dates []string, samples bool) ([]database.FunnelDailyStoredRow, error) {
		cctx, cancel := context.WithTimeout(ctx, timeout)
		defer cancel()
		return c.FunnelRollupRowsCH(cctx, siteID, funnelID, dates, samples)
	}
}
