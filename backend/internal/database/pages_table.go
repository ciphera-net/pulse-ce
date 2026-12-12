package database

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"sync"
	"time"
)

// ═══════════════════════════════════════════════════════════════════════════
// 🔴 WHY THIS FILE EXISTS: THE DIMENSION RATES ARE PER-VISIT, AND A PAGES
//    TABLE NEEDS PER-PAGE.
// ═══════════════════════════════════════════════════════════════════════════
//
// dimensionRatesQuery computes bounce_rate and avg_duration from the `visits`
// CTE, for every dimension including page (dimension_rates.go:200-201, and the
// comment at :169 says so outright: "the rates describe those member visits'
// WHOLE-visit behaviour"). That is exactly right for a Country or Browser row —
// "visits from Germany bounced X% and lasted Y" is the question being asked.
//
// On a PAGE row it answers a different question than the column header implies:
//
//   avg_duration = the average length of whole visits that TOUCHED this page
//   bounce_rate  = the share of those visits that had ONE pageview in total
//
// Both differ materially from the identically-named column in GA4, Plausible,
// Rybbit and OpenPanel. Nothing shipped was ever wrong, because ContentStats
// renders visitors + views only and never displayed either field — but a Pages
// table that rendered TopPage.AvgDuration under "Time on page" would ship a
// false label on day one. Design: an internal note §4.
//
// So this file composes the SAME constants at a different grain:
//
//   - time on page   AVG(PageTimeExpr) per path. PageTimeExpr is already the
//                    estate's single definition of seconds spent on ONE
//                    pageview (F16); dimension_rates merely SUMs it to a visit
//                    first. Averaging it per path is the honest per-page number.
//   - bounce rate    ENTRY-SCOPED: of the visits that ENTERED on this page, the
//                    share whose whole visit was one pageview. That is the
//                    GA4/Plausible definition, and it is the one a customer
//                    comparing tools will assume.
//   - pageviews      identical construction to GetTopPages.
//   - visitors       identical construction to GetTopPages — the slice's
//                    COALESCE(MIN(visitor_id), session_id) per (path, session,
//                    visit), counted distinct. The two MUST agree, because the
//                    dashboard card and this table render side by side.
//
// ⚠️ Entries and exits are VISIT-scoped, not session-scoped: a session can hold
// several visits, and the second visit's first page is an entry. Using the
// session's LEAD (as a naive `next_ts IS NULL` exit test does) would count one
// exit per session instead of one per visit, and would disagree with
// GetEntryPages/GetExitPages, which are visit-based.
//
// 🔑 next_ts stays a SESSION-scoped LEAD because PageTimeExpr's contract
// requires it (dimension_rates.go:62-65) — its `gap > 1800` arm is what turns a
// visit boundary into an unmeasured last page. Only seq/len are visit-scoped.
//
// 🔴 ordered_events MUST select BOTH prev_ts and next_ts. The shared constants
// carry an unchecked contract about their input: VisitNumberExpr (via
// VisitMarksCTE) reads `prev_ts` and PageTimeExpr reads `next_ts`, and nothing
// in the type system says so. Omitting the LAG compiles fine and fails at the
// database with `column prev_ts does not exist` — caught here only by dumping
// the generated SQL. TestPagesTableQuerySelectsBothWindowColumns pins it.

// PageTableRow is one row of the Pages surface.
//
// Every rate is a *float64 so "unmeasured" stays NULL through the wire and
// renders as an em dash, never as 0 (F11). A page nobody entered has no entry
// bounce rate; a page whose every pageview predates the engaged-duration
// cutover has no time on page; a page on a site with no scroll beacons has no
// scroll depth. None of those is a zero, and all three occur in production.
type PageTableRow struct {
	Path      string `json:"path"`
	Pageviews int64  `json:"pageviews"`
	Visitors  int64  `json:"visitors"`
	Entries   int64  `json:"entries"`
	Exits     int64  `json:"exits"`
	// ExitRate is exits / pageviews * 100. Always measurable when pageviews > 0.
	ExitRate *float64 `json:"exit_rate"`
	// AvgTimeOnPage is seconds, AVG(PageTimeExpr). NULL where no pageview of
	// this page carried a measurement.
	AvgTimeOnPage *float64 `json:"avg_time_on_page"`
	// EntryBounceRate is the share of visits ENTERING here that were one page.
	// NULL where nobody entered on this page — which is common and is not 0%.
	EntryBounceRate *float64 `json:"entry_bounce_rate"`
	// AvgScrollDepth is percent. NULL where the tracker sent no scroll beacon.
	AvgScrollDepth *float64 `json:"avg_scroll_depth"`
	// Trend is daily pageviews across the selected range, oldest first, read
	// from page_daily. Empty when the range predates the rollup.
	Trend []int64 `json:"trend"`
	// Delta is percent change of this range's pageviews against the immediately
	// preceding range of equal length. NULL when the prior window holds nothing
	// to compare against — never 0, which would read as "flat".
	Delta *float64 `json:"delta"`
	// Hours is pageviews by site-local hour of day (index 0 is 00:00–01:00), summing to
	// Pageviews. Set only when the request asked for it (include=hours) on a one-day range
	// (AttachPageHours); absent from the JSON otherwise.
	Hours []int64 `json:"hours,omitempty"`
}

