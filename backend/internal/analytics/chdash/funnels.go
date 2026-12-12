package chdash

import (
	"context"
	"fmt"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2"

	"github.com/ciphera/pulse-backend/internal/analytics/chfilter"
	"github.com/ciphera/pulse-backend/internal/database"
)

// FunnelDayStatsCH is the per-day funnel primitive on ClickHouse (PULSE-236 Track D): one
// site-local day's per-step reach and raw transition samples, exactly what
// database.queryFunnelDayStats returns from Postgres (database.FunnelDayCHSQL's own comment has
// the definitions). filterWhere/filterArgs are the compiled dashboard filter's row predicate
// ("" / nil unfiltered); visitsWhere/visitsArgs the funnel's own visits compiled the same way (a
// second whole-visit filter, database.PageFilters.FunnelVisits). Guarded like every raw ClickHouse read: the row guard over the scanned
// window (which also waits for the CDC watermark to pass snapshotAt), the per-query memory/thread
// settings and the execution clamp.
func (c *Client) FunnelDayStatsCH(ctx context.Context, siteID string, steps []database.FunnelStep, dayStart, dayEnd time.Time, filterWhere string, filterArgs []any, visitsWhere string, visitsArgs []any, events []database.EventCondition, snapshotAt time.Time, watermarkBudget time.Duration) (res *database.FunnelDayRollup, err error) {
	defer func() { c.recordQueryAvailability(err) }()
	n := len(steps)
	if n == 0 {
		return &database.FunnelDayRollup{}, nil
	}
	if err = c.checkRowGuard(ctx, siteID, dayStart, dayEnd.Add(26*time.Hour), snapshotAt, watermarkBudget); err != nil {
		return nil, err
	}
	return c.funnelDayStatsCHQuery(ctx, siteID, steps, dayStart, dayEnd, filterWhere, filterArgs, visitsWhere, visitsArgs, events)
}

// FunnelDayStatsCHExact is FunnelDayStatsCH for the funnels rollup writer (PULSE-333 phase 2,
// internal/aggregator's writeOneFunnelDay via database.QueryFunnelDayStatsTx /
// database.FunnelDailyCHArm): the IDENTICAL statement (database.FunnelDayCHSQL), never filtered by
// a page (funnel_daily is built without page filters — QueryFunnelDayStatsTx's own contract) and
// counted on the funnel's own visits when it has some (migration 291: they are what the funnel is), but
// waiting for the CDC watermark to reach snapshotAt EXACTLY (WaitForWatermarkExact) rather than
// FunnelDayStatsCH's tolerant row-guard wait — the writer's conviction self-heal depends on it,
// the same reasoning PageDailyDayCH's own doc comment gives. It also skips the interactive
// row-count guard entirely: like PageDailyDayCH's background whole-day read, a single
// site-local day's funnel-matching population is bounded the same way regardless of how many
// rows the site's events table holds overall, so there is no per-request budget to protect here.
func (c *Client) FunnelDayStatsCHExact(ctx context.Context, siteID string, steps []database.FunnelStep, visits []database.DimensionFilter, dayStart, dayEnd, snapshotAt time.Time, watermarkBudget time.Duration) (res *database.FunnelDayRollup, err error) {
	defer func() { c.recordQueryAvailability(err) }()
	n := len(steps)
	if n == 0 {
		return &database.FunnelDayRollup{}, nil
	}
	vWhere, vArgs, err := compileFunnelVisits(visits)
	if err != nil {
		return nil, err
	}
	if err = c.WaitForWatermarkExact(ctx, snapshotAt, watermarkBudget); err != nil {
		return nil, err
	}
	return c.funnelDayStatsCHQuery(ctx, siteID, steps, dayStart, dayEnd, "", nil, vWhere, vArgs, nil)
}

// compileFunnelVisits compiles a funnel's own visits (database.PageFilters.FunnelVisits) with the dashboard's own
// filter compiler, every condition to hold: "" / nil for a funnel that counts every visit.
func compileFunnelVisits(visits []database.DimensionFilter) (string, []any, error) {
	if len(visits) == 0 {
		return "", nil, nil
	}
	w, a, _, err := chfilter.CompileMatch(visits, "", false)
	if err != nil {
		return "", nil, fmt.Errorf("chdash: funnel visits: %w", err)
	}
	return w, a, nil
}

