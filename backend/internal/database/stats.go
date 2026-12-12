package database

import (
	"context"
	"database/sql"
	"fmt"
	"time"
)

// * Stats represents aggregated statistics.
// *
// * The four averages are POINTERS, and nil means "not measured", never zero
// * (F11, 18-08-2026). A session whose beacon carried no duration used to enter
// * the average as a hard 0 — 130 of 314 production sessions, dragging a 107s
// * measured average down to a reported 63s — and a range with no sessions
// * reported "0% bounce, 0s duration", indistinguishable from a real zero.
// * Consumers render an em dash for nil; only the keyed /api/public/v1 boundary
// * converts nil back to 0, because that wire shape is a frozen 24-month contract.
type Stats struct {
	Pageviews          int      `json:"pageviews"`
	Visitors           int      `json:"visitors"`
	BounceRate         *float64 `json:"bounce_rate"`
	AvgDuration        *float64 `json:"avg_duration"`
	AvgScrollDepth     *float64 `json:"avg_scroll_depth"`
	AvgVisibleDuration *float64 `json:"avg_visible_duration"`
	// The denominators the two rates are computed FROM, surfaced so the
	// product can show its work ("83% — 256 of 309 visits saw exactly one
	// page") instead of the client multiplying a rate by a total and minting
	// a count the server never produced. Plain counts, not pointers: a
	// no-data range genuinely counted zero single-page visits, which is a
	// measured answer rather than the absence of one.
	BounceVisits           int `json:"bounce_visits"`
	DurationMeasuredVisits int `json:"duration_measured_visits"`
	// Visits is the DENOMINATOR both rates divide by.
	//
	// It became load-bearing with migration 163: before it, Visitors WAS the
	// session count and the worked examples divided by that; now Visitors
	// counts people (monthly dedup) and dividing a visit numerator by it
	// prints a fraction that cannot produce the rate beside it. Phase 2
	// (26-08) renamed it from Sessions and re-keyed it: a visit is a
	// 30-minute-inactivity run, so this is no longer a count of days.
	// Exposure is the same class as the two counts above (a whole-site total
	// already derivable from bounce_visits ÷ bounce_rate), recorded as a
	// decision.
	//
	// ⚠️ Since the imported-history seam (PULSE-83 M3) it is a COUNT, and counts add: on a
	// range that includes imported days it is native visits PLUS the source's sessions, so
	// pages per visit (pageviews ÷ visits) stays true across both instruments. The two
	// rates are never computed over imported visits (ruling D2), so their
	// denominator is MeasuredVisits below — a worked example must divide by that.
	Visits int `json:"visits"`
	// MeasuredVisits is the visits Pulse itself measured: the denominator bounce_rate and
	// the population avg_duration are computed over (D2 — imported days carry no rate).
	// Equal to Visits whenever the range includes no imported day.
	MeasuredVisits int `json:"measured_visits"`
}

// * TopPage represents a top page entry
type TopPage struct {
	Path      string `json:"path"`
	Pageviews int    `json:"pageviews"`
	// Visitors is the number of DISTINCT SESSIONS behind this row.
	//
	// Pageviews are not people: a row with six pageviews can be one visitor
	// reloading, so this is counted apart and never mirrored from Pageviews.
	Visitors int `json:"visitors"`
	// Session-level rates over this row's member sessions — same definitions
	// as the headline stats (see dimension_rates.go; F16: one definition per
	// metric). NULL = unmeasured, never 0 (F11).
	BounceRate  *float64 `json:"bounce_rate"`
	AvgDuration *float64 `json:"avg_duration"`
	// Sources is which instruments the row adds (RowSources, imported.go): its public
	// `instrument`. Never serialised — the dashboard's JSON is unchanged (design §3.5a, M4-d).
	Sources RowSources `json:"-"`
}

// * TopReferrer represents a top referrer entry
type TopReferrer struct {
	Referrer  string `json:"referrer"`
	Pageviews int    `json:"pageviews"`
	// Visitors is the number of DISTINCT SESSIONS behind this row.
	//
	// Pageviews are not people: a row with six pageviews can be one visitor
	// reloading, so this is counted apart and never mirrored from Pageviews.
	Visitors int `json:"visitors"`
	// Session-level rates over this row's member sessions — same definitions
	// as the headline stats (see dimension_rates.go; F16: one definition per
	// metric). NULL = unmeasured, never 0 (F11).
	BounceRate  *float64 `json:"bounce_rate"`
	AvgDuration *float64 `json:"avg_duration"`
	// Sources is which instruments the row adds (RowSources, imported.go): its public
	// `instrument`. Never serialised — the dashboard's JSON is unchanged (design §3.5a, M4-d).
	Sources RowSources `json:"-"`
}

// * CountryStat represents country statistics
type CountryStat struct {
	Country   string `json:"country"`
	Pageviews int    `json:"pageviews"`
	// Visitors is the number of DISTINCT SESSIONS behind this row.
	//
	// Pageviews are not people: a row with six pageviews can be one visitor
	// reloading, so this is counted apart and never mirrored from Pageviews.
	Visitors int `json:"visitors"`
	// Session-level rates over this row's member sessions — same definitions
	// as the headline stats (see dimension_rates.go; F16: one definition per
	// metric). NULL = unmeasured, never 0 (F11).
	BounceRate  *float64 `json:"bounce_rate"`
	AvgDuration *float64 `json:"avg_duration"`
	// Sources is which instruments the row adds (RowSources, imported.go): its public
	// `instrument`. Never serialised — the dashboard's JSON is unchanged (design §3.5a, M4-d).
	Sources RowSources `json:"-"`
}

// * CityStat represents city statistics
type CityStat struct {
	City      string `json:"city"`
	Country   string `json:"country"`
	Pageviews int    `json:"pageviews"`
	// Visitors is the number of DISTINCT SESSIONS behind this row.
	//
	// Pageviews are not people: a row with six pageviews can be one visitor
	// reloading, so this is counted apart and never mirrored from Pageviews.
	Visitors int `json:"visitors"`
	// Session-level rates over this row's member sessions — same definitions
	// as the headline stats (see dimension_rates.go; F16: one definition per
	// metric). NULL = unmeasured, never 0 (F11).
	BounceRate  *float64 `json:"bounce_rate"`
	AvgDuration *float64 `json:"avg_duration"`
	// Sources is which instruments the row adds (RowSources, imported.go): its public
	// `instrument`. Never serialised — the dashboard's JSON is unchanged (design §3.5a, M4-d).
	Sources RowSources `json:"-"`
}

// * RegionStat represents region statistics
type RegionStat struct {
	Region    string `json:"region"`
	Country   string `json:"country"`
	Pageviews int    `json:"pageviews"`
	// Visitors is the number of DISTINCT SESSIONS behind this row.
	//
	// Pageviews are not people: a row with six pageviews can be one visitor
	// reloading, so this is counted apart and never mirrored from Pageviews.
	Visitors int `json:"visitors"`
	// Session-level rates over this row's member sessions — same definitions
	// as the headline stats (see dimension_rates.go; F16: one definition per
	// metric). NULL = unmeasured, never 0 (F11).
	BounceRate  *float64 `json:"bounce_rate"`
	AvgDuration *float64 `json:"avg_duration"`
	// Sources is which instruments the row adds (RowSources, imported.go): its public
	// `instrument`. Never serialised — the dashboard's JSON is unchanged (design §3.5a, M4-d).
	Sources RowSources `json:"-"`
}

// * BrowserStat represents browser statistics
type BrowserStat struct {
	Browser   string `json:"browser"`
	Pageviews int    `json:"pageviews"`
	// Visitors is the number of DISTINCT SESSIONS behind this row.
	//
	// Pageviews are not people: a row with six pageviews can be one visitor
	// reloading, so this is counted apart and never mirrored from Pageviews.
	Visitors int `json:"visitors"`
	// Session-level rates over this row's member sessions — same definitions
	// as the headline stats (see dimension_rates.go; F16: one definition per
	// metric). NULL = unmeasured, never 0 (F11).
	BounceRate  *float64 `json:"bounce_rate"`
	AvgDuration *float64 `json:"avg_duration"`
	// Sources is which instruments the row adds (RowSources, imported.go): its public
	// `instrument`. Never serialised — the dashboard's JSON is unchanged (design §3.5a, M4-d).
	Sources RowSources `json:"-"`
}

// * OSStat represents OS statistics
type OSStat struct {
	OS        string `json:"os"`
	Pageviews int    `json:"pageviews"`
	// Visitors is the number of DISTINCT SESSIONS behind this row.
	//
	// Pageviews are not people: a row with six pageviews can be one visitor
	// reloading, so this is counted apart and never mirrored from Pageviews.
	Visitors int `json:"visitors"`
	// Session-level rates over this row's member sessions — same definitions
	// as the headline stats (see dimension_rates.go; F16: one definition per
	// metric). NULL = unmeasured, never 0 (F11).
	BounceRate  *float64 `json:"bounce_rate"`
	AvgDuration *float64 `json:"avg_duration"`
	// Sources is which instruments the row adds (RowSources, imported.go): its public
	// `instrument`. Never serialised — the dashboard's JSON is unchanged (design §3.5a, M4-d).
	Sources RowSources `json:"-"`
}

// * DeviceStat represents device statistics
type DeviceStat struct {
	Device    string `json:"device"`
	Pageviews int    `json:"pageviews"`
	// Visitors is the number of DISTINCT SESSIONS behind this row.
	//
	// Pageviews are not people: a row with six pageviews can be one visitor
	// reloading, so this is counted apart and never mirrored from Pageviews.
	Visitors int `json:"visitors"`
	// Session-level rates over this row's member sessions — same definitions
	// as the headline stats (see dimension_rates.go; F16: one definition per
	// metric). NULL = unmeasured, never 0 (F11).
	BounceRate  *float64 `json:"bounce_rate"`
	AvgDuration *float64 `json:"avg_duration"`
	// Sources is which instruments the row adds (RowSources, imported.go): its public
	// `instrument`. Never serialised — the dashboard's JSON is unchanged (design §3.5a, M4-d).
	Sources RowSources `json:"-"`
}

// * ScreenResolutionStat represents screen resolution statistics
type ScreenResolutionStat struct {
	ScreenResolution string `json:"screen_resolution"`
	Pageviews        int    `json:"pageviews"`
	// Visitors is the number of DISTINCT SESSIONS behind this row.
	//
	// Pageviews are not people: a row with six pageviews can be one visitor
	// reloading, so this is counted apart and never mirrored from Pageviews.
	Visitors int `json:"visitors"`
	// Session-level rates over this row's member sessions — same definitions
	// as the headline stats (see dimension_rates.go; F16: one definition per
	// metric). NULL = unmeasured, never 0 (F11).
	BounceRate  *float64 `json:"bounce_rate"`
	AvgDuration *float64 `json:"avg_duration"`
	// Sources is which instruments the row adds (RowSources, imported.go): its public
	// `instrument`. Never serialised — the dashboard's JSON is unchanged (design §3.5a, M4-d).
	Sources RowSources `json:"-"`
}

// * GoalCountStat represents event count for a custom goal/event name in a date range
type GoalCountStat struct {
	EventName string `json:"event_name"`
	Count     int    `json:"count"`
	// Visitors is the number of distinct sessions that fired this event. Count is
	// EVENTS — one person firing a goal six times is a count of 6 and a visitor
	// count of 1.
	Visitors    int     `json:"visitors"`
	DisplayName *string `json:"display_name,omitempty"` // * Goal name from goals table when one exists for this event_name
	// Instrument is which instruments counted this row (PULSE-120 M12-f; the public vocabulary,
	// RowSources.Instrument): "measured", "imported" or "mixed". ALWAYS serialised — an "imported" row
	// has no properties to expand, which the card must know. Set by GetGoalCounts, never by a caller.
	Instrument string `json:"instrument"`
	// NativeCount is the Pulse-measured part of Count, always serialised: the Outbound card's
	// percentage divides by it (M12-e), because its per-URL rows are native-only and an imported
	// outbound_link count merged into Count would inflate the denominator.
	NativeCount int `json:"native_count"`
	// NativeVisitors is the Pulse-measured part of Visitors. Never serialised. Only the share
	// surface's floor acted on it, to keep a mixed row from publishing a native slice of fewer than
	// five people; D8 removed that floor on 21-10-2026, so no behaviour depends on it now and it
	// waits for the floor-plumbing cleanup.
	NativeVisitors int `json:"-"`
	// Sources is the row's presence flags on a merged read (the zero value, measured, otherwise).
	Sources RowSources `json:"-"`
}

