package chdash

import (
	"context"
	"database/sql"
	"fmt"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2"

	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/pagedecay"
)

// PageDailyDayCH reads one site-local day's page_daily rows on ClickHouse
// (database.PageDailyDayCHSQL), for the page_daily writer (PULSE-333). It first waits until the CDC
// watermark reaches snapshotAt EXACTLY (WaitForWatermarkExact, no tolerance): the writer's
// conviction self-heal trusts that every commit before its read start is in these rows.
func (c *Client) PageDailyDayCH(ctx context.Context, siteID string, dayStart, dayEnd, snapshotAt time.Time, watermarkBudget time.Duration) (out []database.PageDailyRow, err error) {
	defer func() { c.recordQueryAvailability(err) }()
	if err = c.WaitForWatermarkExact(ctx, snapshotAt, watermarkBudget); err != nil {
		return nil, err
	}
	driverCtx, cancel := clampedExecutionCtx(ctx)
	defer cancel()
	settingsCtx := withQuerySettings(driverCtx, c.maxQueryMemoryBytes, c.maxQueryThreads)
	q := database.PageDailyDayCHSQL()
	if secs := chMaxExecutionTimeSeconds(ctx); secs > 0 {
		q = appendMaxExecutionTime(q, secs)
	}
	rows, qerr := c.db.QueryContext(settingsCtx, q,
		clickhouse.Named("site_id", siteID),
		clickhouse.Named("day_start", dayStart.UTC()),
		clickhouse.Named("day_end", dayEnd.UTC()))
	if qerr != nil {
		err = fmt.Errorf("chdash: page_daily day: %w", qerr)
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var r database.PageDailyRow
		if serr := rows.Scan(&r.Path, &r.Pageviews, &r.Visitors); serr != nil {
			err = fmt.Errorf("chdash: page_daily day: scan: %w", serr)
			return nil, err
		}
		out = append(out, r)
	}
	if rerr := rows.Err(); rerr != nil {
		err = fmt.Errorf("chdash: page_daily day: %w", rerr)
		return nil, err
	}
	return out, nil
}

// PageDailyDayTimeout and PageDailyDayWatermarkBudget are the page_daily writer's day-read budgets
// (PageDailyCHArm's arguments): a background whole-day read, so a generous watermark budget lets a
// transient CDC lag pass instead of failing the day. cmd/server installs the live writer's arm with
// them and cmd/recompute-daily-stats its own, so a backfill reads exactly as the live writer does.
const (
	PageDailyDayTimeout         = 2 * time.Minute
	PageDailyDayWatermarkBudget = 30 * time.Second
)

// PageDailyCHArm adapts PageDailyDayCH to database.PageDailyCHArm, each call bounded by timeout.
func (c *Client) PageDailyCHArm(timeout, watermarkBudget time.Duration) database.PageDailyCHArm {
	return func(ctx context.Context, siteID string, dayStart, dayEnd, snapshotAt time.Time) ([]database.PageDailyRow, error) {
		cctx, cancel := context.WithTimeout(ctx, timeout)
		defer cancel()
		return c.PageDailyDayCH(cctx, siteID, dayStart, dayEnd, snapshotAt, watermarkBudget)
	}
}

// ─── the two page_daily readers on pulse.page_daily (PUL-17 Phase 2) ─────────────────────────
//
// pulse.page_daily is not fed by the CDC stream (the aggregator writes it, chwriter), so neither
// read waits for the CDC watermark: a row is visible the moment the writer's insert returns.

