package chdash

import (
	"context"
	"fmt"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2"

	"github.com/ciphera/pulse-backend/internal/database"
)

// SiteActiveHours reads, for each site, the starts of the hours in [from, to) that had an event, sorted
// (database.SiteActiveHoursClickHouseSQL): the rhythm the install-silent notifier measures each site's quiet threshold
// from (database.QuietAfterHours). A site with no event in the span is absent from the map. No watermark wait: a
// threshold read from a span of weeks does not move with the newest minute.
func (c *Client) SiteActiveHours(ctx context.Context, siteIDs []string, from, to time.Time) (out map[string][]time.Time, err error) {
	out = map[string][]time.Time{}
	if len(siteIDs) == 0 {
		return out, nil
	}
	defer func() { c.recordQueryAvailability(err) }()

	driverCtx, cancel := clampedExecutionCtx(ctx)
	defer cancel()
	settingsCtx := withQuerySettings(driverCtx, c.maxQueryMemoryBytes, c.maxQueryThreads)

	query := database.SiteActiveHoursClickHouseSQL()
	if secs := chMaxExecutionTimeSeconds(ctx); secs > 0 {
		query = appendMaxExecutionTime(query, secs)
	}
	rows, qerr := c.db.QueryContext(settingsCtx, query,
		clickhouse.Named("site_ids", siteIDs),
		clickhouse.Named("from", from.UTC()),
		clickhouse.Named("to", to.UTC()))
	if qerr != nil {
		err = fmt.Errorf("chdash: site active hours: %w", qerr)
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var siteID string
		var hours []time.Time
		if serr := rows.Scan(&siteID, &hours); serr != nil {
			err = fmt.Errorf("chdash: site active hours: scan: %w", serr)
			return nil, err
		}
		out[siteID] = hours
	}
	if rerr := rows.Err(); rerr != nil {
		err = fmt.Errorf("chdash: site active hours: %w", rerr)
		return nil, err
	}
	return out, nil
}