// funnelDayStatsCHQuery is the statement execution shared by FunnelDayStatsCH (tolerant wait, row
// guard, optional filters) and FunnelDayStatsCHExact (exact wait, no row guard, never filtered) —
// everything that comes AFTER each caller's own watermark wait, so the two can never drift into
// two different statements for "the same day's funnel stats" by accident.
func (c *Client) funnelDayStatsCHQuery(ctx context.Context, siteID string, steps []database.FunnelStep, dayStart, dayEnd time.Time, filterWhere string, filterArgs []any, visitsWhere string, visitsArgs []any, events []database.EventCondition) (*database.FunnelDayRollup, error) {
	n := len(steps)
	// The dimension filter keeps whole visits (the statement wraps it, database.FunnelDayCHSQL), and so do the
	// funnel's own visits, in a filter of their own (placeholders wv…); the event conditions keep whole
	// visitor-days already, so they go in beside them, not inside.
	whereSQL, whereNamed := bindFilterPlaceholders(filterWhere, filterArgs, "wf")
	visitsSQL, visitsNamed := bindFilterPlaceholders(visitsWhere, visitsArgs, "wv")
	whereNamed = append(whereNamed, visitsNamed...)
	// The page's event conditions over the statement's own window (entries in the day, later steps up to
	// 26 h past it): a session in the scan qualifies by what it did inside the window it is read over.
	condSQL, whereNamed := appendEventConditions("", whereNamed, events, siteID, dayStart, dayEnd.Add(26*time.Hour-time.Microsecond))
	q, params := database.FunnelDayCHSQL(steps, whereSQL, visitsSQL, condSQL)
	args := append([]any{
		clickhouse.Named("site_id", siteID),
		clickhouse.Named("day_start", dayStart.UTC()),
		clickhouse.Named("day_end", dayEnd.UTC()),
	}, whereNamed...)
	for k, v := range params {
		args = append(args, clickhouse.Named(k, v))
	}

	driverCtx, cancel := clampedExecutionCtx(ctx)
	defer cancel()
	settingsCtx := withQuerySettings(driverCtx, c.maxQueryMemoryBytes, c.maxQueryThreads)
	if secs := chMaxExecutionTimeSeconds(ctx); secs > 0 {
		q = appendMaxExecutionTime(q, secs)
	}

	reached := make([]uint64, n)
	prev := make([][]float64, n)
	entry := make([][]float64, n)
	scan := make([]any, 0, n+2*(n-1))
	for i := range reached {
		scan = append(scan, &reached[i])
	}
	for i := 1; i < n; i++ {
		scan = append(scan, &prev[i], &entry[i])
	}
	if err := c.db.QueryRowContext(settingsCtx, q, args...).Scan(scan...); err != nil {
		return nil, fmt.Errorf("chdash: funnel day stats: %w", err)
	}
	out := &database.FunnelDayRollup{Reached: make([]int, n), FromPrevTimes: prev, FromEntryTimes: entry}
	for i, r := range reached {
		out.Reached[i] = int(r)
	}
	// Match the Postgres shape: index 0 (the entry step) carries no samples; a reached step with
	// no samples is an empty slice, never nil.
	out.FromPrevTimes[0], out.FromEntryTimes[0] = nil, nil
	for i := 1; i < n; i++ {
		if out.FromPrevTimes[i] == nil {
			out.FromPrevTimes[i] = []float64{}
		}
		if out.FromEntryTimes[i] == nil {
			out.FromEntryTimes[i] = []float64{}
		}
	}
	return out, nil
}