// PageTrendsCH reads the trend's points for paths on [from, to] (database.PageDailyCHTrendSQL).
func (c *Client) PageTrendsCH(ctx context.Context, siteID string, paths []string, from, to time.Time) (out []database.PageDailyPoint, err error) {
	defer func() { c.recordQueryAvailability(err) }()
	driverCtx, cancel := clampedExecutionCtx(ctx)
	defer cancel()
	settingsCtx := withQuerySettings(driverCtx, c.maxQueryMemoryBytes, c.maxQueryThreads)
	q := database.PageDailyCHTrendSQL
	if secs := chMaxExecutionTimeSeconds(ctx); secs > 0 {
		q = appendMaxExecutionTime(q, secs)
	}
	rows, qerr := c.db.QueryContext(settingsCtx, q,
		clickhouse.Named("site_id", siteID),
		clickhouse.Named("from", from.Format("2006-01-02")),
		clickhouse.Named("to", to.Format("2006-01-02")),
		clickhouse.Named("paths", paths))
	if qerr != nil {
		err = fmt.Errorf("chdash: page trends: %w", qerr)
		return nil, err
	}
	defer rows.Close()
	out = []database.PageDailyPoint{}
	for rows.Next() {
		var p database.PageDailyPoint
		if serr := rows.Scan(&p.Path, &p.Day, &p.Pageviews); serr != nil {
			err = fmt.Errorf("chdash: page trends: scan: %w", serr)
			return nil, err
		}
		p.Day = utcCivilDate(p.Day)
		out = append(out, p)
	}
	if rerr := rows.Err(); rerr != nil {
		err = fmt.Errorf("chdash: page trends: %w", rerr)
		return nil, err
	}
	return out, nil
}

// PageTrendsCHArm adapts PageTrendsCH to database.PageTrendsCHArm, each call bounded by timeout.
func (c *Client) PageTrendsCHArm(timeout time.Duration) database.PageTrendsCHArm {
	return func(ctx context.Context, siteID string, paths []string, from, to time.Time) ([]database.PageDailyPoint, error) {
		cctx, cancel := context.WithTimeout(ctx, timeout)
		defer cancel()
		return c.PageTrendsCH(cctx, siteID, paths, from, to)
	}
}

// PageDecaySiteCH reads one site's decay window [from, to] in three statements: the candidates
// (database.PageDailyCHDecayCandidatesSQL), the site's days (…SiteDaysSQL) and every candidate's
// series at once (…SeriesSQL).
func (c *Client) PageDecaySiteCH(ctx context.Context, siteID string, from, to pagedecay.Day, limit int) (out *database.PageDecaySite, err error) {
	defer func() { c.recordQueryAvailability(err) }()
	if limit < 0 {
		limit = 0
	}
	query := func(stmt string, args ...any) (*sql.Rows, context.CancelFunc, error) {
		driverCtx, cancel := clampedExecutionCtx(ctx)
		settingsCtx := withQuerySettings(driverCtx, c.maxQueryMemoryBytes, c.maxQueryThreads)
		if secs := chMaxExecutionTimeSeconds(ctx); secs > 0 {
			stmt = appendMaxExecutionTime(stmt, secs)
		}
		rows, qerr := c.db.QueryContext(settingsCtx, stmt, args...)
		if qerr != nil {
			cancel()
			return nil, nil, qerr
		}
		return rows, cancel, nil
	}
	window := []any{
		clickhouse.Named("site_id", siteID),
		clickhouse.Named("from", string(from)),
		clickhouse.Named("to", string(to)),
	}
	out = &database.PageDecaySite{From: from, To: to, Series: map[string][]pagedecay.DayCount{}}

	rows, cancel, qerr := query(database.PageDailyCHDecayCandidatesSQL, append(window, clickhouse.Named("candidates_n", uint32(limit)))...)
	if qerr != nil {
		err = fmt.Errorf("chdash: page decay candidates: %w", qerr)
		return nil, err
	}
	for rows.Next() {
		var p string
		if serr := rows.Scan(&p); serr != nil {
			rows.Close()
			cancel()
			err = fmt.Errorf("chdash: page decay candidates: scan: %w", serr)
			return nil, err
		}
		out.Candidates = append(out.Candidates, p)
	}
	rerr := rows.Err()
	rows.Close()
	cancel()
	if rerr != nil {
		err = fmt.Errorf("chdash: page decay candidates: %w", rerr)
		return nil, err
	}

	rows, cancel, qerr = query(database.PageDailyCHDecaySiteDaysSQL, window...)
	if qerr != nil {
		err = fmt.Errorf("chdash: page decay site days: %w", qerr)
		return nil, err
	}
	for rows.Next() {
		var d time.Time
		if serr := rows.Scan(&d); serr != nil {
			rows.Close()
			cancel()
			err = fmt.Errorf("chdash: page decay site days: scan: %w", serr)
			return nil, err
		}
		out.SiteDays = append(out.SiteDays, pagedecay.Day(utcCivilDate(d).Format("2006-01-02")))
	}
	rerr = rows.Err()
	rows.Close()
	cancel()
	if rerr != nil {
		err = fmt.Errorf("chdash: page decay site days: %w", rerr)
		return nil, err
	}

	if len(out.Candidates) == 0 {
		return out, nil
	}
	rows, cancel, qerr = query(database.PageDailyCHDecaySeriesSQL, append(window, clickhouse.Named("paths", out.Candidates))...)
	if qerr != nil {
		err = fmt.Errorf("chdash: page decay series: %w", qerr)
		return nil, err
	}
	defer cancel()
	defer rows.Close()
	for _, p := range out.Candidates {
		out.Series[p] = []pagedecay.DayCount{}
	}
	for rows.Next() {
		var (
			p  string
			d  time.Time
			pv int64
		)
		if serr := rows.Scan(&p, &d, &pv); serr != nil {
			err = fmt.Errorf("chdash: page decay series: scan: %w", serr)
			return nil, err
		}
		out.Series[p] = append(out.Series[p], pagedecay.DayCount{Day: pagedecay.Day(utcCivilDate(d).Format("2006-01-02")), Pageviews: float64(pv)})
	}
	if rerr := rows.Err(); rerr != nil {
		err = fmt.Errorf("chdash: page decay series: %w", rerr)
		return nil, err
	}
	return out, nil
}