// * CampaignStat represents campaign statistics (UTM params)
type CampaignStat struct {
	Source    string `json:"source"`
	Medium    string `json:"medium"`
	Campaign  string `json:"campaign"`
	Term      string `json:"term"`
	Content   string `json:"content"`
	Visitors  int    `json:"visitors"`
	Pageviews int    `json:"pageviews"`
	// Session-level rates over this row's member sessions — same definitions
	// as the headline stats (see dimension_rates.go; F16: one definition per
	// metric). NULL = unmeasured, never 0 (F11).
	BounceRate  *float64 `json:"bounce_rate"`
	AvgDuration *float64 `json:"avg_duration"`
	// Sources is which instruments the row adds (RowSources, imported.go): its public
	// `instrument`. Never serialised — the dashboard's JSON is unchanged (design §3.5a, M4-d).
	Sources RowSources `json:"-"`
}

// * GetStatsForDateRange gets aggregated stats for a date range.
// * Queries the raw events table with exact timestamp boundaries so results
// * are correct for any site timezone. The previous daily_stats-based approach
// * was faster but incorrect for non-UTC sites because daily_stats rows are
// * aggregated by UTC date, which doesn't align with timezone-adjusted day
// * boundaries.
//
// * Imported history merges here (the read seam, imported.go): the imported days in range add
// * their pageviews, visits and visitors (§3.6: whole source months by their monthly unique
// * count, the partial months by their days) and nothing else — the rates and their
// * denominator (MeasuredVisits) stay Pulse-measured (D2).
func (c *Client) GetStatsForDateRange(ctx context.Context, siteID string, startDate, endDate time.Time, timezone string) (*Stats, error) {
	ctx, cancel := withTimeout(ctx, SlowQueryTimeout)
	defer cancel()
	span, err := c.importedSpan(ctx, siteID, startDate, endDate, nil, "")
	if err != nil {
		return nil, fmt.Errorf("get stats for date range: %w", err)
	}

	var query string
	var queryArgs []interface{}
	query = `
	WITH ordered_events AS (
		SELECT id, session_id, visitor_id, timestamp, duration, scroll_depth, visible_duration, engaged_duration,
			LAG(timestamp) OVER (PARTITION BY session_id ORDER BY timestamp, id) as prev_ts,
			LEAD(timestamp) OVER (PARTITION BY session_id ORDER BY timestamp, id) as next_ts
		FROM events
		WHERE site_id = $1 AND excluded = false AND cerberus_verdict_id IS NULL` + HeldSessionsExcludedPG("events.") + ` AND event_name = 'pageview'
			AND timestamp >= $2 AND timestamp <= $3
	),
	` + VisitMarksCTE + `,
	visits AS (
		SELECT session_id, visit_no,
			-- The unique-visitor key (migration 163): the monthly visitor hash
			-- where the row carries one, else the session hash — a pre-rollout
			-- row can never be backfilled (its IP was wiped), so it keeps the
			-- old per-day dedup semantics, per row. MIN() because a session
			-- straddling the rollout deploy has NULL rows before it and valued
			-- rows after; MIN ignores the NULLs and picks the value.
			COALESCE(MIN(visitor_id), session_id) as vkey,
			COUNT(*) as event_count,
			` + VisitDurationExpr + ` as duration,
			-- Measured-ness per visit (F11: unmeasured is NULL, never 0 — 130 of
			-- 314 production sessions once entered the average as hard zeros,
			-- reporting 63s where the measured answer was 107s). See
			-- VisitSignalExpr for why the in-visit-gap clause is load-bearing.
			` + VisitSignalExpr + ` as has_duration_signal,
			AVG(scroll_depth) as avg_scroll_depth,
			AVG(visible_duration) as avg_visible_duration
		FROM visit_marks
		GROUP BY session_id, visit_no
	)
	SELECT
		COALESCE(SUM(event_count), 0) as pageviews,
		-- visitors deduplicates PEOPLE across the whole range (monthly visitor
		-- hash) — a returning reader is one visitor however many times they came.
		-- Bounce/duration below are per VISIT on purpose: a bounce is a property
		-- of one visit, not of a person and not of a whole day.
		COUNT(DISTINCT vkey) as visitors,
		-- NULL when no visits / no signal, never 0: a no-data case coalesced
		-- to zero is indistinguishable from a measured zero (F11).
		(COUNT(CASE WHEN event_count = 1 THEN 1 END)::float / NULLIF(COUNT(*), 0)) * 100 as bounce_rate,
		AVG(duration) FILTER (WHERE has_duration_signal) as avg_duration,
		AVG(avg_scroll_depth) as avg_scroll_depth,
		AVG(avg_visible_duration) as avg_visible_duration,
		-- The two rates' own denominators, mirroring the predicates above
		-- exactly so the example a reader sees always ties out with the
		-- rate beside it.
		COUNT(CASE WHEN event_count = 1 THEN 1 END) as bounce_visits,
		COUNT(*) FILTER (WHERE has_duration_signal) as duration_measured_visits,
		-- The rates' shared denominator, spelled exactly like bounce_rate's
		-- above so the worked example always ties out with the rate.
		COUNT(*) as visits
	FROM visits
`
	queryArgs = []interface{}{siteID, startDate, endDate}

	var stats Stats
	err = c.getDB().QueryRowContext(ctx, query, queryArgs...).Scan(
		&stats.Pageviews,
		&stats.Visitors,
		&stats.BounceRate,
		&stats.AvgDuration,
		&stats.AvgScrollDepth,
		&stats.AvgVisibleDuration,
		&stats.BounceVisits,
		&stats.DurationMeasuredVisits,
		&stats.Visits,
	)

	if err != nil {
		return nil, fmt.Errorf("get stats for date range: %w", err)
	}
	stats.MeasuredVisits = stats.Visits

	if span != nil {
		imported, err := c.importedTotals(ctx, siteID, span)
		if err != nil {
			return nil, fmt.Errorf("get stats for date range: %w", err)
		}
		addImportedTotals(&stats, imported)
	}

	return &stats, nil
}

// * GetFilteredStatsForDateRange queries raw events table with dimension filters applied.
// * Used instead of GetStatsForDateRange when filters are active, since daily_stats has no dimension columns.
// *
// * pageviews is SUM(event_count), not COUNT(*). The `sessions` CTE below is
// * already GROUP BY session_id, so it holds exactly one row per session —
// * COUNT(*) over it is the session count, which made pageviews identically
// * equal to visitors for every filtered query in the product. Measured against
// * production on 07-08-2026: one site, seven days, browser=Chrome reported 4
// * pageviews where the true figure was 140.
// *
// * The unfiltered sibling above has always summed correctly; only this copy
// * diverged. It surfaced when the public read API needed a filtered aggregate,
// * because that is the first caller for which the number is a contract rather
// * than a figure on a chart nobody reconciles.
// *
// * 🔑 It NEVER merges imported history (the read seam's rule 1): the imported tables hold
// * no per-visit rows, so no imported number can answer a filtered question. The response's
// * provenance says so (reason "filtered"); nothing here reads imported_*.
func (c *Client) GetFilteredStatsForDateRange(ctx context.Context, siteID string, startDate, endDate time.Time, filters []DimensionFilter) (*Stats, error) {
	ctx, cancel := withTimeout(ctx, SlowQueryTimeout)
	defer cancel()
	filterClause, filterArgs := BuildFilterClause(filters, 4)
	query := fmt.Sprintf(`
		WITH ordered_events AS (
			SELECT id, session_id, visitor_id, timestamp, duration, scroll_depth, visible_duration, engaged_duration,
				LAG(timestamp) OVER (PARTITION BY session_id ORDER BY timestamp, id) as prev_ts,
				LEAD(timestamp) OVER (PARTITION BY session_id ORDER BY timestamp, id) as next_ts
			FROM events
			WHERE site_id = $1 AND excluded = false AND cerberus_verdict_id IS NULL`+HeldSessionsExcludedPG("events.")+` AND event_name = 'pageview' AND timestamp >= $2 AND timestamp <= $3%s
		),
		`+VisitMarksCTE+`,
		visits AS (
			SELECT session_id, visit_no,
				-- See GetStatsForDateRange: the range-dedup visitor key (163).
				COALESCE(MIN(visitor_id), session_id) as vkey,
				COUNT(*) as event_count,
				`+VisitDurationExpr+` as duration,
				-- See GetStatsForDateRange: unmeasured visits are excluded from
				-- the duration average, not counted as zeros (F11).
				`+VisitSignalExpr+` as has_duration_signal,
				AVG(scroll_depth) as avg_scroll_depth,
				AVG(visible_duration) as avg_visible_duration
			FROM visit_marks
			GROUP BY session_id, visit_no
		)
		SELECT
			COALESCE(SUM(event_count), 0) as pageviews,
			-- People, deduplicated across the range (163) — see GetStatsForDateRange.
			COUNT(DISTINCT vkey) as visitors,
			(COUNT(CASE WHEN event_count = 1 THEN 1 END)::float / NULLIF(COUNT(*), 0)) * 100 as bounce_rate,
			AVG(duration) FILTER (WHERE has_duration_signal) as avg_duration,
			AVG(avg_scroll_depth) as avg_scroll_depth,
			AVG(avg_visible_duration) as avg_visible_duration,
			-- Same denominators as the unfiltered query. The visits CTE is already
			-- GROUP BY (session_id, visit_no), so it holds exactly one row per visit
			-- and a plain COUNT(*) is the visit count — a filter join can duplicate
			-- EVENT rows, but it cannot duplicate a grouped visit row.
			COUNT(CASE WHEN event_count = 1 THEN 1 END) as bounce_visits,
			COUNT(*) FILTER (WHERE has_duration_signal) as duration_measured_visits,
			COUNT(*) as visits
		FROM visits
	`, filterClause)
	args := append([]interface{}{siteID, startDate, endDate}, filterArgs...)
	var stats Stats
	err := c.getDB().QueryRowContext(ctx, query, args...).Scan(&stats.Pageviews, &stats.Visitors, &stats.BounceRate, &stats.AvgDuration, &stats.AvgScrollDepth, &stats.AvgVisibleDuration, &stats.BounceVisits, &stats.DurationMeasuredVisits, &stats.Visits)
	if err != nil {
		return nil, fmt.Errorf("get filtered stats: %w", err)
	}
	stats.MeasuredVisits = stats.Visits
	return &stats, nil
}

