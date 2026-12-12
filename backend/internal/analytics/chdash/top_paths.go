package chdash

import (
	"context"
	"fmt"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2"

	"github.com/ciphera/pulse-backend/internal/database"
)

// TopPathsCH is a site's most viewed paths over [from, to], most pageviews first, ties by path: the page-decay
// watcher's candidates statement (database.PageDailyCHDecayCandidatesSQL) over pulse.page_daily. The Search page's
// daily index check asks Google about these (migration 295).
func (c *Client) TopPathsCH(ctx context.Context, siteID string, from, to time.Time, limit int) (out []string, err error) {
	defer func() { c.recordQueryAvailability(err) }()
	if limit < 0 {
		limit = 0
	}
	driverCtx, cancel := clampedExecutionCtx(ctx)
	defer cancel()
	settingsCtx := withQuerySettings(driverCtx, c.maxQueryMemoryBytes, c.maxQueryThreads)
	stmt := database.PageDailyCHDecayCandidatesSQL
	if secs := chMaxExecutionTimeSeconds(ctx); secs > 0 {
		stmt = appendMaxExecutionTime(stmt, secs)
	}
	rows, qerr := c.db.QueryContext(settingsCtx, stmt,
		clickhouse.Named("site_id", siteID),
		clickhouse.Named("from", from.Format("2006-01-02")),
		clickhouse.Named("to", to.Format("2006-01-02")),
		clickhouse.Named("candidates_n", uint32(limit)),
	)
	if qerr != nil {
		err = fmt.Errorf("chdash: top paths: %w", qerr)
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var p string
		if serr := rows.Scan(&p); serr != nil {
			err = fmt.Errorf("chdash: top paths: scan: %w", serr)
			return nil, err
		}
		out = append(out, p)
	}
	if rerr := rows.Err(); rerr != nil {
		err = fmt.Errorf("chdash: top paths: %w", rerr)
		return nil, err
	}
	return out, nil
}

// TopPathsCHArm adapts TopPathsCH to database.TopPathsCHArm, each call bounded by timeout.
func (c *Client) TopPathsCHArm(timeout time.Duration) database.TopPathsCHArm {
	return func(ctx context.Context, siteID string, from, to time.Time, limit int) ([]string, error) {
		cctx, cancel := context.WithTimeout(ctx, timeout)
		defer cancel()
		return c.TopPathsCH(cctx, siteID, from, to, limit)
	}
}
