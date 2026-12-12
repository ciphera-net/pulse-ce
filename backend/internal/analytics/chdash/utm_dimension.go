package chdash

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2"

	"github.com/ciphera/pulse-backend/internal/analytics/daystate"
	"github.com/ciphera/pulse-backend/internal/database"
)

// ─── The standalone UTM dimension breakdown (PULSE-236, handover 35 §1.5) ──────────────────────
//
// GetUTMDimensionCH is GetPagesTableCH's own shape (setup stages on a pinned connection, one
// final statement, the SAME row guard / watermark wait / memory-thread settings / execution
// clamp), reused for an equally rare route (chread_utm.go's own doc comment on why this never
// joins the shared dashboard build): the public /breakdown route's three UTM dimensions and the
// site export's three UTM tables.

// GetUTMDimensionCH answers one standalone UTM dimension from raw rows. filterWhere/filterArgs
// are the compiled dashboard filter's row predicate ("" / nil for an unfiltered range); a
// filtered range is guarded by the rows its filter admits (PULSE-297), an unfiltered one by the
// range's rows — checkRowGuard/checkRowGuardWith's own identical split every other raw arm uses.
func (c *Client) GetUTMDimensionCH(ctx context.Context, in database.TodaySinglePassInput, dimension string, snapshotAt time.Time, watermarkBudget time.Duration, filterWhere string, filterArgs []any, events []database.EventCondition, limit int) (rows []*database.UTMStat, err error) {
	defer func() { c.recordQueryAvailability(err) }()

	finalSQL, sqlErr := database.UTMDimensionClickHouseSQL(dimension)
	if sqlErr != nil {
		err = sqlErr
		return nil, err
	}

	baseArgs := namedParams(in)
	whereSQL, whereNamed := bindFilterPlaceholders(filterWhere, filterArgs, "wf")
	// Event conditions (design 15-11-2026-event-and-outbound-link-filter-design.md §6.2) keep or drop whole
	// visitor-days: the exact clause goes into ch_src through whereSQL, as in the dashboard's filtered build,
	// and the row guard estimates with the estimate form (no FINAL, no guards, a negated condition left out),
	// which can only over-count. Their parameters are named (ec<i>_…) and carry their own site and range.
	estimateWhere := whereSQL
	if len(events) > 0 {
		evParams := map[string]any{}
		whereSQL += database.EventConditionsCH(events, in.SiteID, in.StartDate, in.EndDate, evParams)
		estimateWhere += database.EventConditionsCHEstimate(events, in.SiteID, in.StartDate, in.EndDate, evParams)
		for k, v := range evParams {
			whereNamed = append(whereNamed, clickhouse.Named(k, v))
		}
	}
	setupArgs := append(append([]any{}, baseArgs...), whereNamed...)

	if whereSQL == "" {
		err = c.checkRowGuard(ctx, in.SiteID, in.StartDate, in.EndDate, snapshotAt, watermarkBudget)
	} else {
		err = c.checkRowGuardWith(ctx, in.SiteID, snapshotAt, watermarkBudget, "in the filter's qualifying sessions", func(ctx context.Context) (int64, error) {
			return c.estimateFilteredRowCount(ctx, estimateWhere, setupArgs)
		})
	}
	if errors.Is(err, ErrTooManyRows) {
		// Over DASHBOARD_CH_MAX_ROWS in one read: read it in pieces of whole site-local days, each under the cap
		// (the watermark has been waited for: the guard reports it first).
		rows, err = c.utmDimensionInPieces(ctx, in, dimension, filterWhere, filterArgs, events, limit)
		return rows, err
	}
	if err != nil {
		return nil, err
	}

	conn, connErr := c.db.Conn(ctx)
	if connErr != nil {
		err = fmt.Errorf("chdash: acquire connection: %w", connErr)
		return nil, err
	}
	defer conn.Close()

	// driverCtx for every statement on this connection, the pre-cleanup DROP included — see
	// GetDashboardCH's own comment on why (a clamp violation there poisons the connection).
	driverCtx, driverCancel := clampedExecutionCtx(ctx)
	defer driverCancel()
	dropTempTables(driverCtx, conn)
	defer dropTempTables(context.Background(), conn)

	settingsCtx := withQuerySettings(driverCtx, c.maxQueryMemoryBytes, c.maxQueryThreads)
	for i, stmt := range database.UTMDimensionClickHouseSetupSQL(whereSQL) {
		if execErr := c.execSetupStage(ctx, settingsCtx, conn, stmt, setupArgs...); execErr != nil {
			err = fmt.Errorf("chdash: utm dimension setup stage %d: %w", i, execErr)
			return nil, err
		}
	}

	if secs := chMaxExecutionTimeSeconds(ctx); secs > 0 {
		finalSQL = appendMaxExecutionTime(finalSQL, secs)
	}
	res, queryErr := conn.QueryContext(settingsCtx, finalSQL, clickhouse.Named("limit_n", uint32(limit)))
	if queryErr != nil {
		err = fmt.Errorf("chdash: utm dimension query: %w", queryErr)
		return nil, err
	}
	rows, scanErr := database.ScanUTMStatRows(res)
	closeErr := res.Close()
	if scanErr != nil {
		err = fmt.Errorf("chdash: utm dimension scan: %w", scanErr)
		return nil, err
	}
	if closeErr != nil {
		err = fmt.Errorf("chdash: utm dimension rows: %w", closeErr)
		return nil, err
	}
	return rows, nil
}