// * GetGoalCounts returns event counts per custom event name (excludes pageview) for a date range.
// * Uses a LEFT JOIN to batch-load goal display names instead of a correlated subquery per row.
// *
// * 🔑 Imported events merge here (PULSE-120 M12-f), through the seam like every merged card: an
// * unfiltered read whose span holds imported_events rows adds them by NAME (the Pulse name the
// * customer mapped each source event to, summed across the source events that map to it) in a FULL
// * OUTER JOIN before the ranking and the limit, so an imported-only name ranks. A filtered read, a
// * site with no import and an import that holds no events run the native query as before. Visitors
// * add like every merged card's (imported per-day uniques, summed over the days; a source with no
// * per-event unique count adds none). Every row carries its Instrument and its NativeCount.
func (c *Client) GetGoalCounts(ctx context.Context, siteID string, startDate, endDate time.Time, limit int, filters []DimensionFilter) ([]*GoalCountStat, error) {
	ctx, cancel := withTimeout(ctx, MediumQueryTimeout)
	defer cancel()
	span, err := c.importedSpan(ctx, siteID, startDate, endDate, filters, ImportedEventsFamily)
	if err != nil {
		return nil, fmt.Errorf("get goal counts: %w", err)
	}
	filterClause, filterArgs := BuildFilterClause(filters, 5)
	var query string
	var args []interface{}
	// * visitors dedups people via the session-grouped vkey (163): COALESCE must run
	// * on MIN(visitor_id) per session, not per row — a session with rows on both
	// * sides of the rollout deploy would otherwise split into two "people".
	perSession := fmt.Sprintf(`
		WITH per_session AS (
			SELECT e.event_name, e.session_id,
				COALESCE(MIN(e.visitor_id), e.session_id) AS vkey,
				COUNT(*) AS cnt
			FROM events e
			WHERE e.site_id = $1 AND e.excluded = false AND e.cerberus_verdict_id IS NULL`+HeldSessionsExcludedPG("e.")+` AND e.event_name != 'pageview' AND e.timestamp >= $2 AND e.timestamp <= $3%s
			GROUP BY e.event_name, e.session_id
		)`, filterClause)
	args = append([]interface{}{siteID, startDate, endDate, limit}, filterArgs...)
	if span == nil {
		query = perSession + `
		SELECT ps.event_name, SUM(ps.cnt)::int AS count, COUNT(DISTINCT ps.vkey)::int AS visitors, g.name AS display_name
		FROM per_session ps
		LEFT JOIN goals g ON g.site_id = $1 AND g.event_name = ps.event_name
		GROUP BY ps.event_name, g.name
		ORDER BY count DESC, ps.event_name COLLATE "C"
		LIMIT $4`
	} else {
		p := len(args) + 1
		query = perSession + fmt.Sprintf(`,
		n AS (
			SELECT event_name, SUM(cnt)::bigint AS count, COUNT(DISTINCT vkey)::bigint AS visitors
			FROM per_session GROUP BY event_name
		),
		i AS (
			SELECT name AS event_name, SUM(count)::bigint AS count, SUM(COALESCE(visitors, 0))::bigint AS visitors
			FROM imported_events
			WHERE import_id = $%d AND site_id = $1 AND date >= $%d::date AND date <= $%d::date
			GROUP BY name
		),
		m AS (
			SELECT COALESCE(n.event_name, i.event_name) AS event_name,
				COALESCE(n.count, 0) + COALESCE(i.count, 0) AS count,
				COALESCE(n.visitors, 0) + COALESCE(i.visitors, 0) AS visitors,
				COALESCE(n.count, 0) AS native_count, COALESCE(n.visitors, 0) AS native_visitors,
				n.event_name IS NULL AS no_native, i.event_name IS NOT NULL AS has_imported
			FROM n FULL OUTER JOIN i ON n.event_name = i.event_name
		)
		SELECT m.event_name, m.count::int, m.visitors::int, g.name AS display_name,
			m.native_count::int, m.native_visitors::int, m.no_native, m.has_imported
		FROM m
		LEFT JOIN goals g ON g.site_id = $1 AND g.event_name = m.event_name
		ORDER BY m.count DESC, m.event_name COLLATE "C"
		LIMIT $4`, p, p+1, p+2)
		args = append(args, span.ImportID, span.From, span.Through)
	}
	rows, err := c.getDB().QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("get goal counts: %w", err)
	}
	defer rows.Close()

	var stats []*GoalCountStat
	for rows.Next() {
		var s GoalCountStat
		dest := []any{&s.EventName, &s.Count, &s.Visitors, &s.DisplayName}
		if span != nil {
			dest = append(dest, &s.NativeCount, &s.NativeVisitors, &s.Sources.NoNative, &s.Sources.Imported)
		}
		if err := rows.Scan(dest...); err != nil {
			return nil, fmt.Errorf("get goal counts: %w", err)
		}
		if span == nil {
			// * Nothing merged: every count is Pulse's own.
			s.NativeCount, s.NativeVisitors = s.Count, s.Visitors
		}
		s.Instrument = s.Sources.Instrument()
		stats = append(stats, &s)
	}
	return stats, rows.Err()
}

// * GetTopPages gets top pages for a date range (pageview events only)
type ScrollDepthDistribution struct {
	Scroll25      int `json:"scroll_25"`
	Scroll50      int `json:"scroll_50"`
	Scroll75      int `json:"scroll_75"`
	Scroll100     int `json:"scroll_100"`
	TotalSessions int `json:"total_sessions"`
}

func (c *Client) GetScrollDepthDistribution(ctx context.Context, siteID string, startDate, endDate time.Time, filters []DimensionFilter) (*ScrollDepthDistribution, error) {
	ctx, cancel := withTimeout(ctx, MediumQueryTimeout)
	defer cancel()
	filterClause, filterArgs := BuildFilterClause(filters, 4)
	var query string
	var args []interface{}
	query = fmt.Sprintf(`
	WITH ordered_events AS (
		SELECT id, session_id, timestamp, scroll_depth,
			LAG(timestamp) OVER (PARTITION BY session_id ORDER BY timestamp, id) as prev_ts,
			LEAD(timestamp) OVER (PARTITION BY session_id ORDER BY timestamp, id) as next_ts
		FROM events
		WHERE site_id = $1 AND excluded = false AND cerberus_verdict_id IS NULL`+HeldSessionsExcludedPG("events.")+`
		  AND scroll_depth IS NOT NULL
		  AND timestamp >= $2 AND timestamp <= $3%s
	),
	`+VisitMarksCTE+`,
	session_max AS (
		-- Deepest point reached per VISIT (26-08 visits split), not per day: a
		-- person who read to the end in the morning and barely scrolled in the
		-- evening is two data points, which is what the distribution is for.
		SELECT session_id, visit_no, MAX(scroll_depth) AS max_depth
		FROM visit_marks
		GROUP BY session_id, visit_no
	)
	SELECT
		COUNT(*) FILTER (WHERE max_depth >= 25)  AS scroll_25,
		COUNT(*) FILTER (WHERE max_depth >= 50)  AS scroll_50,
		COUNT(*) FILTER (WHERE max_depth >= 75)  AS scroll_75,
		COUNT(*) FILTER (WHERE max_depth >= 100) AS scroll_100,
		COUNT(*) AS total_sessions
	FROM session_max
`, filterClause)
	args = append([]interface{}{siteID, startDate, endDate}, filterArgs...)
	var d ScrollDepthDistribution
	err := c.getDB().QueryRowContext(ctx, query, args...).Scan(&d.Scroll25, &d.Scroll50, &d.Scroll75, &d.Scroll100, &d.TotalSessions)
	if err != nil {
		return nil, fmt.Errorf("get scroll depth distribution: %w", err)
	}
	return &d, nil
}

// * TopPageWithVisitors is a page row that also carries the distinct-visitor
// * count.
// *
// * A separate type from TopPage rather than a field added to it: TopPage is
// * serialized directly by the dashboard's /pages endpoint and by the public
// * CSV export, and widening it would change two published shapes to serve one
// * internal need.
type TopPageWithVisitors struct {
	Path      string
	Pageviews int
	Visitors  int
	// Sources is which instruments the row adds (RowSources, imported.go): its public
	// `instrument`. Never serialised — the dashboard's JSON is unchanged (design §3.5a, M4-d).
	Sources RowSources `json:"-"`
}

// * GetTopPagesWithVisitors returns GetTopPages' path, pageviews and
// * distinct-session count in the narrow TopPageWithVisitors shape (no rates).
// *
// * It was added for the five-visitor floor, which is defined on people and
// * not pageviews: a path with six pageviews can be one visitor reloading. D8
// * removed that floor on 21-10-2026. This is still the Postgres leaf of the
// * API-key pages export, which publishes no visitor count, so the count
// * waits for the floor-plumbing cleanup. Ordering stays on pageviews so the
// * rows come back in the same order as GetTopPages.
func (c *Client) GetTopPagesWithVisitors(ctx context.Context, siteID string, startDate, endDate time.Time, limit int, filters []DimensionFilter) ([]*TopPageWithVisitors, error) {
	ctx, cancel := withTimeout(ctx, MediumQueryTimeout)
	defer cancel()
	span, err := c.importedSpan(ctx, siteID, startDate, endDate, filters, "page")
	if err != nil {
		return nil, fmt.Errorf("get top pages with visitors: %w", err)
	}
	filterClause, filterArgs := BuildFilterClause(filters, 5)
	// * visitors dedups people via the session-grouped vkey (163) — see GetGoalCounts
	// * for why the COALESCE runs per session, never per row.
	query, args := breakdown{
		native: fmt.Sprintf(`
		WITH per_session AS (
			SELECT path, session_id,
				COALESCE(MIN(visitor_id), session_id) AS vkey,
				COUNT(*) AS cnt
			FROM events
			WHERE site_id = $1 AND excluded = false AND cerberus_verdict_id IS NULL`+HeldSessionsExcludedPG("events.")+` AND event_name = 'pageview' AND timestamp >= $2 AND timestamp <= $3%s
			GROUP BY path, session_id
		)
		SELECT path, SUM(cnt)::bigint as pageviews, COUNT(DISTINCT vkey) as visitors
		FROM per_session
		GROUP BY path`, filterClause),
		keys:    []string{"path"},
		counts:  []string{"pageviews", "visitors"},
		orderBy: `pageviews DESC, visitors DESC`,
		limit:   `LIMIT $4`,
	}.query(span, importedSingleDimension("page", "path", false),
		append([]interface{}{siteID, startDate, endDate, limit}, filterArgs...))
	rows, err := c.getDB().QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("get top pages with visitors: %w", err)
	}
	defer rows.Close()

	pages := []*TopPageWithVisitors{}
	for rows.Next() {
		var page TopPageWithVisitors
		if err := rows.Scan(append([]any{&page.Path, &page.Pageviews, &page.Visitors}, sourcesDest(span, &page.Sources)...)...); err != nil {
			return nil, fmt.Errorf("get top pages with visitors: scan: %w", err)
		}
		pages = append(pages, &page)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("get top pages with visitors: %w", err)
	}
	return pages, nil
}

func (c *Client) GetTopPages(ctx context.Context, siteID string, startDate, endDate time.Time, limit int, filters []DimensionFilter) ([]*TopPage, error) {
	ctx, cancel := withTimeout(ctx, MediumQueryTimeout)
	defer cancel()
	span, err := c.importedSpan(ctx, siteID, startDate, endDate, filters, "page")
	if err != nil {
		return nil, fmt.Errorf("get top pages: %w", err)
	}
	filterClause, filterArgs := BuildFilterClause(filters, 5)
	live := dimensionRatesSpec{
		selectExprs: `path`,
		outCols:     `sl.path`,
		nDims:       1,
		rawCols:     `path`,
		extraWhere:  filterClause,
		// * Pages rank by VIEWS (ruling 01-09-2026) — the one dimension
		// * exempt from the 31-08 visitors-desc rule: a page's weight is how
		// * often it is read, not how many distinct people read it.
		orderBy: `pageviews DESC, visitors DESC`,
		limit:   `LIMIT $4`,
	}
	var query string
	var args []interface{}
	query, args = dimensionRatesBreakdown(live).query(span, importedSingleDimension("page", "path", false),
		append([]interface{}{siteID, startDate, endDate, limit}, filterArgs...))
	rows, err := c.getDB().QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("get top pages: %w", err)
	}
	defer rows.Close()

	var pages []*TopPage
	for rows.Next() {
		var page TopPage
		var bounce, dur sql.NullFloat64
		if err := rows.Scan(append([]any{&page.Path, &page.Pageviews, &page.Visitors, &bounce, &dur}, sourcesDest(span, &page.Sources)...)...); err != nil {
			return nil, fmt.Errorf("get top pages: %w", err)
		}
		page.BounceRate = nullFloatPtr(bounce)
		page.AvgDuration = nullFloatPtr(dur)
		pages = append(pages, &page)
	}

	return pages, rows.Err()
}

// * GetTopReferrers gets top referrers for a date range (pageview events only)
func (c *Client) GetTopReferrers(ctx context.Context, siteID string, startDate, endDate time.Time, limit int, filters []DimensionFilter) ([]*TopReferrer, error) {
	ctx, cancel := withTimeout(ctx, MediumQueryTimeout)
	defer cancel()
	span, err := c.importedSpan(ctx, siteID, startDate, endDate, filters, "referrer")
	if err != nil {
		return nil, fmt.Errorf("get top referrers: %w", err)
	}
	filterClause, filterArgs := BuildFilterClause(filters, 5)
	referrerLive := dimensionRatesSpec{
		selectExprs: `COALESCE(referrer, 'Direct') as referrer`,
		outCols:     `sl.referrer`,
		nDims:       1,
		rawCols:     `referrer`,
		extraWhere:  filterClause,
		orderBy:     `visitors DESC, pageviews DESC`,
		limit:       `LIMIT $4`,
	}
	referrerSide := importedAcquisitionSide(`referrer AS referrer`, `1`, importedPageviewsVisitors, ``)
	var query string
	var args []interface{}
	query, args = dimensionRatesBreakdown(referrerLive).query(span, referrerSide,
		append([]interface{}{siteID, startDate, endDate, limit}, filterArgs...))
	rows, err := c.getDB().QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("get top referrers: %w", err)
	}
	defer rows.Close()

	var referrers []*TopReferrer
	for rows.Next() {
		var ref TopReferrer
		var bounce, dur sql.NullFloat64
		if err := rows.Scan(append([]any{&ref.Referrer, &ref.Pageviews, &ref.Visitors, &bounce, &dur}, sourcesDest(span, &ref.Sources)...)...); err != nil {
			return nil, fmt.Errorf("get top referrers: %w", err)
		}
		ref.BounceRate = nullFloatPtr(bounce)
		ref.AvgDuration = nullFloatPtr(dur)
		referrers = append(referrers, &ref)
	}

	return referrers, rows.Err()
}

