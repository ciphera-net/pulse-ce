package chdash

import (
	"context"
	"fmt"
	"github.com/ciphera/pulse-backend/internal/analytics/chevents"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2"

	"github.com/ciphera/pulse-backend/internal/database"
)

// JourneyDayRowsCH streams one site-local day [dayStart, dayEnd) of visible pageviews to fn, in
// the Postgres row source's order (database.JourneyDayCHSQL), for the Journeys producer
// (PULSE-305). It first waits for the CDC watermark to pass snapshotAt, so a day read now holds
// every row Postgres holds now. Bounded by the per-query memory/thread settings and the execution
// clamp like every ClickHouse read; an error from fn stops the read and is returned.
func (c *Client) JourneyDayRowsCH(ctx context.Context, siteID string, dayStart, dayEnd, snapshotAt time.Time, watermarkBudget time.Duration, fn func(database.JourneyEventRow) error) (err error) {
	defer func() { c.recordQueryAvailability(err) }()
	if err = c.WaitForWatermark(ctx, snapshotAt, watermarkBudget); err != nil {
		return err
	}

	driverCtx, cancel := clampedExecutionCtx(ctx)
	defer cancel()
	settingsCtx := withQuerySettings(driverCtx, c.maxQueryMemoryBytes, c.maxQueryThreads)
	q := database.JourneyDayCHSQL(chevents.Current())
	if secs := chMaxExecutionTimeSeconds(ctx); secs > 0 {
		q = appendMaxExecutionTime(q, secs)
	}
	rows, qerr := c.db.QueryContext(settingsCtx, q,
		clickhouse.Named("site_id", siteID),
		clickhouse.Named("day_start", dayStart.UTC()),
		clickhouse.Named("day_end", dayEnd.UTC()))
	if qerr != nil {
		err = fmt.Errorf("chdash: journey day rows: %w", qerr)
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var (
			r          database.JourneyEventRow
			deviceType string
		)
		if serr := rows.Scan(&r.SessionID, &r.Path, &r.Referrer, &r.Country, &deviceType, &r.Timestamp, &r.Duration); serr != nil {
			err = fmt.Errorf("chdash: journey day rows: scan: %w", serr)
			return err
		}
		if deviceType != "" {
			dt := deviceType
			r.DeviceType = &dt
		}
		if ferr := fn(r); ferr != nil {
			return ferr
		}
	}
	if rerr := rows.Err(); rerr != nil {
		err = fmt.Errorf("chdash: journey day rows: %w", rerr)
		return err
	}
	return nil
}

// JourneyCHArm adapts JourneyDayRowsCH to database.JourneyCHArm, each call bounded by timeout.
func (c *Client) JourneyCHArm(timeout, watermarkBudget time.Duration) database.JourneyCHArm {
	return func(ctx context.Context, siteID string, dayStart, dayEnd time.Time, fn func(database.JourneyEventRow) error) error {
		cctx, cancel := context.WithTimeout(ctx, timeout)
		defer cancel()
		return c.JourneyDayRowsCH(cctx, siteID, dayStart, dayEnd, database.ReadSnapshotAt(cctx), watermarkBudget, fn)
	}
}
