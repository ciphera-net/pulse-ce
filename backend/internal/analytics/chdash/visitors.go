package chdash

import (
	"context"
	"fmt"
	"github.com/ciphera/pulse-backend/internal/analytics/chevents"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2"

	"github.com/ciphera/pulse-backend/internal/database"
)

// VisitorLiveRecencyCH answers one raw segment of the roster's recency walk on ClickHouse
// (PULSE-306, database.VisitorLiveRecencyCHSQL; per-day state's RawRecency arm). It first waits for
// the CDC watermark to pass snapshotAt, so the raw range holds every row Postgres holds now.
func (c *Client) VisitorLiveRecencyCH(ctx context.Context, siteID string, r database.VisitorLiveRange, desc bool, limit int, snapshotAt time.Time, watermarkBudget time.Duration) (out []database.VisitorRecencyCandidate, err error) {
	defer func() { c.recordQueryAvailability(err) }()
	if err = c.WaitForWatermark(ctx, snapshotAt, watermarkBudget); err != nil {
		return nil, err
	}
	driverCtx, cancel := clampedExecutionCtx(ctx)
	defer cancel()
	settingsCtx := withQuerySettings(driverCtx, c.maxQueryMemoryBytes, c.maxQueryThreads)
	q := database.VisitorLiveRecencyCHSQL(desc)
	if secs := chMaxExecutionTimeSeconds(ctx); secs > 0 {
		q = appendMaxExecutionTime(q, secs)
	}
	if limit < 0 {
		limit = 0
	}
	rows, qerr := c.db.QueryContext(settingsCtx, q,
		clickhouse.Named("site_id", siteID),
		clickhouse.Named("from", r.From.UTC()), clickhouse.Named("to", r.To.UTC()),
		clickhouse.Named("limit_n", uint64(limit)))
	if qerr != nil {
		err = fmt.Errorf("chdash: visitor live recency: %w", qerr)
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var k database.VisitorRecencyCandidate
		if serr := rows.Scan(&k.Key, &k.Extremum); serr != nil {
			err = fmt.Errorf("chdash: visitor live recency: scan: %w", serr)
			return nil, err
		}
		out = append(out, k)
	}
	if rerr := rows.Err(); rerr != nil {
		err = fmt.Errorf("chdash: visitor live recency: %w", rerr)
		return nil, err
	}
	return out, nil
}

// VisitorActiveKeysCH answers ActiveVisitorKeys on ClickHouse (database.VisitorActiveKeysCHSQL).
// Watermark-gated like VisitorLiveRecencyCH, so a session the realtime tracker already counts has
// its rows on the mirror.
func (c *Client) VisitorActiveKeysCH(ctx context.Context, siteID string, sessionIDs []string, since, snapshotAt time.Time, watermarkBudget time.Duration) (out []string, err error) {
	defer func() { c.recordQueryAvailability(err) }()
	if len(sessionIDs) == 0 {
		return nil, nil
	}
	if err = c.WaitForWatermark(ctx, snapshotAt, watermarkBudget); err != nil {
		return nil, err
	}
	driverCtx, cancel := clampedExecutionCtx(ctx)
	defer cancel()
	settingsCtx := withQuerySettings(driverCtx, c.maxQueryMemoryBytes, c.maxQueryThreads)
	q := database.VisitorActiveKeysCHSQL()
	if secs := chMaxExecutionTimeSeconds(ctx); secs > 0 {
		q = appendMaxExecutionTime(q, secs)
	}
	rows, qerr := c.db.QueryContext(settingsCtx, q,
		clickhouse.Named("site_id", siteID),
		clickhouse.Named("since", since.UTC()),
		clickhouse.Named("sessions", sessionIDs))
	if qerr != nil {
		err = fmt.Errorf("chdash: visitor active keys: %w", qerr)
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var k string
		if serr := rows.Scan(&k); serr != nil {
			err = fmt.Errorf("chdash: visitor active keys: scan: %w", serr)
			return nil, err
		}
		out = append(out, k)
	}
	if rerr := rows.Err(); rerr != nil {
		err = fmt.Errorf("chdash: visitor active keys: %w", rerr)
		return nil, err
	}
	return out, nil
}