// * ChannelStat represents a marketing channel classification
type ChannelStat struct {
	Channel   string `json:"channel"`
	Pageviews int    `json:"pageviews"`
	// Visitors is the number of DISTINCT SESSIONS behind this row.
	//
	// Pageviews are not people: a row with six pageviews can be one visitor
	// reloading, so this is counted apart and never mirrored from Pageviews.
	Visitors int `json:"visitors"`
	// Session-level rates over this row's member sessions — same definitions
	// as the headline stats (see dimension_rates.go; F16: one definition per
	// metric). NULL = unmeasured, never 0 (F11).
	BounceRate  *float64 `json:"bounce_rate"`
	AvgDuration *float64 `json:"avg_duration"`
	// Sources is which instruments the row adds (RowSources, imported.go): its public
	// `instrument`. Never serialised — the dashboard's JSON is unchanged (design §3.5a, M4-d).
	Sources RowSources `json:"-"`
}

// * GetChannelStats classifies pageview events into marketing channels
func (c *Client) GetChannelStats(ctx context.Context, siteID string, startDate, endDate time.Time, filters []DimensionFilter) ([]*ChannelStat, error) {
	ctx, cancel := withTimeout(ctx, MediumQueryTimeout)
	defer cancel()
	span, err := c.importedSpan(ctx, siteID, startDate, endDate, filters, "channel")
	if err != nil {
		return nil, fmt.Errorf("get channel stats: %w", err)
	}
	filterClause, filterArgs := BuildFilterClause(filters, 4)
	channelLive := dimensionRatesSpec{
		selectExprs: channelCaseExpr + ` as channel`,
		outCols:     `sl.channel`,
		nDims:       1,
		rawCols:     `referrer, utm_medium`,
		extraWhere:  filterClause,
		orderBy:     `visitors DESC, pageviews DESC`,
		limit:       ``,
	}
	channelSide := importedAcquisitionSide(channelCaseExpr+` AS channel`, `1`, importedPageviewsVisitors, ``)
	var query string
	var args []interface{}
	query, args = dimensionRatesBreakdown(channelLive).query(span, channelSide,
		append([]interface{}{siteID, startDate, endDate}, filterArgs...))
	rows, err := c.getDB().QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("get channel stats: %w", err)
	}
	defer rows.Close()

	var channels []*ChannelStat
	for rows.Next() {
		var ch ChannelStat
		var bounce, dur sql.NullFloat64
		if err := rows.Scan(append([]any{&ch.Channel, &ch.Pageviews, &ch.Visitors, &bounce, &dur}, sourcesDest(span, &ch.Sources)...)...); err != nil {
			return nil, fmt.Errorf("get channel stats: %w", err)
		}
		ch.BounceRate = nullFloatPtr(bounce)
		ch.AvgDuration = nullFloatPtr(dur)
		channels = append(channels, &ch)
	}
	return channels, rows.Err()
}

// * GetCountryStats gets country statistics for a date range
func (c *Client) GetCountryStats(ctx context.Context, siteID string, startDate, endDate time.Time, limit int, filters []DimensionFilter, hideUnknown bool) ([]*CountryStat, error) {
	ctx, cancel := withTimeout(ctx, MediumQueryTimeout)
	defer cancel()
	span, err := c.importedSpan(ctx, siteID, startDate, endDate, filters, "country")
	if err != nil {
		return nil, fmt.Errorf("get country stats: %w", err)
	}
	filterClause, filterArgs := BuildFilterClause(filters, 5)
	hideClause := ""
	if hideUnknown {
		hideClause = " AND country IS NOT NULL AND country != ''"
	}
	countryLive := dimensionRatesSpec{
		selectExprs: `COALESCE(country, 'Unknown') as country`,
		outCols:     `sl.country`,
		nDims:       1,
		rawCols:     `country`,
		extraWhere:  hideClause + filterClause,
		orderBy:     `visitors DESC, pageviews DESC`,
		limit:       `LIMIT $4`,
	}
	countrySide := importedSingleDimension("country", "country", hideUnknown)
	var query string
	var args []interface{}
	query, args = dimensionRatesBreakdown(countryLive).query(span, countrySide,
		append([]interface{}{siteID, startDate, endDate, limit}, filterArgs...))
	rows, err := c.getDB().QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("get country stats: %w", err)
	}
	defer rows.Close()

	var countries []*CountryStat
	for rows.Next() {
		var country CountryStat
		var bounce, dur sql.NullFloat64
		if err := rows.Scan(append([]any{&country.Country, &country.Pageviews, &country.Visitors, &bounce, &dur}, sourcesDest(span, &country.Sources)...)...); err != nil {
			return nil, fmt.Errorf("get country stats: %w", err)
		}
		country.BounceRate = nullFloatPtr(bounce)
		country.AvgDuration = nullFloatPtr(dur)
		countries = append(countries, &country)
	}

	return countries, rows.Err()
}

// * GetCityStats gets city statistics for a date range
func (c *Client) GetCityStats(ctx context.Context, siteID string, startDate, endDate time.Time, limit int, filters []DimensionFilter, hideUnknown bool) ([]*CityStat, error) {
	ctx, cancel := withTimeout(ctx, MediumQueryTimeout)
	defer cancel()
	span, err := c.importedSpan(ctx, siteID, startDate, endDate, filters, "city")
	if err != nil {
		return nil, fmt.Errorf("get city stats: %w", err)
	}
	filterClause, filterArgs := BuildFilterClause(filters, 5)
	hideClause := ""
	if hideUnknown {
		hideClause = " AND city IS NOT NULL AND city != '' AND country IS NOT NULL AND country != ''"
	}
	cityLive := dimensionRatesSpec{
		selectExprs: `COALESCE(city, 'Unknown') as city, COALESCE(country, 'Unknown') as country`,
		outCols:     `sl.city, sl.country`,
		nDims:       2,
		rawCols:     `city, country`,
		extraWhere:  hideClause + filterClause,
		orderBy:     `visitors DESC, pageviews DESC`,
		limit:       `LIMIT $4`,
	}
	citySide := importedGeoDimension("city", "city", hideUnknown)
	var query string
	var args []interface{}
	query, args = dimensionRatesBreakdown(cityLive).query(span, citySide,
		append([]interface{}{siteID, startDate, endDate, limit}, filterArgs...))
	rows, err := c.getDB().QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("get city stats: %w", err)
	}
	defer rows.Close()

	var cities []*CityStat
	for rows.Next() {
		var city CityStat
		var bounce, dur sql.NullFloat64
		if err := rows.Scan(append([]any{&city.City, &city.Country, &city.Pageviews, &city.Visitors, &bounce, &dur}, sourcesDest(span, &city.Sources)...)...); err != nil {
			return nil, fmt.Errorf("get city stats: %w", err)
		}
		city.BounceRate = nullFloatPtr(bounce)
		city.AvgDuration = nullFloatPtr(dur)
		cities = append(cities, &city)
	}

	return cities, rows.Err()
}

// * GetRegionStats gets region statistics for a date range
func (c *Client) GetRegionStats(ctx context.Context, siteID string, startDate, endDate time.Time, limit int, filters []DimensionFilter, hideUnknown bool) ([]*RegionStat, error) {
	ctx, cancel := withTimeout(ctx, MediumQueryTimeout)
	defer cancel()
	span, err := c.importedSpan(ctx, siteID, startDate, endDate, filters, "region")
	if err != nil {
		return nil, fmt.Errorf("get region stats: %w", err)
	}
	filterClause, filterArgs := BuildFilterClause(filters, 5)
	hideClause := ""
	if hideUnknown {
		hideClause = " AND region IS NOT NULL AND region != '' AND country IS NOT NULL AND country != ''"
	}
	regionLive := dimensionRatesSpec{
		selectExprs: `COALESCE(region, 'Unknown') as region, COALESCE(country, 'Unknown') as country`,
		outCols:     `sl.region, sl.country`,
		nDims:       2,
		rawCols:     `region, country`,
		extraWhere:  hideClause + filterClause,
		orderBy:     `visitors DESC, pageviews DESC`,
		limit:       `LIMIT $4`,
	}
	regionSide := importedGeoDimension("region", "region", hideUnknown)
	var query string
	var args []interface{}
	query, args = dimensionRatesBreakdown(regionLive).query(span, regionSide,
		append([]interface{}{siteID, startDate, endDate, limit}, filterArgs...))
	rows, err := c.getDB().QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("get region stats: %w", err)
	}
	defer rows.Close()

	var regions []*RegionStat
	for rows.Next() {
		var region RegionStat
		var bounce, dur sql.NullFloat64
		if err := rows.Scan(append([]any{&region.Region, &region.Country, &region.Pageviews, &region.Visitors, &bounce, &dur}, sourcesDest(span, &region.Sources)...)...); err != nil {
			return nil, fmt.Errorf("get region stats: %w", err)
		}
		region.BounceRate = nullFloatPtr(bounce)
		region.AvgDuration = nullFloatPtr(dur)
		regions = append(regions, &region)
	}

	return regions, rows.Err()
}

// * LanguageStat represents language statistics
type LanguageStat struct {
	Language  string `json:"language"`
	Pageviews int    `json:"pageviews"`
	// Visitors is the number of DISTINCT SESSIONS behind this row.
	//
	// Pageviews are not people: a row with six pageviews can be one visitor
	// reloading, so this is counted apart and never mirrored from Pageviews.
	Visitors int `json:"visitors"`
	// Session-level rates over this row's member sessions — same definitions
	// as the headline stats (see dimension_rates.go; F16: one definition per
	// metric). NULL = unmeasured, never 0 (F11).
	BounceRate  *float64 `json:"bounce_rate"`
	AvgDuration *float64 `json:"avg_duration"`
	// Sources is which instruments the row adds (RowSources, imported.go): its public
	// `instrument`. Never serialised — the dashboard's JSON is unchanged (design §3.5a, M4-d).
	Sources RowSources `json:"-"`
}

// * GetLanguageStats gets language statistics for a date range
func (c *Client) GetLanguageStats(ctx context.Context, siteID string, startDate, endDate time.Time, limit int, filters []DimensionFilter) ([]*LanguageStat, error) {
	ctx, cancel := withTimeout(ctx, MediumQueryTimeout)
	defer cancel()
	span, err := c.importedSpan(ctx, siteID, startDate, endDate, filters, "language")
	if err != nil {
		return nil, fmt.Errorf("get language stats: %w", err)
	}
	filterClause, filterArgs := BuildFilterClause(filters, 5)
	languageLive := dimensionRatesSpec{
		selectExprs: `COALESCE(language, 'Unknown') as language`,
		outCols:     `sl.language`,
		nDims:       1,
		rawCols:     `language`,
		extraWhere:  filterClause,
		orderBy:     `visitors DESC, pageviews DESC`,
		limit:       `LIMIT $4`,
	}
	languageSide := importedSingleDimension("language", "language", false)
	var query string
	var args []interface{}
	query, args = dimensionRatesBreakdown(languageLive).query(span, languageSide,
		append([]interface{}{siteID, startDate, endDate, limit}, filterArgs...))
	rows, err := c.getDB().QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("get language stats: %w", err)
	}
	defer rows.Close()

	var languages []*LanguageStat
	for rows.Next() {
		var lang LanguageStat
		var bounce, dur sql.NullFloat64
		if err := rows.Scan(append([]any{&lang.Language, &lang.Pageviews, &lang.Visitors, &bounce, &dur}, sourcesDest(span, &lang.Sources)...)...); err != nil {
			return nil, fmt.Errorf("get language stats: %w", err)
		}
		lang.BounceRate = nullFloatPtr(bounce)
		lang.AvgDuration = nullFloatPtr(dur)
		languages = append(languages, &lang)
	}

	return languages, rows.Err()
}