// pageDailyRecord is one (path, day, pageviews) row of the rollup.
type pageDailyRecord struct {
	Path      string
	Day       time.Time
	Pageviews int64
}

// * assemblePageTrends is the pure half of AttachPageTrends: it turns rollup rows
// * into each page's daily series and its change against the preceding window.
// * Split out so the NULL rules can be tested without a database, because they are
// * the part that is easy to get quietly wrong.
// *
// * 🔴 Delta stays nil in two distinct cases that both mean "cannot compare":
// * the prior window held no rows for this path, and the prior window summed to
// * zero. Neither is 0% — a page that did not exist last week has not been flat,
// * and rendering 0% would say it had.
func assemblePageTrends(rows []*PageTableRow, recs []pageDailyRecord, start time.Time, days int) {
	byPath := make(map[string]*PageTableRow, len(rows))
	for _, r := range rows {
		byPath[r.Path] = r
	}
	current := make(map[string][]int64, len(rows))
	prevTotal := make(map[string]int64, len(rows))
	prevSeen := make(map[string]bool, len(rows))

	for _, rec := range recs {
		if _, want := byPath[rec.Path]; !want {
			continue
		}
		day := rec.Day.Truncate(24 * time.Hour)
		if day.Before(start) {
			prevTotal[rec.Path] += rec.Pageviews
			prevSeen[rec.Path] = true
			continue
		}
		series, ok := current[rec.Path]
		if !ok {
			series = make([]int64, days)
			current[rec.Path] = series
		}
		idx := int(day.Sub(start).Hours() / 24)
		if idx >= 0 && idx < days {
			series[idx] += rec.Pageviews
		}
	}

	for path, row := range byPath {
		if series, ok := current[path]; ok {
			row.Trend = series
		}
		if !prevSeen[path] || prevTotal[path] == 0 {
			continue
		}
		var cur int64
		for _, v := range current[path] {
			cur += v
		}
		d := (float64(cur) - float64(prevTotal[path])) / float64(prevTotal[path]) * 100
		row.Delta = &d
	}
}

// * GetPagesTable returns the enriched per-page rows for the Pages surface, from raw events (the
// * dimension_daily arm unfiltered requests used to take for confirmed closed days was retired with
// * the dashboard rollups, PUL-17 Phase 2; CH_READ_PAGES_TABLE serves the surface from ClickHouse).
// *
// * The trend and delta still come from a SEPARATE read of page_daily (site-local days, and the
// * only source that survives this site's own raw-events retention) — joining a daily rollup into a
// * per-page aggregate would force one of them to adopt the other's grain.
func (c *Client) GetPagesTable(ctx context.Context, siteID string, startDate, endDate time.Time, limit int, filters []DimensionFilter) ([]*PageTableRow, error) {
	ctx, cancel := withTimeout(ctx, MediumQueryTimeout)
	defer cancel()

	filterClause, filterArgs := BuildFilterClause(filters, 5)

	query := pagesTableQueryFor(filterClause)

	args := append([]interface{}{siteID, startDate, endDate, limit}, filterArgs...)
	rows, err := c.getDB().QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("get pages table: %w", err)
	}
	defer rows.Close()
	return scanPageTableRows(rows)
}

