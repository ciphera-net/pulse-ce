package chdash

import (
	"context"
	"fmt"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2"

	"github.com/ciphera/pulse-backend/internal/database"
)

// PathCensusCH runs database.PathCensusSQL's ClickHouse twin (database.PathCensusCHSQL): one
// site's distinct source paths over its newest sampleLimit visible pageviews since `since`, after
// the watermark has reached snapshotAt.
func (c *Client) PathCensusCH(ctx context.Context, siteID string, since time.Time, sampleLimit, distinctLimit int, snapshotAt time.Time, watermarkBudget time.Duration) (out []string, err error) {
	defer func() { c.recordQueryAvailability(err) }()
	if err = c.WaitForWatermark(ctx, snapshotAt, watermarkBudget); err != nil {
		return nil, err
	}
	driverCtx, cancel := clampedExecutionCtx(ctx)
	defer cancel()
	settingsCtx := withQuerySettings(driverCtx, c.maxQueryMemoryBytes, c.maxQueryThreads)
	q := database.PathCensusCHSQL()
	if secs := chMaxExecutionTimeSeconds(ctx); secs > 0 {
		q = appendMaxExecutionTime(q, secs)
	}
	if sampleLimit < 0 {
		sampleLimit = 0
	}
	if distinctLimit < 0 {
		distinctLimit = 0
	}
	rows, qerr := c.db.QueryContext(settingsCtx, q,
		clickhouse.Named("site_id", siteID),
		clickhouse.Named("since", since.UTC()),
		clickhouse.Named("sample_n", uint32(sampleLimit)),
		clickhouse.Named("distinct_n", uint32(distinctLimit)))
	if qerr != nil {
		err = fmt.Errorf("chdash: path census: %w", qerr)
		return nil, err
	}
	defer rows.Close()
	out = []string{}
	for rows.Next() {
		var p string
		if serr := rows.Scan(&p); serr != nil {
			err = fmt.Errorf("chdash: path census: scan: %w", serr)
			return nil, err
		}
		out = append(out, p)
	}
	if rerr := rows.Err(); rerr != nil {
		err = fmt.Errorf("chdash: path census: %w", rerr)
		return nil, err
	}
	return out, nil
}

// PathCensusCHArm adapts PathCensusCH to database.PathCensusCHArm, each call bounded by timeout.
// The census is an hourly background pass over 30 days, so a watermark a second or two behind
// changes nothing it decides; the budget is generous to keep a transient CDC lag from sending the
// million-row read back to the Postgres primary.
func (c *Client) PathCensusCHArm(timeout, watermarkBudget time.Duration) database.PathCensusCHArm {
	return func(ctx context.Context, siteID string, since time.Time, sampleLimit, distinctLimit int) ([]string, error) {
		cctx, cancel := context.WithTimeout(ctx, timeout)
		defer cancel()
		return c.PathCensusCH(cctx, siteID, since, sampleLimit, distinctLimit, database.ReadSnapshotAt(cctx), watermarkBudget)
	}
}