// * TimezoneStat represents timezone statistics
type TimezoneStat struct {
	Timezone  string `json:"timezone"`
	Pageviews int    `json:"pageviews"`
	// Visitors is the number of DISTINCT SESSIONS behind this row.
	//
	// Pageviews are not people: a row with six pageviews can be one visitor
	// reloading, so this is counted apart and never mirrored from Pageviews.
	Visitors int `json:"visitors"`
	// Session-level rates over this row's member sessions — same definitions
	// as the headline stats (see dimension_rates.go; F16: one definition per
	// metric). NULL = unmeasured, never 0 (F11).
	BounceRate  *float64 `json:"bounce_rate"`
	AvgDuration *float64 `json:"avg_duration"`
}

// * GetTimezoneStats gets timezone statistics for a date range
func (c *Client) GetTimezoneStats(ctx context.Context, siteID string, startDate, endDate time.Time, limit int, filters []DimensionFilter) ([]*TimezoneStat, error) {
	ctx, cancel := withTimeout(ctx, MediumQueryTimeout)
	defer cancel()
	filterClause, filterArgs := BuildFilterClause(filters, 5)
	timezoneLive := dimensionRatesSpec{
		selectExprs: `COALESCE(timezone, 'Unknown') as timezone`,
		outCols:     `sl.timezone`,
		nDims:       1,
		rawCols:     `timezone`,
		extraWhere:  filterClause,
		orderBy:     `visitors DESC, pageviews DESC`,
		limit:       `LIMIT $4`,
	}
	var query string
	var args []interface{}
	query = dimensionRatesQuery(timezoneLive)
	args = append([]interface{}{siteID, startDate, endDate, limit}, filterArgs...)
	rows, err := c.getDB().QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("get timezone stats: %w", err)
	}
	defer rows.Close()

	var timezones []*TimezoneStat
	for rows.Next() {
		var tz TimezoneStat
		var bounce, dur sql.NullFloat64
		if err := rows.Scan(&tz.Timezone, &tz.Pageviews, &tz.Visitors, &bounce, &dur); err != nil {
			return nil, fmt.Errorf("get timezone stats: %w", err)
		}
		tz.BounceRate = nullFloatPtr(bounce)
		tz.AvgDuration = nullFloatPtr(dur)
		timezones = append(timezones, &tz)
	}

	return timezones, rows.Err()
}

// * GetBrowserStats gets browser statistics for a date range
func (c *Client) GetBrowserStats(ctx context.Context, siteID string, startDate, endDate time.Time, limit int, filters []DimensionFilter) ([]*BrowserStat, error) {
	ctx, cancel := withTimeout(ctx, MediumQueryTimeout)
	defer cancel()
	span, err := c.importedSpan(ctx, siteID, startDate, endDate, filters, "browser")
	if err != nil {
		return nil, fmt.Errorf("get browser stats: %w", err)
	}
	filterClause, filterArgs := BuildFilterClause(filters, 5)
	browserLive := dimensionRatesSpec{
		selectExprs: `COALESCE(browser, 'Unknown') as browser`,
		outCols:     `sl.browser`,
		nDims:       1,
		rawCols:     `browser`,
		extraWhere:  filterClause,
		orderBy:     `visitors DESC, pageviews DESC`,
		limit:       `LIMIT $4`,
	}
	browserSide := importedSingleDimension("browser", "browser", false)
	var query string
	var args []interface{}
	query, args = dimensionRatesBreakdown(browserLive).query(span, browserSide,
		append([]interface{}{siteID, startDate, endDate, limit}, filterArgs...))
	rows, err := c.getDB().QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("get browser stats: %w", err)
	}
	defer rows.Close()

	var browsers []*BrowserStat
	for rows.Next() {
		var b BrowserStat
		var bounce, dur sql.NullFloat64
		if err := rows.Scan(append([]any{&b.Browser, &b.Pageviews, &b.Visitors, &bounce, &dur}, sourcesDest(span, &b.Sources)...)...); err != nil {
			return nil, fmt.Errorf("get browser stats: %w", err)
		}
		b.BounceRate = nullFloatPtr(bounce)
		b.AvgDuration = nullFloatPtr(dur)
		browsers = append(browsers, &b)
	}

	return browsers, rows.Err()
}

// * GetOSStats gets OS statistics for a date range
func (c *Client) GetOSStats(ctx context.Context, siteID string, startDate, endDate time.Time, limit int, filters []DimensionFilter) ([]*OSStat, error) {
	ctx, cancel := withTimeout(ctx, MediumQueryTimeout)
	defer cancel()
	span, err := c.importedSpan(ctx, siteID, startDate, endDate, filters, "os")
	if err != nil {
		return nil, fmt.Errorf("get os stats: %w", err)
	}
	filterClause, filterArgs := BuildFilterClause(filters, 5)
	osLive := dimensionRatesSpec{
		selectExprs: `COALESCE(os, 'Unknown') as os`,
		outCols:     `sl.os`,
		nDims:       1,
		rawCols:     `os`,
		extraWhere:  filterClause,
		orderBy:     `visitors DESC, pageviews DESC`,
		limit:       `LIMIT $4`,
	}
	osSide := importedSingleDimension("os", "os", false)
	var query string
	var args []interface{}
	query, args = dimensionRatesBreakdown(osLive).query(span, osSide,
		append([]interface{}{siteID, startDate, endDate, limit}, filterArgs...))
	rows, err := c.getDB().QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("get os stats: %w", err)
	}
	defer rows.Close()

	var oss []*OSStat
	for rows.Next() {
		var o OSStat
		var bounce, dur sql.NullFloat64
		if err := rows.Scan(append([]any{&o.OS, &o.Pageviews, &o.Visitors, &bounce, &dur}, sourcesDest(span, &o.Sources)...)...); err != nil {
			return nil, fmt.Errorf("get os stats: %w", err)
		}
		o.BounceRate = nullFloatPtr(bounce)
		o.AvgDuration = nullFloatPtr(dur)
		oss = append(oss, &o)
	}

	return oss, rows.Err()
}

// * GetDeviceStats gets device statistics for a date range
func (c *Client) GetDeviceStats(ctx context.Context, siteID string, startDate, endDate time.Time, limit int, filters []DimensionFilter) ([]*DeviceStat, error) {
	ctx, cancel := withTimeout(ctx, MediumQueryTimeout)
	defer cancel()
	span, err := c.importedSpan(ctx, siteID, startDate, endDate, filters, "device")
	if err != nil {
		return nil, fmt.Errorf("get device stats: %w", err)
	}
	filterClause, filterArgs := BuildFilterClause(filters, 5)
	deviceLive := dimensionRatesSpec{
		selectExprs: `COALESCE(device_type, 'Unknown') as device_type`,
		outCols:     `sl.device_type`,
		nDims:       1,
		rawCols:     `device_type`,
		extraWhere:  filterClause,
		orderBy:     `visitors DESC, pageviews DESC`,
		limit:       `LIMIT $4`,
	}
	deviceSide := importedSingleDimension("device", "device_type", false)
	var query string
	var args []interface{}
	query, args = dimensionRatesBreakdown(deviceLive).query(span, deviceSide,
		append([]interface{}{siteID, startDate, endDate, limit}, filterArgs...))
	rows, err := c.getDB().QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("get device stats: %w", err)
	}
	defer rows.Close()

	var devices []*DeviceStat
	for rows.Next() {
		var d DeviceStat
		var bounce, dur sql.NullFloat64
		if err := rows.Scan(append([]any{&d.Device, &d.Pageviews, &d.Visitors, &bounce, &dur}, sourcesDest(span, &d.Sources)...)...); err != nil {
			return nil, fmt.Errorf("get device stats: %w", err)
		}
		d.BounceRate = nullFloatPtr(bounce)
		d.AvgDuration = nullFloatPtr(dur)
		devices = append(devices, &d)
	}

	return devices, rows.Err()
}

// * MaxDaysPerInterval bounds a time-series query by granularity.
// *
// * The row count of the generate_series below is (range ÷ interval), and until this
// * existed nothing capped that product: the interval allowlist and the 366-day range
// * cap were validated independently, so interval=minute over a full year expanded to
// * 527,040 rows spanning twelve monthly partitions — reachable from a single GET, and
// * unauthenticated via the public dual routes.
// *
// * hour is deliberately left at the global range cap rather than something tighter:
// * hourly over a year is 8,784 rows (a heavy chart, not an abuse vector), and the
// * dashboard legitimately offers "1 hour" granularity on multi-month ranges such as
// * "This year". The stricter per-granularity limits belong on the API-key surface,
// * which has no existing UI to regress.
// *
// * week and month exist for ONE caller: "All time" (period=all, view switcher 25-09-2026),
// * the only range that may run past a year. Their caps keep the series to ~157 weekly or
// * ~120 monthly buckets; the server picks them (IntervalForSpan), the client never asks.
var MaxDaysPerInterval = map[string]int{
	"minute": 7,
	"hour":   MaxDateRangeDays,
	"day":    MaxDateRangeDays,
	"week":   3 * MaxDateRangeDays,
	"month":  10 * MaxDateRangeDays,
}

// * MaxDateRangeDays is the widest queryable window (366 days covers a full calendar year).
const MaxDateRangeDays = 366

// * intervalCoarsening is the order IntervalForSpan climbs when a range outgrows its bucket.
var intervalCoarsening = []string{"minute", "hour", "day", "week", "month"}

// * IntervalForSpan returns the finest bucket, no finer than `requested`, whose cap covers
// * the range — so "All time" on a site holding more than a year draws weeks, then months,
// * instead of answering 400 (the 366-day caps bite on 30-03-2027 on the sites keeping
// * 24–36 months). Every range that already fits keeps the interval it asked for. An
// * interval outside the ladder is returned unchanged for the allowlist to reject.
func IntervalForSpan(requested string, startDate, endDate time.Time) string {
	idx := -1
	for i, iv := range intervalCoarsening {
		if iv == requested {
			idx = i
			break
		}
	}
	if idx < 0 {
		return requested
	}
	for _, iv := range intervalCoarsening[idx:] {
		if ValidateIntervalSpan(iv, startDate, endDate) == nil {
			return iv
		}
	}
	return intervalCoarsening[len(intervalCoarsening)-1]
}

// * LongRangeInterval returns the bucket a range past the day grain's cap is drawn in — "week"
// * or "month", exactly what IntervalForSpan picks for it from any finer request — and "" for a
// * range the day grain still covers. A range past that cap can only come from "All time"
// * (period=all), and every reader of such a range asks IntervalForSpan, so a range has exactly
// * one long-range grain: the per-day-state shared build merges that grain under the same pinned
// * days as its cards (chdash.Client.GetSharedBuildDaystateResult), and the dashboard route
// * admits a week/month request only when its interval is this one (internal/api's
// * daystateRangeShape). One function for both sides, so the two can never disagree.
func LongRangeInterval(startDate, endDate time.Time) string {
	switch iv := IntervalForSpan("day", startDate, endDate); iv {
	case "week", "month":
		return iv
	}
	return ""
}

// * ValidateIntervalSpan reports whether an interval/range pairing is within the
// * granularity cap. Enforced at the query builder rather than only in handlers, so a
// * caller that forgets the check cannot bypass it. Unknown intervals pass through —
// * they are rejected by the allowlist upstream.
func ValidateIntervalSpan(interval string, startDate, endDate time.Time) error {
	maxDays, ok := MaxDaysPerInterval[interval]
	if !ok {
		return nil
	}
	days := int(endDate.Sub(startDate).Hours() / 24)
	if days > maxDays {
		return fmt.Errorf("interval=%s supports a maximum range of %d days (requested %d)", interval, maxDays, days)
	}
	return nil
}

// rebindWallClock reinterprets a bucket timestamp into the site's zone.
//
// Every bucket below is computed as DATE_TRUNC(..., timestamp AT TIME ZONE tz) —
// a `timestamp WITHOUT time zone` holding the site's WALL CLOCK — which the
// driver scans as if it were UTC. Serialising that verbatim published the wall
// clock stamped `Z`: an instant that is a lie by the site's UTC offset, which any
// honest consumer (chart library, CLI, warehouse loader) then shifted again
// (F10, 18-08-2026). Rebinding keeps the wall-clock fields and attaches the true
// zone, so the JSON carries the site's real offset and round-trips to the event's
// actual UTC time.
//
// On a DST fall-back day Postgres has already merged the repeated wall-clock hour
// into one bucket upstream; Go resolves the ambiguous reading to one offset,
// which changes nothing about which events are in the bucket.
func rebindWallClock(t time.Time, loc *time.Location) time.Time {
	return time.Date(t.Year(), t.Month(), t.Day(), t.Hour(), t.Minute(), t.Second(), t.Nanosecond(), loc)
}