// * pagesTableQueryFor builds the per-page SQL. Split out from GetPagesTable so a
// * test can assert on the SQL itself — in particular that it composes the shared
// * PageTimeExpr rather than restating a duration rule of its own (F16).
// *
// * The base predicate is inlined rather than composed so the conviction-filter
// * lint can SEE it, exactly as dimensionRatesQuery does.
func pagesTableQueryFor(filterClause string) string {
	return fmt.Sprintf(`
		WITH ordered_events AS (
			SELECT id, session_id, visitor_id, path, timestamp, duration, visible_duration,
				engaged_duration, scroll_depth,
				LAG(timestamp)  OVER (PARTITION BY session_id ORDER BY timestamp, id) as prev_ts,
				LEAD(timestamp) OVER (PARTITION BY session_id ORDER BY timestamp, id) as next_ts
			FROM events
			WHERE site_id = $1 AND excluded = false AND cerberus_verdict_id IS NULL`+HeldSessionsExcludedPG("events.")+`
				AND event_name = 'pageview' AND timestamp >= $2 AND timestamp <= $3%s
		),
		%s,
		marked AS (
			SELECT *,
				ROW_NUMBER() OVER (PARTITION BY session_id, visit_no ORDER BY timestamp, id) as seq_in_visit,
				COUNT(*)     OVER (PARTITION BY session_id, visit_no)                    as visit_len,
				(%s) as page_time
			FROM visit_marks
		),
		slice AS (
			SELECT path, session_id, visit_no,
				COALESCE(MIN(visitor_id), session_id) as vkey,
				COUNT(*) as slice_pageviews
			FROM visit_marks
			GROUP BY path, session_id, visit_no
		),
		vis AS (
			SELECT path, COUNT(DISTINCT vkey) as visitors, SUM(slice_pageviews)::bigint as pageviews
			FROM slice GROUP BY path
		),
		per_page AS (
			SELECT path,
				COUNT(*) FILTER (WHERE seq_in_visit = 1)             as entries,
				COUNT(*) FILTER (WHERE seq_in_visit = visit_len)     as exits,
				AVG(page_time)                                        as avg_time_on_page,
				AVG(scroll_depth) FILTER (WHERE scroll_depth IS NOT NULL) as avg_scroll_depth,
				(COUNT(*) FILTER (WHERE seq_in_visit = 1 AND visit_len = 1))::float
					/ NULLIF(COUNT(*) FILTER (WHERE seq_in_visit = 1), 0) * 100 as entry_bounce_rate
			FROM marked GROUP BY path
		)
		SELECT v.path, v.pageviews, v.visitors, p.entries, p.exits,
			p.exits::float / NULLIF(v.pageviews, 0) * 100 as exit_rate,
			p.avg_time_on_page, p.entry_bounce_rate, p.avg_scroll_depth
		FROM vis v JOIN per_page p USING (path)
		ORDER BY v.pageviews DESC, v.visitors DESC
		LIMIT $4
	`, filterClause, VisitMarksCTE, PageTimeExpr)
}

func scanPageTableRows(rows *sql.Rows) ([]*PageTableRow, error) {
	pages := []*PageTableRow{}
	for rows.Next() {
		var p PageTableRow
		var exitRate, avgTime, bounce, scroll sql.NullFloat64
		if err := rows.Scan(&p.Path, &p.Pageviews, &p.Visitors, &p.Entries, &p.Exits,
			&exitRate, &avgTime, &bounce, &scroll); err != nil {
			return nil, fmt.Errorf("get pages table: scan: %w", err)
		}
		p.ExitRate = nullFloatPtr(exitRate)
		p.AvgTimeOnPage = nullFloatPtr(avgTime)
		p.EntryBounceRate = nullFloatPtr(bounce)
		p.AvgScrollDepth = nullFloatPtr(scroll)
		p.Trend = []int64{}
		pages = append(pages, &p)
	}
	return pages, rows.Err()
}