// PageDecayCHArm adapts PageDecaySiteCH to database.PageDecayCHArm, each call bounded by timeout.
func (c *Client) PageDecayCHArm(timeout time.Duration) database.PageDecayCHArm {
	return func(ctx context.Context, siteID string, from, to pagedecay.Day, limit int) (*database.PageDecaySite, error) {
		cctx, cancel := context.WithTimeout(ctx, timeout)
		defer cancel()
		return c.PageDecaySiteCH(cctx, siteID, from, to, limit)
	}
}

// utcCivilDate is a scanned Date as the UTC midnight of its calendar day, whatever location the
// driver attached to it.
func utcCivilDate(t time.Time) time.Time {
	y, m, d := t.Date()
	return time.Date(y, m, d, 0, 0, 0, 0, time.UTC)
}

// PageDailyStoredCH reads one site-local day's stored pageviews from pulse.page_daily
// (database.PageDailyCHDaySumSQL) for the drift check: their sum over the day's live paths, and
// whether the day holds any row. Like the two readers above it waits for no CDC watermark.
func (c *Client) PageDailyStoredCH(ctx context.Context, siteID string, day time.Time) (pageviews int64, ok bool, err error) {
	defer func() { c.recordQueryAvailability(err) }()
	driverCtx, cancel := clampedExecutionCtx(ctx)
	defer cancel()
	settingsCtx := withQuerySettings(driverCtx, c.maxQueryMemoryBytes, c.maxQueryThreads)
	q := database.PageDailyCHDaySumSQL
	if secs := chMaxExecutionTimeSeconds(ctx); secs > 0 {
		q = appendMaxExecutionTime(q, secs)
	}
	var paths uint64
	// * The date goes as YYYY-MM-DD text: the native driver renders a time.Time parameter as epoch
	// * seconds, which a {date:Date} parameter refuses (code 457, measured on 25.8.33.6).
	if qerr := c.db.QueryRowContext(settingsCtx, q,
		clickhouse.Named("site_id", siteID),
		clickhouse.Named("date", utcCivilDate(day).Format("2006-01-02")),
	).Scan(&pageviews, &paths); qerr != nil {
		err = fmt.Errorf("chdash: page_daily stored day: %w", qerr)
		return 0, false, err
	}
	return pageviews, paths > 0, nil
}

// PageDailyStoredCHArm adapts PageDailyStoredCH to database.PageDailyStoredCHArm, each call bounded
// by timeout.
func (c *Client) PageDailyStoredCHArm(timeout time.Duration) database.PageDailyStoredCHArm {
	return func(ctx context.Context, siteID string, day time.Time) (int64, bool, error) {
		cctx, cancel := context.WithTimeout(ctx, timeout)
		defer cancel()
		return c.PageDailyStoredCH(cctx, siteID, day)
	}
}
