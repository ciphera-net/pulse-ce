package database

import (
	"context"
	"database/sql"
	"fmt"
	"time"
)

// * GetScreenResolutionStats gets screen resolution statistics for a date range
func (c *Client) GetScreenResolutionStats(ctx context.Context, siteID string, startDate, endDate time.Time, limit int, filters []DimensionFilter) ([]*ScreenResolutionStat, error) {
	ctx, cancel := withTimeout(ctx, MediumQueryTimeout)
	defer cancel()
	span, err := c.importedSpan(ctx, siteID, startDate, endDate, filters, "screen_resolution")
	if err != nil {
		return nil, fmt.Errorf("get screen resolution stats: %w", err)
	}

	filterClause, filterArgs := BuildFilterClause(filters, 5)
	screenLive := dimensionRatesSpec{
		selectExprs: `COALESCE(screen_resolution, 'Unknown') as screen_resolution`,
		outCols:     `sl.screen_resolution`,
		nDims:       1,
		rawCols:     `screen_resolution`,
		extraWhere:  filterClause,
		orderBy:     `visitors DESC, pageviews DESC`,
		limit:       `LIMIT $4`,
	}
	screenSide := importedSingleDimension("screen_resolution", "screen_resolution", false)
	var query string
	var args []interface{}
	query, args = dimensionRatesBreakdown(screenLive).query(span, screenSide,
		append([]interface{}{siteID, startDate, endDate, limit}, filterArgs...))
	rows, err := c.getDB().QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("get screen resolution stats: %w", err)
	}
	defer rows.Close()

	var stats []*ScreenResolutionStat
	for rows.Next() {
		var s ScreenResolutionStat
		var bounce, dur sql.NullFloat64
		if err := rows.Scan(append([]any{&s.ScreenResolution, &s.Pageviews, &s.Visitors, &bounce, &dur}, sourcesDest(span, &s.Sources)...)...); err != nil {
			return nil, fmt.Errorf("get screen resolution stats: %w", err)
		}
		s.BounceRate = nullFloatPtr(bounce)
		s.AvgDuration = nullFloatPtr(dur)
		stats = append(stats, &s)
	}

	return stats, rows.Err()
}