// FunnelExitPagesCH is getExitPagesForStep on ClickHouse (database.FunnelExitPagesCHSQL): the top
// 10 exit pages of sessions that matched step stepIdx+1 but not stepIdx+2. Guarded like
// FunnelDayStatsCH; the row guard covers [from, to + 1 h], the widest window it reads.
func (c *Client) FunnelExitPagesCH(ctx context.Context, siteID string, steps []database.FunnelStep, from, to time.Time, stepIdx int, filterWhere string, filterArgs []any, visitsWhere string, visitsArgs []any, events []database.EventCondition, snapshotAt time.Time, watermarkBudget time.Duration) (pages []database.ExitPage, err error) {
	defer func() { c.recordQueryAvailability(err) }()
	if err = c.checkRowGuard(ctx, siteID, from, to.Add(time.Hour), snapshotAt, watermarkBudget); err != nil {
		return nil, err
	}
	whereSQL, whereNamed := bindFilterPlaceholders(filterWhere, filterArgs, "wf")
	visitsSQL, visitsNamed := bindFilterPlaceholders(visitsWhere, visitsArgs, "wv")
	whereNamed = append(whereNamed, visitsNamed...)
	condSQL, whereNamed := appendEventConditions("", whereNamed, events, siteID, from, to.Add(time.Hour))
	q, params := database.FunnelExitPagesCHSQL(steps, stepIdx, whereSQL, visitsSQL, condSQL)
	args := append([]any{
		clickhouse.Named("site_id", siteID),
		clickhouse.Named("from", from.UTC()),
		clickhouse.Named("to", to.UTC()),
	}, whereNamed...)
	for k, v := range params {
		args = append(args, clickhouse.Named(k, v))
	}
	driverCtx, cancel := clampedExecutionCtx(ctx)
	defer cancel()
	settingsCtx := withQuerySettings(driverCtx, c.maxQueryMemoryBytes, c.maxQueryThreads)
	if secs := chMaxExecutionTimeSeconds(ctx); secs > 0 {
		q = appendMaxExecutionTime(q, secs)
	}
	rows, qerr := c.db.QueryContext(settingsCtx, q, args...)
	if qerr != nil {
		err = fmt.Errorf("chdash: funnel exit pages: %w", qerr)
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var ep database.ExitPage
		var n int64
		if err = rows.Scan(&ep.Path, &n); err != nil {
			return nil, fmt.Errorf("chdash: funnel exit pages scan: %w", err)
		}
		ep.Visitors = int(n)
		pages = append(pages, ep)
	}
	if err = rows.Err(); err != nil {
		return nil, fmt.Errorf("chdash: funnel exit pages rows: %w", err)
	}
	return pages, nil
}

// FunnelBreakdownCH is GetFunnelBreakdown's statement on ClickHouse (database.FunnelBreakdownCHSQL):
// per entry-dimension value, entrants and the sessions reaching targetStep, every value a row,
// top 20. Entries in [from, to] (to + 1 µs as the exclusive bound), later steps up to 26 h past it.
func (c *Client) FunnelBreakdownCH(ctx context.Context, siteID string, steps []database.FunnelStep, targetStep int, dimension string, from, to time.Time, filterWhere string, filterArgs []any, visitsWhere string, visitsArgs []any, events []database.EventCondition, snapshotAt time.Time, watermarkBudget time.Duration) (entries []database.FunnelBreakdownEntry, err error) {
	defer func() { c.recordQueryAvailability(err) }()
	dimExpr, ok := database.FunnelBreakdownCHDimExpr(dimension)
	if !ok {
		return nil, fmt.Errorf("chdash: funnel breakdown: unknown dimension %q", dimension)
	}
	dayEnd := to.Add(time.Microsecond)
	if err = c.checkRowGuard(ctx, siteID, from, dayEnd.Add(26*time.Hour), snapshotAt, watermarkBudget); err != nil {
		return nil, err
	}
	whereSQL, whereNamed := bindFilterPlaceholders(filterWhere, filterArgs, "wf")
	visitsSQL, visitsNamed := bindFilterPlaceholders(visitsWhere, visitsArgs, "wv")
	whereNamed = append(whereNamed, visitsNamed...)
	condSQL, whereNamed := appendEventConditions("", whereNamed, events, siteID, from, dayEnd.Add(26*time.Hour-time.Microsecond))
	q, params := database.FunnelBreakdownCHSQL(steps, targetStep, dimExpr, whereSQL, visitsSQL, condSQL)
	args := append([]any{
		clickhouse.Named("site_id", siteID),
		clickhouse.Named("day_start", from.UTC()),
		clickhouse.Named("day_end", dayEnd.UTC()),
	}, whereNamed...)
	for k, v := range params {
		args = append(args, clickhouse.Named(k, v))
	}
	driverCtx, cancel := clampedExecutionCtx(ctx)
	defer cancel()
	settingsCtx := withQuerySettings(driverCtx, c.maxQueryMemoryBytes, c.maxQueryThreads)
	if secs := chMaxExecutionTimeSeconds(ctx); secs > 0 {
		q = appendMaxExecutionTime(q, secs)
	}
	rows, qerr := c.db.QueryContext(settingsCtx, q, args...)
	if qerr != nil {
		err = fmt.Errorf("chdash: funnel breakdown: %w", qerr)
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var e database.FunnelBreakdownEntry
		var v, en int64
		var conv float64
		if err = rows.Scan(&e.Value, &v, &en, &conv); err != nil {
			return nil, fmt.Errorf("chdash: funnel breakdown scan: %w", err)
		}
		vi := int(v)
		e.Visitors, e.Entrants, e.Conversion = &vi, int(en), &conv
		entries = append(entries, e)
	}
	if err = rows.Err(); err != nil {
		return nil, fmt.Errorf("chdash: funnel breakdown rows: %w", err)
	}
	return entries, nil
}