// utmRowsByDayQuery is the read in pieces' plan: the range's rows by site-local day, the population of
// estimateRowCountQuery (no FINAL, none of the stages' guards), so it can only over-count, as the row guard does.
const utmRowsByDayQuery = `SELECT toString(toDate(toTimeZone(timestamp, {tz:String}))) AS d, count() AS n FROM pulse.events
	WHERE site_id = {site_id:UUID} AND timestamp >= {start:DateTime64(6)} AND timestamp <= {end:DateTime64(6)}
	GROUP BY d ORDER BY d`

// utmPiece is one piece of a read in pieces: a span of whole site-local days, the first and last clamped to the range.
type utmPiece struct{ start, end time.Time }

// utmPieces plans a read in pieces from the rows of each site-local day: daystate.PlanChunks' packing (calendar-
// consecutive days whose rows stay at or under the cap; every day of the range is a candidate, an empty one at zero,
// so a piece's span holds exactly the days it counted), then each chunk's span as instants. The pieces cover the range
// whole, without overlap: the first starts at its start, the last ends at its end, and each other boundary is a
// site-local midnight. A day over the cap on its own cannot be read under it: ErrTooManyRows, the guard's refusal.
func utmPieces(rowsByDay map[string]int64, loc *time.Location, start, end time.Time, maxRows int) ([]utmPiece, error) {
	first := start.In(loc)
	last := end.In(loc)
	var candidates []daystate.DayCandidate
	for d := time.Date(first.Year(), first.Month(), first.Day(), 0, 0, 0, 0, loc); !d.After(last); d = time.Date(d.Year(), d.Month(), d.Day()+1, 0, 0, 0, 0, loc) {
		n := rowsByDay[d.Format("2006-01-02")]
		if n > int64(maxRows) {
			return nil, fmt.Errorf("chdash: %d rows on %s alone exceed the %d-row cap (DASHBOARD_CH_MAX_ROWS): %w", n, d.Format("2006-01-02"), maxRows, ErrTooManyRows)
		}
		candidates = append(candidates, daystate.DayCandidate{Day: d, RowEstimate: uint64(n)})
	}
	chunks := daystate.PlanChunks(candidates, uint64(maxRows))
	pieces := make([]utmPiece, 0, len(chunks))
	for i, ch := range chunks {
		p := utmPiece{start: ch.Days[0], end: end}
		if i == 0 {
			p.start = start
		}
		if i+1 < len(chunks) {
			p.end = chunks[i+1].Days[0].Add(-time.Microsecond)
		}
		pieces = append(pieces, p)
	}
	return pieces, nil
}