// * GetTimeSeriesStats gets stats grouped by interval (day, hour, minute)
// * timezone is used for hour/minute intervals to align buckets to the site's local time.
// *
// * Imported history (the read seam, imported.go) merges into unfiltered day, week and month
// * buckets: counts add, and a bucket's rates stay native — NULL on a bucket no native visit
// * reached. Imported visitors per bucket follow §3.6 (importedBuckets). Hour and minute
// * buckets never hold imported days: a day cannot be split.
func (c *Client) GetTimeSeriesStats(ctx context.Context, siteID string, startDate, endDate time.Time, interval string, filters []DimensionFilter, timezone ...string) ([]*DailyStat, error) {
	if err := ValidateIntervalSpan(interval, startDate, endDate); err != nil {
		return nil, err
	}
	// 🔴 `tz` IS WRITTEN INTO THE QUERY AS A LITERAL BELOW (nine sites, via fmt.Sprintf), and it
	// arrives here from `sites.timezone` — a column any site owner can set through
	// PUT /api/v1/sites/:id. Until 17-09-2026 nothing on either the write path or this one checked
	// its shape, so a request body reached a query as syntax.
	//
	// ⚠️ THE OLD GUARD LOOKED LIKE A GUARD AND WAS NOT. `time.LoadLocation` was already called,
	// but its failure branch only reset `loc` — the Go-side formatter — and left `tz` holding the
	// original string, which is the value that gets interpolated. A check whose failure branch does
	// not touch the thing being protected protects nothing.
	//
	// SafeTimezoneLiteral admits no quote, no semicolon and no whitespace, and requires the zone to
	// resolve. Anything else falls back to UTC rather than erroring: a dashboard that renders in the
	// wrong timezone is recoverable, and one that 500s on a stored value is not.
	tz := "UTC"
	if len(timezone) > 0 && SafeTimezoneLiteral(timezone[0]) {
		tz = timezone[0]
	}
	loc, locErr := time.LoadLocation(tz)
	if locErr != nil {
		loc = time.UTC
		tz = "UTC"
	}
	ctx, cancel := withTimeout(ctx, SlowQueryTimeout)
	defer cancel()
	var stats []*DailyStat

	// * For hour/minute intervals, cap the end date to now if it's in the future
	// * This ensures we don't show empty stats for future hours/minutes
	seriesEndDate := endDate
	if seriesEndDate.After(time.Now()) {
		seriesEndDate = time.Now()
	}

	filterClause, filterArgs := BuildFilterClause(filters, 4)

	// * Imported history merges into day, week and month buckets (the read seam, imported.go):
	// * an imported day cannot be split into hours or minutes, and a filtered series never merges.
	var span *ImportedSpan
	if seriesMergesImported(interval) {
		var err error
		if span, err = c.importedSpan(ctx, siteID, startDate, endDate, filters, ""); err != nil {
			return nil, fmt.Errorf("get time series stats: %w", err)
		}
	}

	if interval == "minute" {
		query := fmt.Sprintf(`
			WITH minute_series AS (
				SELECT generate_series(
					DATE_TRUNC('minute', $2 AT TIME ZONE '%[1]s'),
					DATE_TRUNC('minute', $3 AT TIME ZONE '%[1]s'),
					'1 minute'::interval
				) as minute
			),
			ordered_events AS (
				SELECT id, session_id, timestamp, duration, scroll_depth, visible_duration, engaged_duration,
					DATE_TRUNC('minute', timestamp AT TIME ZONE '%[1]s') as minute,
					LAG(timestamp) OVER (PARTITION BY session_id ORDER BY timestamp, id) as prev_ts,
					LEAD(timestamp) OVER (PARTITION BY session_id ORDER BY timestamp, id) as next_ts
				FROM events
				WHERE site_id = $1 AND excluded = false AND cerberus_verdict_id IS NULL`+HeldSessionsExcludedPG("events.")+` AND event_name = 'pageview' AND timestamp >= $2 AND timestamp <= $3%[2]s
			),
			`+VisitMarksCTE+`,
			session_minutes AS (
				SELECT minute, session_id, visit_no,
					COUNT(*) as event_count,
					`+VisitDurationExpr+` as duration,
					`+VisitSignalExpr+` as has_duration_signal,
					AVG(scroll_depth) as avg_scroll_depth,
					AVG(visible_duration) as avg_visible_duration
				FROM visit_marks
				GROUP BY 1, 2, 3
			),
			minute_stats AS (
				SELECT minute,
					SUM(event_count) as pageviews,
					COUNT(DISTINCT session_id) as visitors,
					-- One row per (bucket, visit), so COUNT(*) is this bucket's visit
					-- count — the same denominator shape as the headline.
					COUNT(*) as visits,
					(COUNT(CASE WHEN event_count = 1 THEN 1 END)::float / NULLIF(COUNT(*), 0)) * 100 as bounce_rate,
					AVG(duration) FILTER (WHERE has_duration_signal) as avg_duration,
					AVG(avg_scroll_depth) as avg_scroll_depth,
					AVG(avg_visible_duration) as avg_visible_duration
				FROM session_minutes
				GROUP BY 1
			)
			SELECT
				ms.minute as date,
				COALESCE(s.pageviews, 0) as pageviews,
				COALESCE(s.visitors, 0) as visitors,
				s.visits,
				s.bounce_rate,
				s.avg_duration,
				s.avg_scroll_depth,
				s.avg_visible_duration
			FROM minute_series ms
			LEFT JOIN minute_stats s ON s.minute = ms.minute
			ORDER BY ms.minute ASC
		`, tz, filterClause)

		args := append([]interface{}{siteID, startDate, seriesEndDate}, filterArgs...)
		rows, err := c.getDB().QueryContext(ctx, query, args...)
		if err != nil {
			return nil, fmt.Errorf("get time series stats: %w", err)
		}
		defer rows.Close()

		for rows.Next() {
			var stat DailyStat
			if err := rows.Scan(&stat.Date, &stat.Pageviews, &stat.Visitors, &stat.Visits, &stat.BounceRate, &stat.AvgDuration, &stat.AvgScrollDepth, &stat.AvgVisibleDuration); err != nil {
				return nil, fmt.Errorf("get time series stats: %w", err)
			}
			stat.Date = rebindWallClock(stat.Date, loc)
			stats = append(stats, &stat)
		}

		return stats, rows.Err()
	}

	if interval == "hour" {
		query := fmt.Sprintf(`
			WITH hour_series AS (
				SELECT generate_series(
					DATE_TRUNC('hour', $2 AT TIME ZONE '%[1]s'),
					DATE_TRUNC('hour', $3 AT TIME ZONE '%[1]s'),
					'1 hour'::interval
				) as hour
			),
			ordered_events AS (
				SELECT id, session_id, timestamp, duration, scroll_depth, visible_duration, engaged_duration,
					DATE_TRUNC('hour', timestamp AT TIME ZONE '%[1]s') as hour,
					LAG(timestamp) OVER (PARTITION BY session_id ORDER BY timestamp, id) as prev_ts,
					LEAD(timestamp) OVER (PARTITION BY session_id ORDER BY timestamp, id) as next_ts
				FROM events
				WHERE site_id = $1 AND excluded = false AND cerberus_verdict_id IS NULL`+HeldSessionsExcludedPG("events.")+` AND event_name = 'pageview' AND timestamp >= $2 AND timestamp <= $3%[2]s
			),
			`+VisitMarksCTE+`,
			session_hours AS (
				SELECT hour, session_id, visit_no,
					COUNT(*) as event_count,
					`+VisitDurationExpr+` as duration,
					`+VisitSignalExpr+` as has_duration_signal,
					AVG(scroll_depth) as avg_scroll_depth,
					AVG(visible_duration) as avg_visible_duration
				FROM visit_marks
				GROUP BY 1, 2, 3
			),
			hour_stats AS (
				SELECT hour,
					SUM(event_count) as pageviews,
					COUNT(DISTINCT session_id) as visitors,
					COUNT(*) as visits,
					-- One row per (bucket, visit): COUNT(*) is the bucket's visit count.
					(COUNT(CASE WHEN event_count = 1 THEN 1 END)::float / NULLIF(COUNT(*), 0)) * 100 as bounce_rate,
					AVG(duration) FILTER (WHERE has_duration_signal) as avg_duration,
					AVG(avg_scroll_depth) as avg_scroll_depth,
					AVG(avg_visible_duration) as avg_visible_duration
				FROM session_hours
				GROUP BY 1
			)
			SELECT
				hs.hour as date,
				COALESCE(s.pageviews, 0) as pageviews,
				COALESCE(s.visitors, 0) as visitors,
				s.visits,
				s.bounce_rate,
				s.avg_duration,
				s.avg_scroll_depth,
				s.avg_visible_duration
			FROM hour_series hs
			LEFT JOIN hour_stats s ON s.hour = hs.hour
			ORDER BY hs.hour ASC
		`, tz, filterClause)

		args := append([]interface{}{siteID, startDate, seriesEndDate}, filterArgs...)
		rows, err := c.getDB().QueryContext(ctx, query, args...)
		if err != nil {
			return nil, fmt.Errorf("get time series stats: %w", err)
		}
		defer rows.Close()

		for rows.Next() {
			var stat DailyStat
			if err := rows.Scan(&stat.Date, &stat.Pageviews, &stat.Visitors, &stat.Visits, &stat.BounceRate, &stat.AvgDuration, &stat.AvgScrollDepth, &stat.AvgVisibleDuration); err != nil {
				return nil, fmt.Errorf("get time series stats: %w", err)
			}
			stat.Date = rebindWallClock(stat.Date, loc)
			stats = append(stats, &stat)
		}

		return stats, rows.Err()
	}

	// * WEEK / MONTH — only "All time" past a year reaches these (IntervalForSpan).
	// *
	// * Read from raw events, never by summing daily_stats: visitors is a DISTINCT count,
	// * and seven daily unique counts added together count a returning reader seven times.
	// * The bucket's visitors use the headline's own key — COALESCE(MIN(visitor_id),
	// * session_id) per visit (migration 163) — so a week's bar and the range headline
	// * count people the same way. Raw events are available for the whole range by
	// * construction: All time starts at the events floor (GetSiteDataWindows).
	// *
	// * Weeks are Monday-anchored (DATE_TRUNC('week')), the product's week everywhere
	// * else (getThisWeekRange). The first and last bucket may be partial; each bucket's
	// * date is the first day of its week or month, and the chart labels it that way.
	if interval == "week" || interval == "month" {
		var query string
		var args []interface{}
		query = fmt.Sprintf(`
			WITH bucket_series AS (
				SELECT generate_series(
					DATE_TRUNC('%[3]s', $2 AT TIME ZONE '%[1]s'),
					DATE_TRUNC('%[3]s', LEAST($3, NOW()) AT TIME ZONE '%[1]s'),
					'1 %[3]s'::interval
				) as bucket
			),
			ordered_events AS (
				SELECT id, session_id, visitor_id, timestamp, duration, scroll_depth, visible_duration, engaged_duration,
					DATE_TRUNC('%[3]s', timestamp AT TIME ZONE '%[1]s') as bucket,
					LAG(timestamp) OVER (PARTITION BY session_id ORDER BY timestamp, id) as prev_ts,
					LEAD(timestamp) OVER (PARTITION BY session_id ORDER BY timestamp, id) as next_ts
				FROM events
				WHERE site_id = $1 AND excluded = false AND cerberus_verdict_id IS NULL`+HeldSessionsExcludedPG("events.")+` AND event_name = 'pageview' AND timestamp >= $2 AND timestamp <= $3%[2]s
			),
			`+VisitMarksCTE+`,
			session_buckets AS (
				SELECT bucket, session_id, visit_no,
					COALESCE(MIN(visitor_id), session_id) as vkey,
					COUNT(*) as event_count,
					`+VisitDurationExpr+` as duration,
					`+VisitSignalExpr+` as has_duration_signal,
					AVG(scroll_depth) as avg_scroll_depth,
					AVG(visible_duration) as avg_visible_duration
				FROM visit_marks
				GROUP BY 1, 2, 3
			),
			bucket_stats AS (
				SELECT bucket,
					SUM(event_count) as pageviews,
					COUNT(DISTINCT vkey) as visitors,
					-- One row per (bucket, visit): COUNT(*) is the bucket's visit count.
					COUNT(*) as visits,
					(COUNT(CASE WHEN event_count = 1 THEN 1 END)::float / NULLIF(COUNT(*), 0)) * 100 as bounce_rate,
					AVG(duration) FILTER (WHERE has_duration_signal) as avg_duration,
					AVG(avg_scroll_depth) as avg_scroll_depth,
					AVG(avg_visible_duration) as avg_visible_duration
				FROM session_buckets
				GROUP BY 1
			)
			SELECT
				bs.bucket as date,
				COALESCE(s.pageviews, 0) as pageviews,
				COALESCE(s.visitors, 0) as visitors,
				s.visits,
				s.bounce_rate,
				s.avg_duration,
				s.avg_scroll_depth,
				s.avg_visible_duration
			FROM bucket_series bs
			LEFT JOIN bucket_stats s ON s.bucket = bs.bucket
			ORDER BY bs.bucket ASC
		`, tz, filterClause, interval)

		args = append([]interface{}{siteID, startDate, endDate}, filterArgs...)
		rows, err := c.getDB().QueryContext(ctx, query, args...)
		if err != nil {
			return nil, fmt.Errorf("get time series stats: %w", err)
		}
		defer rows.Close()

		for rows.Next() {
			var stat DailyStat
			if err := rows.Scan(&stat.Date, &stat.Pageviews, &stat.Visitors, &stat.Visits, &stat.BounceRate, &stat.AvgDuration, &stat.AvgScrollDepth, &stat.AvgVisibleDuration); err != nil {
				return nil, fmt.Errorf("get time series stats: %w", err)
			}
			stat.Date = rebindWallClock(stat.Date, loc)
			stats = append(stats, &stat)
		}
		if err := rows.Err(); err != nil {
			return nil, fmt.Errorf("get time series stats: %w", err)
		}

		// * Imported weeks sum the source's days; imported months take its monthly unique
		// * count when the whole month is in range (§3.6, importedBuckets).
		return c.withImportedBuckets(ctx, siteID, stats, span, interval)
	}

	// * When filters are active, we cannot use the pre-aggregated daily_stats table
	// * because it has no dimension columns. Fall back to querying raw events.
	if len(filters) > 0 {
		query := fmt.Sprintf(`
			WITH day_series AS (
				SELECT generate_series(
					($2 AT TIME ZONE '%[1]s')::date,
					LEAST(($3 AT TIME ZONE '%[1]s')::date, (NOW() AT TIME ZONE '%[1]s')::date),
					'1 day'::interval
				)::date AS day
			),
			ordered_events AS (
				SELECT id, session_id, timestamp, duration, scroll_depth, visible_duration, engaged_duration,
					(timestamp AT TIME ZONE '%[1]s')::date as day,
					LAG(timestamp) OVER (PARTITION BY session_id ORDER BY timestamp, id) as prev_ts,
					LEAD(timestamp) OVER (PARTITION BY session_id ORDER BY timestamp, id) as next_ts
				FROM events
				WHERE site_id = $1 AND excluded = false AND cerberus_verdict_id IS NULL`+HeldSessionsExcludedPG("events.")+` AND event_name = 'pageview' AND timestamp >= $2 AND timestamp <= $3%[2]s
			),
			`+VisitMarksCTE+`,
			session_days AS (
				SELECT day, session_id, visit_no,
					COUNT(*) as event_count,
					`+VisitDurationExpr+` as duration,
					`+VisitSignalExpr+` as has_duration_signal,
					AVG(scroll_depth) as avg_scroll_depth,
					AVG(visible_duration) as avg_visible_duration
				FROM visit_marks
				GROUP BY 1, 2, 3
			),
			day_stats AS (
				SELECT day,
					SUM(event_count) as pageviews,
					COUNT(DISTINCT session_id) as visitors,
					COUNT(*) as visits,
					-- One row per (bucket, visit): COUNT(*) is the bucket's visit count.
					(COUNT(CASE WHEN event_count = 1 THEN 1 END)::float / NULLIF(COUNT(*), 0)) * 100 as bounce_rate,
					AVG(duration) FILTER (WHERE has_duration_signal) as avg_duration,
					AVG(avg_scroll_depth) as avg_scroll_depth,
					AVG(avg_visible_duration) as avg_visible_duration
				FROM session_days
				GROUP BY 1
			)
			SELECT
				ds.day AS date,
				COALESCE(d.pageviews, 0) AS pageviews,
				COALESCE(d.visitors, 0) AS visitors,
				d.visits,
				d.bounce_rate,
				d.avg_duration,
				d.avg_scroll_depth,
				d.avg_visible_duration
			FROM day_series ds
			LEFT JOIN day_stats d ON d.day = ds.day
			ORDER BY ds.day ASC
		`, tz, filterClause)

		args := append([]interface{}{siteID, startDate, endDate}, filterArgs...)
		rows, err := c.getDB().QueryContext(ctx, query, args...)
		if err != nil {
			return nil, fmt.Errorf("get time series stats: %w", err)
		}
		defer rows.Close()

		for rows.Next() {
			var stat DailyStat
			if err := rows.Scan(&stat.Date, &stat.Pageviews, &stat.Visitors, &stat.Visits, &stat.BounceRate, &stat.AvgDuration, &stat.AvgScrollDepth, &stat.AvgVisibleDuration); err != nil {
				return nil, fmt.Errorf("get time series stats: %w", err)
			}
			stat.Date = rebindWallClock(stat.Date, loc)
			stats = append(stats, &stat)
		}

		return stats, rows.Err()
	}

	// * Daily (no filters): generate a full series (one point per day) and LEFT JOIN to the
	// * per-day source + today's events so "Last 7 days" always returns 7 points even when some
	// * days have no activity. $4 = site timezone — used to compute "start of today" in the
	// * site's local time.
	// *
	// * Every past day is computed LIVE per site-local day by gap_stats below (the dashboard rollups
	// * this branch read for confirmed closed days were retired with their tables, PUL-17 Phase 2;
	// * daily_stats before them, D2), with the per-day statement the legacy daily_stats writer used
	// * (the same filters, visit marks, duration, bounce and visitor expressions over [day start,
	// * day end); its frozen copy is TestDaySeriesGapDaysEqualTheLegacyDailyStatsRow's oracle).
	// * gap_events keys every session to its site-local day, so a session crossing midnight is split
	// * exactly as the per-day writer split it, and each bucket is ONE row. A non-midnight start
	// * counts its first day whole, as the daily_stats row it used to read did.
	gapFrom := time.Date(startDate.In(loc).Year(), startDate.In(loc).Month(), startDate.In(loc).Day(), 0, 0, 0, 0, loc)
	gapStatsCTE := `gap_events AS (
			SELECT id, session_id || '|' || ((timestamp AT TIME ZONE $4)::date)::text AS session_id,
				(timestamp AT TIME ZONE $4)::date AS day,
				timestamp, duration, scroll_depth, visible_duration, engaged_duration
			FROM events
			WHERE site_id = $1 AND excluded = false AND cerberus_verdict_id IS NULL` + HeldSessionsExcludedPG("events.") + ` AND event_name = 'pageview'
				AND timestamp >= $5::timestamptz
				AND timestamp < LEAST((SELECT ts FROM site_today), ((($3 AT TIME ZONE $4)::date + 1)::timestamp AT TIME ZONE $4))
		),
		gap_ordered AS (
			SELECT *,
				LAG(timestamp) OVER (PARTITION BY session_id ORDER BY timestamp, id) as prev_ts,
				LEAD(timestamp) OVER (PARTITION BY session_id ORDER BY timestamp, id) as next_ts
			FROM gap_events
		),
		` + VisitMarksFrom("gap_ordered", "gap_marks") + `,
		gap_sessions AS (
			SELECT day, session_id, visit_no,
				COUNT(*) as events,
				` + VisitDurationExpr + ` as duration,
				` + VisitSignalExpr + ` as has_duration_signal,
				AVG(scroll_depth) as avg_scroll_depth,
				AVG(visible_duration) as avg_visible_duration
			FROM gap_marks
			GROUP BY day, session_id, visit_no
		),
		gap_stats AS (
			SELECT day as date,
				COALESCE(SUM(events), 0) as pageviews,
				COUNT(DISTINCT session_id) as visitors,
				COUNT(*) as visits,
				(COUNT(CASE WHEN events = 1 THEN 1 END)::float / NULLIF(COUNT(*), 0)) * 100 as bounce_rate,
				AVG(duration) FILTER (WHERE has_duration_signal) as avg_duration,
				AVG(avg_scroll_depth) as avg_scroll_depth,
				AVG(avg_visible_duration) as avg_visible_duration
			FROM gap_sessions
			GROUP BY day
		)`
	query := `
		WITH site_today AS (
			SELECT (date_trunc('day', NOW() AT TIME ZONE $4) AT TIME ZONE $4) AS ts
		),
		day_series AS (
			SELECT generate_series(
				($2 AT TIME ZONE $4)::date,
				LEAST(($3 AT TIME ZONE $4)::date, (NOW() AT TIME ZONE $4)::date),
				'1 day'::interval
			)::date AS day
		),
		` + gapStatsCTE + `,
		today_ordered AS (
			SELECT id, session_id, timestamp, duration, scroll_depth, visible_duration, engaged_duration,
				LAG(timestamp) OVER (PARTITION BY session_id ORDER BY timestamp, id) as prev_ts,
				LEAD(timestamp) OVER (PARTITION BY session_id ORDER BY timestamp, id) as next_ts
			FROM events
			WHERE site_id = $1 AND excluded = false AND cerberus_verdict_id IS NULL` + HeldSessionsExcludedPG("events.") + ` AND event_name = 'pageview'
				AND timestamp >= GREATEST($2, (SELECT ts FROM site_today)) AND timestamp <= $3
		),
		` + VisitMarksFrom("today_ordered", "today_marks") + `,
		today_sessions AS (
			SELECT session_id, visit_no,
				COUNT(*) as events,
				` + VisitDurationExpr + ` as duration,
				` + VisitSignalExpr + ` as has_duration_signal,
				AVG(scroll_depth) as avg_scroll_depth,
				AVG(visible_duration) as avg_visible_duration
			FROM today_marks
			GROUP BY session_id, visit_no
		),
		today_stats AS (
			SELECT
				(NOW() AT TIME ZONE $4)::date as date,
				COALESCE(SUM(events), 0) as pageviews,
				-- 🔴 DISTINCT session_id, not COUNT(*): this CTE now holds one row per
				-- VISIT, so a bare COUNT(*) would report today's visit count in the
				-- visitors column and silently disagree with every frozen daily_stats
				-- row beside it in the UNION below.
				COUNT(DISTINCT session_id) as visitors,
				COUNT(*) as visits,
				(COUNT(CASE WHEN events = 1 THEN 1 END)::float / NULLIF(COUNT(*), 0)) * 100 as bounce_rate,
				AVG(duration) FILTER (WHERE has_duration_signal) as avg_duration,
				AVG(avg_scroll_depth) as avg_scroll_depth,
				AVG(avg_visible_duration) as avg_visible_duration
			FROM today_sessions
		),
		combined AS (
			SELECT date, pageviews, visitors, visits, bounce_rate, avg_duration, avg_scroll_depth, avg_visible_duration FROM gap_stats
			UNION ALL
			SELECT date, pageviews, visitors, visits, bounce_rate, avg_duration, avg_scroll_depth, avg_visible_duration FROM today_stats
		)
		SELECT
			ds.day AS date,
			COALESCE(c.pageviews, 0) AS pageviews,
			COALESCE(c.visitors, 0) AS visitors,
			c.visits,
			-- Per-session metrics only exist over a population. A day with zero
			-- visitors (an empty series day, or a frozen daily_stats row holding an
			-- explicit 0) ships NULL for all four — the frozen table's legacy rows
			-- coalesced those to 0 and made "nobody came" read as "everyone bounced
			-- in zero seconds" (F11).
			CASE WHEN COALESCE(c.visitors, 0) > 0 THEN c.bounce_rate END AS bounce_rate,
			CASE WHEN COALESCE(c.visitors, 0) > 0 THEN c.avg_duration END AS avg_duration,
			CASE WHEN COALESCE(c.visitors, 0) > 0 THEN c.avg_scroll_depth END AS avg_scroll_depth,
			CASE WHEN COALESCE(c.visitors, 0) > 0 THEN c.avg_visible_duration END AS avg_visible_duration
		FROM day_series ds
		LEFT JOIN combined c ON c.date = ds.day
		ORDER BY ds.day ASC
	`

	rows, err := c.getDB().QueryContext(ctx, query, siteID, startDate, endDate, tz, gapFrom)
	if err != nil {
		return nil, fmt.Errorf("get time series stats: %w", err)
	}
	defer rows.Close()

	for rows.Next() {
		var stat DailyStat
		if err := rows.Scan(&stat.Date, &stat.Pageviews, &stat.Visitors, &stat.Visits, &stat.BounceRate, &stat.AvgDuration, &stat.AvgScrollDepth, &stat.AvgVisibleDuration); err != nil {
			return nil, fmt.Errorf("get time series stats: %w", err)
		}
		stat.Date = rebindWallClock(stat.Date, loc)
		stats = append(stats, &stat)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("get time series stats: %w", err)
	}

	// * An imported day adds its counts to its own point, with the source's per-day unique
	// * visitors — the same meaning as a native daily_stats row. Its rates stay NULL: the
	// * CASE above keys them on NATIVE visitors, so an imported-only day shows none (D2).
	return c.withImportedBuckets(ctx, siteID, stats, span, "day")
}