// FunnelTrendsCH is GetFunnelTrends' raw statement on ClickHouse (database.FunnelTrendsCHSQL): per
// site-local entry date in tz, entered and completed counts, for entries in [from, to] (to + 1 µs
// as the exclusive bound), later steps up to 26 h past it.
func (c *Client) FunnelTrendsCH(ctx context.Context, siteID string, steps []database.FunnelStep, from, to time.Time, tz string, filterWhere string, filterArgs []any, visitsWhere string, visitsArgs []any, events []database.EventCondition, snapshotAt time.Time, watermarkBudget time.Duration) (out []database.FunnelTrendDay, err error) {
	defer func() { c.recordQueryAvailability(err) }()
	dayEnd := to.Add(time.Microsecond)
	if err = c.checkRowGuard(ctx, siteID, from, dayEnd.Add(26*time.Hour), snapshotAt, watermarkBudget); err != nil {
		return nil, err
	}
	whereSQL, whereNamed := bindFilterPlaceholders(filterWhere, filterArgs, "wf")
	visitsSQL, visitsNamed := bindFilterPlaceholders(visitsWhere, visitsArgs, "wv")
	whereNamed = append(whereNamed, visitsNamed...)
	condSQL, whereNamed := appendEventConditions("", whereNamed, events, siteID, from, dayEnd.Add(26*time.Hour-time.Microsecond))
	q, params := database.FunnelTrendsCHSQL(steps, whereSQL, visitsSQL, condSQL)
	args := append([]any{
		clickhouse.Named("site_id", siteID),
		clickhouse.Named("day_start", from.UTC()),
		clickhouse.Named("day_end", dayEnd.UTC()),
		clickhouse.Named("tz", tz),
	}, whereNamed...)
	for k, v := range params {
		args = append(args, clickhouse.Named(k, v))
	}
	driverCtx, cancel := clampedExecutionCtx(ctx)
	defer cancel()
	settingsCtx := withQuerySettings(driverCtx, c.maxQueryMemoryBytes, c.maxQueryThreads)
	if secs := chMaxExecutionTimeSeconds(ctx); secs > 0 {
		q = appendMaxExecutionTime(q, secs)
	}
	rows, qerr := c.db.QueryContext(settingsCtx, q, args...)
	if qerr != nil {
		err = fmt.Errorf("chdash: funnel trends: %w", qerr)
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var day string
		var en, co int64
		if err = rows.Scan(&day, &en, &co); err != nil {
			return nil, fmt.Errorf("chdash: funnel trends scan: %w", err)
		}
		d, perr := time.Parse("2006-01-02", day)
		if perr != nil {
			err = fmt.Errorf("chdash: funnel trends: day %q: %w", day, perr)
			return nil, err
		}
		out = append(out, database.FunnelTrendDay{Day: d, Entered: int(en), Completed: int(co)})
	}
	if err = rows.Err(); err != nil {
		return nil, fmt.Errorf("chdash: funnel trends rows: %w", err)
	}
	return out, nil
}