// * GetEntryPages gets entry pages (landing pages) for a date range.
// *
// * * Reads the window's pageviews ONCE (PULSE-229): the old shape read them twice — a
// * `qualifying` CTE applying the filter to pick sessions, then an unfiltered JOIN back to
// * `events` to read each qualifying session's whole visit — which forced a Nested Loop
// * re-scanning the window per qualifying session on production (measured: a filtered
// * dashboard call cost 19.8s, GetEntryPages alone 16.7s, on ~325k pageviews/day). The
// * rewrite below computes, per row, whether that row matches the filter, then asks
// * `bool_or(...) OVER (PARTITION BY session_id)` whether ANY row of the session matched —
// * one sequential pass, no join, and the planner has nothing to misestimate the row count
// * of. See BuildFilterPredicate for why bool_or's NULL handling needs no special case.
// *
// * ⚠️ The row's Pageviews field holds VISITS (the COUNT(*) over first_rows), so imported
// * history merges the source's SESSIONS into it (imported_dimensions.visits for
// * entry_page, design §3.4) — never its pageviews.
func (c *Client) GetEntryPages(ctx context.Context, siteID string, startDate, endDate time.Time, limit int, filters []DimensionFilter) ([]*TopPage, error) {
	ctx, cancel := withTimeout(ctx, SlowQueryTimeout)
	defer cancel()
	span, err := c.importedSpan(ctx, siteID, startDate, endDate, filters, "entry_page")
	if err != nil {
		return nil, fmt.Errorf("get entry pages: %w", err)
	}

	filterPredicate, filterArgs := BuildFilterPredicate(filters, 5)
	entryPageSide := importedDimensionSide("entry_page", `value AS path`, `1`, importedVisitsVisitors, ``)
	var query string
	var args []interface{}
	query, args = breakdown{
		native: fmt.Sprintf(`
		WITH base AS (
			-- ONE pass over the window's pageviews (site/range/excluded/convicted predicates
			-- identical to the old qualifying CTE's unfiltered half), carrying per-row
			-- whether THIS row matches every active filter. No ORDER BY inside OVER(): that
			-- would shrink the window frame to a running total and make membership depend on
			-- a row's position instead of its whole session (bool_or needs the WHOLE
			-- partition, which is the default frame when OVER() carries no ORDER BY).
			SELECT id, session_id, visitor_id, timestamp, path,
				bool_or(%s) OVER (PARTITION BY session_id) AS session_qualifies
			FROM events
			WHERE site_id = $1 AND excluded = false AND cerberus_verdict_id IS NULL`+HeldSessionsExcludedPG("events.")+` AND event_name = 'pageview' AND timestamp >= $2 AND timestamp <= $3
		),
		ordered_events AS (
			-- Deliberately unfiltered WITHIN a qualifying session: the filter decided
			-- WHICH sessions count (above), but a visit's boundaries and its true landing
			-- page are still read from the whole session — filtering here would both
			-- mis-cut the 30-minute runs and report the first MATCHING page as the entry
			-- page. session_qualifies is session_id-wide (not per visit_no), so a session
			-- with two visits where only the second matches still reports BOTH visits'
			-- entry pages, exactly as the old session-level qualifying CTE did.
			SELECT id, session_id, visitor_id, timestamp, path,
				LAG(timestamp) OVER (PARTITION BY session_id ORDER BY timestamp, id) as prev_ts
			FROM base
			WHERE session_qualifies
		),
		`+VisitMarksCTE+`,
		keyed AS (
			SELECT *, COALESCE(MIN(visitor_id) OVER (PARTITION BY session_id, visit_no), session_id) as vkey
			FROM visit_marks
		),
		first_rows AS (
			-- D3 (PULSE-224 review, spec §5.3): the trailing ", id ASC" breaks a same-timestamp
			-- tie at the visit's first pageview deterministically -- the same tie-break
			-- VisitBoundaryPredicate (via VisitNumberExpr's own timestamp,id window order) uses
			-- to decide is_first, so this DISTINCT ON always lands on the identical physical row.
			SELECT DISTINCT ON (session_id, visit_no) path, vkey
			FROM keyed
			ORDER BY session_id, visit_no, timestamp ASC, id ASC
		)
		SELECT path, COUNT(*) as visits, COUNT(DISTINCT vkey) as visitors
		FROM first_rows
		GROUP BY path`, filterPredicate),
		keys:    []string{"path"},
		counts:  []string{"visits", "visitors"},
		orderBy: `visits DESC`,
		limit:   `LIMIT $4`,
	}.query(span, entryPageSide, append([]interface{}{siteID, startDate, endDate, limit}, filterArgs...))
	rows, err := c.getDB().QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("get entry pages: %w", err)
	}
	defer rows.Close()

	var pages []*TopPage
	for rows.Next() {
		var page TopPage
		// 🔴 visitors is counted SEPARATELY now and is not the row count. Before the
		// visits split it was correct to mirror them: one row per session meant the
		// two were equal by construction. One row per VISIT is not one row per
		// person, and mirroring it would report three people as nine.
		if err := rows.Scan(append([]any{&page.Path, &page.Pageviews, &page.Visitors}, sourcesDest(span, &page.Sources)...)...); err != nil {
			return nil, fmt.Errorf("get entry pages: %w", err)
		}
		pages = append(pages, &page)
	}

	return pages, rows.Err()
}