// withImportedBuckets merges the span's imported buckets into a native series, or returns it
// unchanged when nothing imported is in range.
func (c *Client) withImportedBuckets(ctx context.Context, siteID string, stats []*DailyStat, span *ImportedSpan, interval string) ([]*DailyStat, error) {
	if span == nil {
		return stats, nil
	}
	buckets, err := c.importedBuckets(ctx, siteID, span, interval)
	if err != nil {
		return nil, fmt.Errorf("get time series stats: %w", err)
	}
	mergeImportedSeries(stats, buckets)
	return stats, nil
}

// * DailyStat represents daily aggregated statistics.
// *
// * The four averages are POINTERS, and nil means "not measured" — an empty
// * bucket, or a bucket whose sessions carried no signal (until 21-10-2026 also a
// * public-scoped bucket the per-bucket privacy floor withheld; D8 removed it). Never coalesce them
// * back to 0: a 9,314-bucket minute series of fabricated zeros is how the F2
// * timeline leak read as "data" in the first place. See Stats above (F11).
type DailyStat struct {
	Date      time.Time `json:"date"`
	Pageviews int       `json:"pageviews"`
	Visitors  int       `json:"visitors"`
	// Visits is the bucket's VISIT count — the denominator "Pages / visit"
	// divides by (migration 164). A POINTER because NULL is a real answer: a
	// daily_stats row frozen before 164 has no visit count and can only get one
	// from a recompute. A consumer that finds nil must omit the ratio — falling
	// back to Visitors reports pages per PERSON, the very defect this exists to
	// stop.
	Visits             *int     `json:"visits"`
	BounceRate         *float64 `json:"bounce_rate"`
	AvgDuration        *float64 `json:"avg_duration"`
	AvgScrollDepth     *float64 `json:"avg_scroll_depth"`
	AvgVisibleDuration *float64 `json:"avg_visible_duration"`
}