// FunnelCHArms returns the database funnel seam's ClickHouse arms on this client (installed by
// cmd/server with database.SetFunnelCHArms). Filters compile through chfilter, the dashboard's
// own compiler — its timezone argument is unused today (chfilter.Compile's own doc), so none is
// threaded through. timeout bounds each call; watermarkBudget is the dashboard engine's.
func (c *Client) FunnelCHArms(timeout, watermarkBudget time.Duration) *database.FunnelCHArms {
	return &database.FunnelCHArms{
		DayStats: func(ctx context.Context, siteID string, steps []database.FunnelStep, dayStart, dayEnd time.Time, pf database.PageFilters) (*database.FunnelDayRollup, error) {
			var where string
			var args []any
			if len(pf.Dimensions) > 0 {
				w, a, _, err := chfilter.CompileMatch(pf.Dimensions, "", pf.Any)
				if err != nil {
					return nil, fmt.Errorf("chdash: funnel filters: %w", err)
				}
				where, args = w, a
			}
			vWhere, vArgs, err := compileFunnelVisits(pf.FunnelVisits)
			if err != nil {
				return nil, err
			}
			cctx, cancel := context.WithTimeout(ctx, timeout)
			defer cancel()
			return c.FunnelDayStatsCH(cctx, siteID, steps, dayStart, dayEnd, where, args, vWhere, vArgs, pf.Events, database.ReadSnapshotAt(cctx), watermarkBudget)
		},
		ExitPages: func(ctx context.Context, siteID string, steps []database.FunnelStep, from, to time.Time, pf database.PageFilters, stepIdx int) ([]database.ExitPage, error) {
			var where string
			var args []any
			if len(pf.Dimensions) > 0 {
				w, a, _, err := chfilter.CompileMatch(pf.Dimensions, "", pf.Any)
				if err != nil {
					return nil, fmt.Errorf("chdash: funnel filters: %w", err)
				}
				where, args = w, a
			}
			vWhere, vArgs, err := compileFunnelVisits(pf.FunnelVisits)
			if err != nil {
				return nil, err
			}
			cctx, cancel := context.WithTimeout(ctx, timeout)
			defer cancel()
			return c.FunnelExitPagesCH(cctx, siteID, steps, from, to, stepIdx, where, args, vWhere, vArgs, pf.Events, database.ReadSnapshotAt(cctx), watermarkBudget)
		},
		Breakdown: func(ctx context.Context, siteID string, steps []database.FunnelStep, targetStep int, dimension string, from, to time.Time, pf database.PageFilters) ([]database.FunnelBreakdownEntry, error) {
			var where string
			var args []any
			if len(pf.Dimensions) > 0 {
				w, a, _, err := chfilter.CompileMatch(pf.Dimensions, "", pf.Any)
				if err != nil {
					return nil, fmt.Errorf("chdash: funnel filters: %w", err)
				}
				where, args = w, a
			}
			vWhere, vArgs, err := compileFunnelVisits(pf.FunnelVisits)
			if err != nil {
				return nil, err
			}
			cctx, cancel := context.WithTimeout(ctx, timeout)
			defer cancel()
			return c.FunnelBreakdownCH(cctx, siteID, steps, targetStep, dimension, from, to, where, args, vWhere, vArgs, pf.Events, database.ReadSnapshotAt(cctx), watermarkBudget)
		},
		Trends: func(ctx context.Context, siteID string, steps []database.FunnelStep, from, to time.Time, tz string, pf database.PageFilters) ([]database.FunnelTrendDay, error) {
			var where string
			var args []any
			if len(pf.Dimensions) > 0 {
				w, a, _, err := chfilter.CompileMatch(pf.Dimensions, "", pf.Any)
				if err != nil {
					return nil, fmt.Errorf("chdash: funnel filters: %w", err)
				}
				where, args = w, a
			}
			vWhere, vArgs, err := compileFunnelVisits(pf.FunnelVisits)
			if err != nil {
				return nil, err
			}
			cctx, cancel := context.WithTimeout(ctx, timeout)
			defer cancel()
			return c.FunnelTrendsCH(cctx, siteID, steps, from, to, tz, where, args, vWhere, vArgs, pf.Events, database.ReadSnapshotAt(cctx), watermarkBudget)
		},
	}
}