// scanVisitorLiveVisits reads database.VisitorRawVisitsByKeysCHSQL's rows (any number of ranges).
func scanVisitorLiveVisits(rows interface {
	Next() bool
	Scan(...any) error
	Err() error
}) ([]database.VisitorLiveVisit, error) {
	var out []database.VisitorLiveVisit
	for rows.Next() {
		var (
			v                               database.VisitorLiveVisit
			visitNo, pv, ev                 uint64
			entryPath, exitPath, deviceType string
		)
		if err := rows.Scan(&v.Key, &v.Month, &v.SessionID, &visitNo, &v.StartedAt, &v.EndedAt, &pv, &ev,
			&entryPath, &v.Referrer, &exitPath, &v.Duration, &v.HasDurationSignal,
			&v.Country, &v.Region, &v.City, &deviceType, &v.Browser, &v.OS, &v.Language,
			&v.ScreenResolution, &v.Timezone); err != nil {
			return nil, fmt.Errorf("scan: %w", err)
		}
		v.VisitNo, v.Pageviews, v.Events = int(visitNo), int(pv), int(ev)
		dt := deviceType
		v.DeviceType = &dt // NOT NULL on both engines: "" is a value, as Postgres returns it
		if pv > 0 {
			ep, xp := entryPath, exitPath
			v.EntryPath, v.ExitPath = &ep, &xp
		} else {
			v.Referrer = nil // no pageview: Postgres's LEFT JOIN to the first-touch row yields NULL
		}
		out = append(out, v)
	}
	return out, rows.Err()
}

// VisitEventsCH runs database.VisitEventsCHSQL: one page of a visit's trail and the visit's total
// step count, after the watermark has reached snapshotAt.
func (c *Client) VisitEventsCH(ctx context.Context, siteID, key, sessionID string, visitNo int, start, end time.Time, limit, offset int, snapshotAt time.Time, watermarkBudget time.Duration) (out []database.VisitEventCHRow, total int, err error) {
	defer func() { c.recordQueryAvailability(err) }()
	if err = c.WaitForWatermark(ctx, snapshotAt, watermarkBudget); err != nil {
		return nil, 0, err
	}
	driverCtx, cancel := clampedExecutionCtx(ctx)
	defer cancel()
	settingsCtx := withQuerySettings(driverCtx, c.maxQueryMemoryBytes, c.maxQueryThreads)
	q := database.VisitEventsCHSQL(chevents.Current())
	if secs := chMaxExecutionTimeSeconds(ctx); secs > 0 {
		q = appendMaxExecutionTime(q, secs)
	}
	if limit < 0 {
		limit = 0
	}
	if offset < 0 {
		offset = 0
	}
	rows, qerr := c.db.QueryContext(settingsCtx, q,
		clickhouse.Named("site_id", siteID),
		clickhouse.Named("session_id", sessionID),
		clickhouse.Named("key", key),
		clickhouse.Named("start", start.UTC()),
		clickhouse.Named("end", end.UTC()),
		clickhouse.Named("visit_no", int64(visitNo)),
		clickhouse.Named("page_limit", uint32(limit)),
		clickhouse.Named("page_offset", uint32(offset)))
	if qerr != nil {
		err = fmt.Errorf("chdash: visit events: %w", qerr)
		return nil, 0, err
	}
	defer rows.Close()
	out = []database.VisitEventCHRow{}
	for rows.Next() {
		var (
			r  database.VisitEventCHRow
			tt uint64
		)
		if serr := rows.Scan(&r.Timestamp, &r.EventName, &r.Path, &r.Properties, &r.Duration, &r.ScrollDepth, &tt); serr != nil {
			err = fmt.Errorf("chdash: visit events: scan: %w", serr)
			return nil, 0, err
		}
		total = int(tt)
		out = append(out, r)
	}
	if rerr := rows.Err(); rerr != nil {
		err = fmt.Errorf("chdash: visit events: %w", rerr)
		return nil, 0, err
	}
	return out, total, nil
}

// VisitorCHArms installs the active-keys and visit-trail statements as the visitor seam's arms,
// each call bounded by timeout (the roster, profile, visits and attributes are per-day state:
// VisitorStateArms).
func (c *Client) VisitorCHArms(timeout, watermarkBudget time.Duration) *database.VisitorCHArms {
	return &database.VisitorCHArms{
		ActiveKeys: func(ctx context.Context, siteID string, sessionIDs []string, since time.Time) ([]string, error) {
			cctx, cancel := context.WithTimeout(ctx, timeout)
			defer cancel()
			return c.VisitorActiveKeysCH(cctx, siteID, sessionIDs, since, database.ReadSnapshotAt(cctx), watermarkBudget)
		},
		VisitEvents: func(ctx context.Context, siteID, key, sessionID string, visitNo int, start, end time.Time, limit, offset int) ([]database.VisitEventCHRow, int, error) {
			cctx, cancel := context.WithTimeout(ctx, timeout)
			defer cancel()
			return c.VisitEventsCH(cctx, siteID, key, sessionID, visitNo, start, end, limit, offset, database.ReadSnapshotAt(cctx), watermarkBudget)
		},
	}
}