// utmDimensionInPieces answers a breakdown whose rows are over DASHBOARD_CH_MAX_ROWS in one read: in pieces of whole
// site-local days (utmPieces), each under the cap, on one pinned connection. Each piece runs the one-read statement's
// own setup stages over its span and adds its figures to the accumulator utm_acc
// (database.UTMDimensionPieceClickHouseSQL); the final statement merges them (UTMDimensionPiecesFinalClickHouseSQL).
//
// 🔑 The figures are the one read's. Visitors merge exactly (uniqExact states). Pageviews and visits are sums, and a
// visit never spans two pieces after 26-08-2026 because a session ends at the site's midnight; before that a session
// ended at UTC midnight, so a visit across the site's own midnight is two visits here, which is how the dashboard's
// per-day state has always counted those days. An event condition is a test on a visitor-day, and each piece holds
// whole site-local days, so it is evaluated per piece over the piece's own span.
func (c *Client) utmDimensionInPieces(ctx context.Context, in database.TodaySinglePassInput, dimension, filterWhere string, filterArgs []any, events []database.EventCondition, limit int) ([]*database.UTMStat, error) {
	if _, err := database.UTMDimensionPieceClickHouseSQL(dimension, true); err != nil {
		return nil, err
	}
	loc := in.Loc
	if loc == nil {
		loc = time.UTC
	}
	tz := in.Timezone
	if tz == "" {
		tz = loc.String()
	}
	rowsByDay, err := c.utmRowsByDay(ctx, in.SiteID, tz, in.StartDate, in.EndDate)
	if err != nil {
		return nil, err
	}
	pieces, err := utmPieces(rowsByDay, loc, in.StartDate, in.EndDate, c.maxRows)
	if err != nil {
		return nil, err
	}

	conn, connErr := c.db.Conn(ctx)
	if connErr != nil {
		return nil, fmt.Errorf("chdash: acquire connection: %w", connErr)
	}
	defer conn.Close()

	driverCtx, driverCancel := clampedExecutionCtx(ctx)
	defer driverCancel()
	drop := append(append([]string{}, database.TodaySinglePassClickHouseDropSQL...), database.UTMDimensionPiecesDropSQL...)
	dropTempTablesList(driverCtx, conn, drop)
	defer dropTempTablesList(context.Background(), conn, drop)

	settingsCtx := withQuerySettings(driverCtx, c.maxQueryMemoryBytes, c.maxQueryThreads)
	for i, p := range pieces {
		pin := in
		pin.StartDate, pin.EndDate = p.start, p.end
		if pin.SeriesEnd.After(p.end) {
			pin.SeriesEnd = p.end
		}
		whereSQL, whereNamed := bindFilterPlaceholders(filterWhere, filterArgs, "wf")
		if len(events) > 0 {
			evParams := map[string]any{}
			whereSQL += database.EventConditionsCH(events, in.SiteID, p.start, p.end, evParams)
			for k, v := range evParams {
				whereNamed = append(whereNamed, clickhouse.Named(k, v))
			}
		}
		setupArgs := append(namedParams(pin), whereNamed...)
		// The previous piece's stages go; the accumulator stays.
		dropTempTables(driverCtx, conn)
		for j, stmt := range database.UTMDimensionClickHouseSetupSQL(whereSQL) {
			if execErr := c.execSetupStage(ctx, settingsCtx, conn, stmt, setupArgs...); execErr != nil {
				return nil, fmt.Errorf("chdash: utm dimension piece %d of %d, setup stage %d: %w", i+1, len(pieces), j, execErr)
			}
		}
		add, _ := database.UTMDimensionPieceClickHouseSQL(dimension, i == 0)
		if secs := chMaxExecutionTimeSeconds(ctx); secs > 0 {
			add = appendMaxExecutionTime(add, secs)
		}
		if _, execErr := conn.ExecContext(settingsCtx, add); execErr != nil {
			return nil, fmt.Errorf("chdash: utm dimension piece %d of %d: %w", i+1, len(pieces), execErr)
		}
	}

	finalSQL := database.UTMDimensionPiecesFinalClickHouseSQL
	if secs := chMaxExecutionTimeSeconds(ctx); secs > 0 {
		finalSQL = appendMaxExecutionTime(finalSQL, secs)
	}
	res, queryErr := conn.QueryContext(settingsCtx, finalSQL, clickhouse.Named("limit_n", uint32(limit)))
	if queryErr != nil {
		return nil, fmt.Errorf("chdash: utm dimension pieces query: %w", queryErr)
	}
	rows, scanErr := database.ScanUTMStatRows(res)
	closeErr := res.Close()
	if scanErr != nil {
		return nil, fmt.Errorf("chdash: utm dimension pieces scan: %w", scanErr)
	}
	if closeErr != nil {
		return nil, fmt.Errorf("chdash: utm dimension pieces rows: %w", closeErr)
	}
	return rows, nil
}

// utmRowsByDay runs utmRowsByDayQuery on a pooled connection with the client's per-query settings, as
// estimateRowCount runs its estimate.
func (c *Client) utmRowsByDay(ctx context.Context, siteID, tz string, start, end time.Time) (map[string]int64, error) {
	driverCtx, cancel := clampedExecutionCtx(ctx)
	defer cancel()
	settingsCtx := withQuerySettings(driverCtx, c.maxQueryMemoryBytes, c.maxQueryThreads)
	query := utmRowsByDayQuery
	if secs := chMaxExecutionTimeSeconds(ctx); secs > 0 {
		query = appendMaxExecutionTime(query, secs)
	}
	res, err := c.db.QueryContext(settingsCtx, query,
		clickhouse.Named("site_id", siteID),
		clickhouse.Named("tz", tz),
		clickhouse.Named("start", start.UTC()),
		clickhouse.Named("end", end.UTC()))
	if err != nil {
		return nil, fmt.Errorf("chdash: utm rows by day: %w", err)
	}
	defer res.Close()
	out := map[string]int64{}
	for res.Next() {
		var d string
		var n uint64
		if err := res.Scan(&d, &n); err != nil {
			return nil, fmt.Errorf("chdash: utm rows by day scan: %w", err)
		}
		out[d] = int64(n)
	}
	return out, res.Err()
}