// * GetCampaigns gets campaign statistics for a date range
func (c *Client) GetCampaigns(ctx context.Context, siteID string, startDate, endDate time.Time, limit int, filters []DimensionFilter) ([]*CampaignStat, error) {
	ctx, cancel := withTimeout(ctx, MediumQueryTimeout)
	defer cancel()
	span, err := c.importedSpan(ctx, siteID, startDate, endDate, filters, "campaign")
	if err != nil {
		return nil, fmt.Errorf("get campaigns: %w", err)
	}
	filterClause, filterArgs := BuildFilterClause(filters, 5)
	// * Campaigns keeps its historical divergences (any event with a utm_source
	// * counts, visitors-ranked) while its rates share the headline's pageview-
	// * session definitions: slice membership comes from utm events, session
	// * properties from the pageview set, LEFT-joined so a utm-only session
	// * stays counted with NULL (unmeasured) rates.
	campaignsSide := importedCampaigns
	var query string
	var args []interface{}
	query, args = breakdown{
		native: fmt.Sprintf(`
	WITH ordered_events AS (
		SELECT id, session_id, timestamp, duration, visible_duration, engaged_duration,
			LAG(timestamp) OVER (PARTITION BY session_id ORDER BY timestamp, id) as prev_ts,
			LEAD(timestamp) OVER (PARTITION BY session_id ORDER BY timestamp, id) as next_ts
		FROM events
		WHERE site_id = $1 AND excluded = false AND cerberus_verdict_id IS NULL`+HeldSessionsExcludedPG("events.")+` AND event_name = 'pageview' AND timestamp >= $2 AND timestamp <= $3%s
	),
	%s,
	%s,
	-- Campaigns' slice is the only one drawn from a DIFFERENT event population
	-- than the visit numbering: any event carrying a utm_source counts, while
	-- visits are numbered over pageviews. So a utm event is attributed to the
	-- visit whose time span contains it. LEFT JOIN throughout: a utm-only
	-- session (no pageview, hence no visit) keeps its visitor count and reports
	-- NULL — unmeasured — rates, exactly as before.
	visit_spans AS (
		SELECT session_id, visit_no, MIN(timestamp) as t0, MAX(timestamp) as t1
		FROM visit_marks
		GROUP BY session_id, visit_no
	),
	slice AS (
		SELECT
			e.utm_source,
			COALESCE(e.utm_medium, '') as utm_medium,
			COALESCE(e.utm_campaign, '') as utm_campaign,
			COALESCE(e.utm_term, '') as utm_term,
			COALESCE(e.utm_content, '') as utm_content,
			e.session_id,
			vs.visit_no,
			COALESCE(MIN(e.visitor_id), e.session_id) as vkey,
			COUNT(*) as slice_pageviews
		FROM events e
		LEFT JOIN visit_spans vs
			ON vs.session_id = e.session_id AND e.timestamp BETWEEN vs.t0 AND vs.t1
		WHERE e.site_id = $1 AND e.excluded = false AND e.cerberus_verdict_id IS NULL`+HeldSessionsExcludedPG("e.")+` AND e.timestamp >= $2
		  AND e.timestamp <= $3
		  AND e.utm_source IS NOT NULL AND e.utm_source != ''%s
		GROUP BY 1, 2, 3, 4, 5, e.session_id, vs.visit_no
	)
	SELECT sl.utm_source, sl.utm_medium, sl.utm_campaign, sl.utm_term, sl.utm_content,
		COUNT(DISTINCT sl.vkey) as visitors,
		SUM(sl.slice_pageviews)::bigint as pageviews,
		(COUNT(*) FILTER (WHERE s.event_count = 1))::float / NULLIF(COUNT(s.session_id), 0) * 100 as bounce_rate,
		AVG(s.duration) FILTER (WHERE s.has_duration_signal) as avg_duration
	FROM slice sl
	LEFT JOIN visits s ON s.session_id = sl.session_id AND s.visit_no = sl.visit_no
	GROUP BY 1, 2, 3, 4, 5`, filterClause, VisitMarksCTE, VisitPropsCTE, filterClause),
		keys:     []string{"utm_source", "utm_medium", "utm_campaign", "utm_term", "utm_content"},
		counts:   []string{"visitors", "pageviews"},
		measured: []string{"bounce_rate", "avg_duration"},
		orderBy:  `visitors DESC`,
		limit:    `LIMIT $4`,
	}.query(span, campaignsSide, append([]interface{}{siteID, startDate, endDate, limit}, filterArgs...))
	rows, err := c.getDB().QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("get campaigns: %w", err)
	}
	defer rows.Close()

	var campaigns []*CampaignStat
	for rows.Next() {
		var s CampaignStat
		var bounce, dur sql.NullFloat64
		if err := rows.Scan(append([]any{&s.Source, &s.Medium, &s.Campaign, &s.Term, &s.Content, &s.Visitors, &s.Pageviews, &bounce, &dur}, sourcesDest(span, &s.Sources)...)...); err != nil {
			return nil, fmt.Errorf("get campaigns: %w", err)
		}
		s.BounceRate = nullFloatPtr(bounce)
		s.AvgDuration = nullFloatPtr(dur)
		campaigns = append(campaigns, &s)
	}

	return campaigns, rows.Err()
}

// * EventPropertyKey represents a distinct property key for a given event name
type EventPropertyKey struct {
	Key   string `json:"key"`
	Count int    `json:"count"`
}

// * EventPropertyValue represents a property value breakdown for a given event name + key
type EventPropertyValue struct {
	Value string `json:"value"`
	Count int    `json:"count"`
}

// * GetEventPropertyKeys returns distinct property keys for a given event name
// *
// * filters are the page's own filters, applied to the event rows as GetGoalCounts applies them, so
// * an event's keys are counted over the same rows as its count on the goals card. The caller
// * strips any event_name filter first: this read's event is its eventName argument. The
// * lateral's one column is `key`, which no filter column is called (BuildFilterClause writes
// * its columns unqualified), so each resolves to events.
func (c *Client) GetEventPropertyKeys(ctx context.Context, siteID, eventName string, startDate, endDate time.Time, filters []DimensionFilter) ([]*EventPropertyKey, error) {
	ctx, cancel := withTimeout(ctx, MediumQueryTimeout)
	defer cancel()
	filterClause, filterArgs := BuildFilterClause(filters, 5)
	query := `
		SELECT key, COUNT(*) as count
		FROM events, jsonb_object_keys(properties) AS key
		WHERE site_id = $1 AND excluded = false AND cerberus_verdict_id IS NULL` + HeldSessionsExcludedPG("events.") + ` AND event_name = $2 AND timestamp >= $3 AND timestamp <= $4
			AND properties != '{}'::jsonb` + filterClause + `
		GROUP BY key
		-- A total, byte-ordered sort: ties on count are broken by the key's bytes (COLLATE "C"),
		-- the same order ClickHouse's String comparison gives, so both engines return the same
		-- rows in the same order and the same keys survive LIMIT 50 (the ClickHouse shadow
		-- measured swapped tied rows in production, 04-10-2026).
		ORDER BY count DESC, key COLLATE "C"
		LIMIT 50
	`

	args := append([]interface{}{siteID, eventName, startDate, endDate}, filterArgs...)
	rows, err := c.getDB().QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("get event property keys: %w", err)
	}
	defer rows.Close()

	var keys []*EventPropertyKey
	for rows.Next() {
		var k EventPropertyKey
		if err := rows.Scan(&k.Key, &k.Count); err != nil {
			return nil, fmt.Errorf("get event property keys: scan: %w", err)
		}
		keys = append(keys, &k)
	}
	return keys, rows.Err()
}

// * GetEventPropertyValues returns value breakdown for a given event name + property key
// *
// * filters: the page's own filters on the event rows, as GetEventPropertyKeys takes them.
func (c *Client) GetEventPropertyValues(ctx context.Context, siteID, eventName, propKey string, startDate, endDate time.Time, limit int, filters []DimensionFilter) ([]*EventPropertyValue, error) {
	ctx, cancel := withTimeout(ctx, MediumQueryTimeout)
	defer cancel()
	filterClause, filterArgs := BuildFilterClause(filters, 7)
	query := `
		SELECT (properties->>$3) COLLATE "C" AS value, COUNT(*) AS count
		FROM events
		WHERE site_id = $1 AND excluded = false AND cerberus_verdict_id IS NULL` + HeldSessionsExcludedPG("events.") + ` AND event_name = $2 AND timestamp >= $4 AND timestamp <= $5
			AND properties ? $3` + filterClause + `
		GROUP BY value
		-- Total, byte-ordered sort (see GetEventPropertyKeys); a NULL value sorts last, as it
		-- does in ClickHouse's ascending order. The collation sits on the SELECT expression
		-- because ORDER BY resolves an output alias only as a bare name: "value COLLATE ..."
		-- there would look for an input column named value and fail. Grouping is unchanged:
		-- the database collation is deterministic, so equality is byte equality either way.
		ORDER BY count DESC, value NULLS LAST
		LIMIT $6
	`

	args := append([]interface{}{siteID, eventName, propKey, startDate, endDate, limit}, filterArgs...)
	rows, err := c.getDB().QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("get event property values: %w", err)
	}
	defer rows.Close()

	var values []*EventPropertyValue
	for rows.Next() {
		var v EventPropertyValue
		if err := rows.Scan(&v.Value, &v.Count); err != nil {
			return nil, fmt.Errorf("get event property values: scan: %w", err)
		}
		values = append(values, &v)
	}
	return values, rows.Err()
}