// * AttachPageTrends fills Trend and Delta on the given rows from page_daily.
// *
// * ⚠️ page_daily.date is the SITE's local calendar day (migration 186), so the
// * caller passes dates already resolved in the site's timezone — never UTC, and
// * never time.Now(). Bucketing these against a UTC day would disagree with every
// * other per-page number in the product, which is the daily_stats landmine one
// * table over.
// *
// * 🔴 THE RANGE'S DAYS ARE READ OFF ITS OWN CLOCK (pageTrendDay), NEVER Truncate(24h). Until
// * 09-10-2026 this did `startDate.Truncate(24 * time.Hour)`, which rounds the INSTANT to a UTC
// * midnight: for a site east of UTC the local midnight 2026-10-01 00:00+04:00 is 2026-09-30T20:00Z
// * and truncates to 30-09, so the trend gained a leading day from BEFORE the range and the delta
// * compared windows shifted by a day; for a site west of UTC the end (23:59 local) is already the
// * next UTC day, so the trend gained a trailing day AFTER it. Every production site holding
// * page_daily rows is east of UTC (measured 09-10-2026), so every trend shown carried the leading
// * day. Same mistake utils_extra.go's parseDateRange documents ("Local midnight must be
// * CONSTRUCTED, never Truncate(24h)"). TestPageTrendsCHEquivalenceAcrossDSTAndGaps pins it.
// *
// * 🔑 Delta compares this range against the immediately preceding range of EQUAL
// * length. A NULL delta means the prior window holds no pageviews for that path
// * at all — a page that did not exist yet, or a range that predates the rollup.
// * It is rendered as an em dash; returning 0 would claim the page was flat.
// *
// * The rollup's rows come from ClickHouse (pageTrendPoints): page_daily has no other store.
func (c *Client) AttachPageTrends(ctx context.Context, siteID string, rows []*PageTableRow, startDate, endDate time.Time) error {
	if len(rows) == 0 {
		return nil
	}
	ctx, cancel := withTimeout(ctx, MediumQueryTimeout)
	defer cancel()

	start := pageTrendDay(startDate)
	end := pageTrendDay(endDate)
	days := int(end.Sub(start).Hours()/24) + 1
	if days < 1 {
		days = 1
	}
	prevStart := start.AddDate(0, 0, -days)

	paths := make([]string, 0, len(rows))
	for _, r := range rows {
		paths = append(paths, r.Path)
	}

	pts, err := c.pageTrendPoints(ctx, siteID, paths, prevStart, end)
	if err != nil {
		return fmt.Errorf("attach page trends: %w", err)
	}
	recs := make([]pageDailyRecord, len(pts))
	for i, p := range pts {
		recs[i] = pageDailyRecord{Path: p.Path, Day: p.Day, Pageviews: p.Pageviews}
	}

	assemblePageTrends(rows, recs, start, days)
	return nil
}

// pageTrendDay is the calendar day t falls on in t's OWN location — the site's, for every range
// the API resolves (parseDateRange, ResolvePeriod and allTimeBounds all build their instants in
// the site's location) — as a UTC midnight, the form a DATE scans to on both engines, so day
// arithmetic between the two is whole 24-hour steps with no DST hour in it.
func pageTrendDay(t time.Time) time.Time {
	y, m, d := t.Date()
	return time.Date(y, m, d, 0, 0, 0, 0, time.UTC)
}

// PageTrendsCHArm reads the rollup's points for paths on [from, to] (UTC-midnight calendar days,
// inclusive) from ClickHouse (database.PageDailyCHTrendSQL). Installed at boot (SetPageTrendsCHArm).
type PageTrendsCHArm func(ctx context.Context, siteID string, paths []string, from, to time.Time) ([]PageDailyPoint, error)

var (
	pageTrendsCHArmMu sync.RWMutex
	pageTrendsCHArm   PageTrendsCHArm
)

// SetPageTrendsCHArm installs the trend's ClickHouse arm (cmd/server at boot). nil uninstalls.
func SetPageTrendsCHArm(a PageTrendsCHArm) {
	pageTrendsCHArmMu.Lock()
	pageTrendsCHArm = a
	pageTrendsCHArmMu.Unlock()
}

func currentPageTrendsCHArm() PageTrendsCHArm {
	pageTrendsCHArmMu.RLock()
	defer pageTrendsCHArmMu.RUnlock()
	return pageTrendsCHArm
}

var errPageTrendsCHUnconfigured = errors.New("page_trends: no ClickHouse arm installed")

// pageTrendPoints is the trend's rollup read: ClickHouse's pulse.page_daily, with ctx tagged
// CHPageTrendsSurface and CH_READ_PAGE_TRENDS on. page_daily has no Postgres copy since the
// Postgres table was retired, so the router's Postgres leaf is an error (ErrPageDailyNotOnPostgres)
// rather than an answer, and cmd/server refuses the surface off while the writer is installed.
// Every request shape is eligible — the rollup holds native traffic only (no imported history, no
// filter applies to it) — so nothing is counted ineligible. Points come back ordered (path, day).
func (c *Client) pageTrendPoints(ctx context.Context, siteID string, paths []string, from, to time.Time) ([]PageDailyPoint, error) {
	return routeRead(ctx,
		func(context.Context) ([]PageDailyPoint, error) { return nil, ErrPageDailyNotOnPostgres },
		func(ctx context.Context) ([]PageDailyPoint, error) {
			arm := currentPageTrendsCHArm()
			if arm == nil {
				return nil, errPageTrendsCHUnconfigured
			}
			pts, err := arm(ctx, siteID, paths, from, to)
			if err != nil {
				return nil, err
			}
			if pts == nil {
				pts = []PageDailyPoint{}
			}
			sortPageDailyPoints(pts)
			return pts, nil
		})
}