// * GetExitPages gets exit pages for a date range.
// * Uses the same single-pass approach as GetEntryPages (PULSE-229) but with DESC ordering
// * to find the last pageview per session.
// *
// * Imported exit pages merge like entry pages, as visits (design §3.5, corrected 26-09-2026) —
// * but only when the import SUPPLIED them: Plausible, Umami and Fathom's API do, GA4 cannot.
// * Like every breakdown, importedSpan hands back no span when the import holds no exit_page row
// * in the clipped range (rule 6), and this card then runs the native query unchanged — the
// * member dashboard, share links, the public API's /breakdown and MCP alike.
func (c *Client) GetExitPages(ctx context.Context, siteID string, startDate, endDate time.Time, limit int, filters []DimensionFilter) ([]*TopPage, error) {
	ctx, cancel := withTimeout(ctx, SlowQueryTimeout)
	defer cancel()
	span, err := c.importedSpan(ctx, siteID, startDate, endDate, filters, "exit_page")
	if err != nil {
		return nil, fmt.Errorf("get exit pages: %w", err)
	}

	filterPredicate, filterArgs := BuildFilterPredicate(filters, 5)
	exitPageSide := importedDimensionSide("exit_page", `value AS path`, `1`, importedVisitsVisitors, ``)
	var query string
	var args []interface{}
	query, args = breakdown{
		native: fmt.Sprintf(`
		WITH base AS (
			-- See GetEntryPages (PULSE-229): one pass, no join. bool_or's default (no
			-- ORDER BY inside OVER()) frame is the whole partition, which is what makes
			-- this session-wide rather than a running total.
			SELECT id, session_id, visitor_id, timestamp, path,
				bool_or(%s) OVER (PARTITION BY session_id) AS session_qualifies
			FROM events
			WHERE site_id = $1 AND excluded = false AND cerberus_verdict_id IS NULL`+HeldSessionsExcludedPG("events.")+` AND event_name = 'pageview' AND timestamp >= $2 AND timestamp <= $3
		),
		ordered_events AS (
			-- See GetEntryPages: unfiltered within a qualifying session so the visit
			-- boundaries and the true final page are read from the whole session.
			SELECT id, session_id, visitor_id, timestamp, path,
				LAG(timestamp) OVER (PARTITION BY session_id ORDER BY timestamp, id) as prev_ts
			FROM base
			WHERE session_qualifies
		),
		`+VisitMarksCTE+`,
		keyed AS (
			SELECT *, COALESCE(MIN(visitor_id) OVER (PARTITION BY session_id, visit_no), session_id) as vkey
			FROM visit_marks
		),
		last_rows AS (
			-- D3 (PULSE-224 review, spec §5.3): the trailing ", id DESC" breaks a same-timestamp
			-- tie at the visit's last pageview deterministically. The Today single pass
			-- identifies a visit's exit row as the one whose forward-looking gap genuinely
			-- looks past the visit (is_last) -- among several rows sharing the visit's final
			-- timestamp, that is the HIGHEST-id one, so this DISTINCT ON must sort id DESC
			-- (not ASC) to land on the identical physical row as the single pass.
			SELECT DISTINCT ON (session_id, visit_no) path, vkey
			FROM keyed
			ORDER BY session_id, visit_no, timestamp DESC, id DESC
		)
		SELECT path, COUNT(*) as visits, COUNT(DISTINCT vkey) as visitors
		FROM last_rows
		GROUP BY path`, filterPredicate),
		keys:    []string{"path"},
		counts:  []string{"visits", "visitors"},
		orderBy: `visits DESC`,
		limit:   `LIMIT $4`,
	}.query(span, exitPageSide, append([]interface{}{siteID, startDate, endDate, limit}, filterArgs...))
	rows, err := c.getDB().QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("get exit pages: %w", err)
	}
	defer rows.Close()

	var pages []*TopPage
	for rows.Next() {
		var page TopPage
		// See GetEntryPages: visitors is a separate DISTINCT count because a row is
		// one VISIT, not one person.
		if err := rows.Scan(append([]any{&page.Path, &page.Pageviews, &page.Visitors}, sourcesDest(span, &page.Sources)...)...); err != nil {
			return nil, fmt.Errorf("get exit pages: %w", err)
		}
		pages = append(pages, &page)
	}

	return pages, rows.Err()
}