// FunnelCHArmsWithScanGuard is FunnelCHArms with a bound on the scans that cover a long window
// (16-11-2026). A window longer than maxRange (DASHBOARD_CH_MAX_RANGE) runs only when the site's row
// versions in it (RangeRowCount, answered from the primary key in milliseconds) are within scanBudget
// (DASHBOARD_CH_FILTERED_MAX_SCAN_ROWS, the dashboard's own budget for a build over that range); over
// it the arm answers ErrTooManyRows, which the API answers 422 asking for a shorter range. A day-scoped
// call (readFunnelStatsMerged's live days) is never over maxRange, so an unfiltered, day-aligned read
// of any length costs one count of nothing. maxRange <= 0 bounds nothing, as the dashboard's gate
// reads it; scanBudget <= 0 refuses every long window.
func (c *Client) FunnelCHArmsWithScanGuard(timeout, watermarkBudget, maxRange time.Duration, scanBudget int64) *database.FunnelCHArms {
	arms := c.FunnelCHArms(timeout, watermarkBudget)
	guard := func(ctx context.Context, siteID string, from, to time.Time) error {
		if maxRange <= 0 || to.Sub(from) <= maxRange {
			return nil
		}
		if scanBudget <= 0 {
			return fmt.Errorf("%w (a funnel scan over %s, and no scan budget)", ErrTooManyRows, maxRange)
		}
		n, err := c.RangeRowCount(ctx, siteID, from, to)
		if err != nil {
			return err
		}
		if n > scanBudget {
			return fmt.Errorf("%w (%d row versions in a funnel scan's window, scan budget %d)", ErrTooManyRows, n, scanBudget)
		}
		return nil
	}
	dayStats, exitPages, breakdown, trends := arms.DayStats, arms.ExitPages, arms.Breakdown, arms.Trends
	arms.DayStats = func(ctx context.Context, siteID string, steps []database.FunnelStep, dayStart, dayEnd time.Time, pf database.PageFilters) (*database.FunnelDayRollup, error) {
		if err := guard(ctx, siteID, dayStart, dayEnd); err != nil {
			return nil, err
		}
		return dayStats(ctx, siteID, steps, dayStart, dayEnd, pf)
	}
	arms.ExitPages = func(ctx context.Context, siteID string, steps []database.FunnelStep, from, to time.Time, pf database.PageFilters, stepIdx int) ([]database.ExitPage, error) {
		if err := guard(ctx, siteID, from, to); err != nil {
			return nil, err
		}
		return exitPages(ctx, siteID, steps, from, to, pf, stepIdx)
	}
	arms.Breakdown = func(ctx context.Context, siteID string, steps []database.FunnelStep, targetStep int, dimension string, from, to time.Time, pf database.PageFilters) ([]database.FunnelBreakdownEntry, error) {
		if err := guard(ctx, siteID, from, to); err != nil {
			return nil, err
		}
		return breakdown(ctx, siteID, steps, targetStep, dimension, from, to, pf)
	}
	arms.Trends = func(ctx context.Context, siteID string, steps []database.FunnelStep, from, to time.Time, tz string, pf database.PageFilters) ([]database.FunnelTrendDay, error) {
		if err := guard(ctx, siteID, from, to); err != nil {
			return nil, err
		}
		return trends(ctx, siteID, steps, from, to, tz, pf)
	}
	return arms
}

// FunnelDailyCHArm adapts FunnelDayStatsCHExact to database.FunnelDailyCHArm (PULSE-333 phase 2)
// — the funnels rollup writer's own arm, parallel to PageDailyCHArm: a background whole-day read,
// never filtered by a page, counted on the funnel's own visits when it has some (QueryFunnelDayStatsTx's own
// contract), each call bounded by timeout, waiting for
// the watermark EXACTLY rather than FunnelCHArms' tolerant wait.
func (c *Client) FunnelDailyCHArm(timeout, watermarkBudget time.Duration) database.FunnelDailyCHArm {
	return func(ctx context.Context, siteID string, steps []database.FunnelStep, visits []database.DimensionFilter, dayStart, dayEnd, snapshotAt time.Time) (*database.FunnelDayRollup, error) {
		cctx, cancel := context.WithTimeout(ctx, timeout)
		defer cancel()
		return c.FunnelDayStatsCHExact(cctx, siteID, steps, visits, dayStart, dayEnd, snapshotAt, watermarkBudget)
	}
}
