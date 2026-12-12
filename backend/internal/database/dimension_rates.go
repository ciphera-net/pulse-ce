package database

import (
	"database/sql"
	"fmt"
	"strconv"
	"strings"
)

// * Per-dimension VISIT rates (bounce_rate, avg_duration) for the dashboard
// * dimension queries. Design: an internal note §1,
// * re-keyed to visits by an internal note
// *
// * The one rule that matters here: bounce and duration have EXACTLY ONE
// * definition estate-wide (the F16 lesson — two definitions of the same
// * metric will eventually disagree on a dashboard). The three expression
// * constants below ARE that definition: every query in the product — the
// * headline, the twelve dimension breakdowns, campaigns, all four time-series
// * branches and the daily_stats writer — composes these literals rather than
// * spelling the arithmetic again.

// * VisitBoundaryPredicate is TRUE on the first pageview of a visit.
// *
// * A VISIT is a maximal run of pageviews whose consecutive gaps are <= 1800s,
// * bounded by the day (prev_ts is per session_id, and session_id rotates at the
// * site's local midnight — so visit ⊆ session ⊆ month, decision D1).
// * Strictly `> 1800`: a gap of exactly 30 minutes continues the visit.
const VisitBoundaryPredicate = `prev_ts IS NULL OR EXTRACT(EPOCH FROM timestamp - prev_ts) > 1800`

// * VisitNumberExpr labels every row with which visit of its session it belongs to.
// * A running count of boundaries is the standard sessionisation idiom: the ordinal
// * only ever increments, so rows sharing (session_id, visit_no) are exactly one visit.
// *
// * 🔴 D3 (02-10-2026 PULSE-224 review, spec §5.3): `, id` is the deterministic tie-break for two
// * events sharing one microsecond timestamp in the same session — `events.id` is a strictly
// * increasing sequence, so it always has a value and never ties itself. Without it, which row
// * Postgres treats as "first" in a timestamp tie is whatever the scan happens to hand the window
// * function, and that answer can differ between two equivalent query SHAPES over the same rows
// * (measured: a per-card query and the Today single pass disagreeing on a visit's entry page,
// * exit page and avg_duration for exactly this reason). Every CTE that composes this expression
// * (directly or via VisitMarksCTE/VisitMarksFrom) must therefore select `id` from `events` —
// * TestEveryVisitNumberCTESelectsID pins it.
const VisitNumberExpr = `SUM(CASE WHEN ` + VisitBoundaryPredicate + ` THEN 1 ELSE 0 END)
					OVER (PARTITION BY session_id ORDER BY timestamp, id ROWS UNBOUNDED PRECEDING)`

// * LegacyPageTimeExpr is the best available estimate of time-on-page for a row written by
// * a tracker OLDER than v1.2.0 — one that never measured engaged time. Its `duration` is
// * wall-clock since load (sleep, a closed lid and an abandoned tab all counted) and its
// * `visible_duration` is visible time (a system sleep fires no visibilitychange, so it
// * counts sleep too when the tab was in front). The bound is therefore the smaller of the
// * two, capped at the 1800 s that also defines a visit's inactivity limit. NULL when the
// * row carries no beacon at all — LEAST() skips NULLs, which is why the guard is spelled out:
// * without it a beacon-less row would read as a 1800-second page.
// *
// * This is an instrument boundary, not a fix: the rows it applies to are the ones the
// * audit found reporting 8 h 29 m for a page nobody was looking at. It bounds them; it
// * cannot recover what was never measured. Rows from v1.2.0 onwards carry
// * engaged_duration and never reach this expression.
// * Audit: an internal note
const LegacyPageTimeExpr = `CASE WHEN duration IS NULL THEN NULL ELSE LEAST(duration, visible_duration, 1800) END`

// * RowDwellExpr is what ONE row says about its own time: the engaged seconds the tracker
// * measured (v1.2.0 and later), else the bounded legacy estimate, else NULL. It consults no
// * neighbouring row, so it is the honest per-row answer wherever a gap is not available or
// * not meaningful — the visitor trail's per-step dwell, and the last page of a visit.
// *
// * 🔑 It exists so that the trail and the headline cannot drift apart. Before 04-09-2026 the
// * trail selected the raw `duration` column and rendered it as dwell, so a page a sleeping
// * laptop had open showed 4h47m next to a dashboard reporting six seconds for the same visit.
const RowDwellExpr = `COALESCE(engaged_duration, ` + LegacyPageTimeExpr + `)`

// * NextGapExpr is the seconds from this pageview to the next one in the same session, or
// * NULL for the session's last pageview. Requires `next_ts` (LEAD over the session) in the
// * ordered_events CTE — TestEveryDurationComposerCarriesNextTs pins that every composer
// * selects it.
const NextGapExpr = `EXTRACT(EPOCH FROM next_ts - timestamp)`

// * PageTimeExpr is the seconds a person spent on ONE pageview, and the single definition
// * every duration figure in the product is built from (F16: one definition per metric).
// *
// *   - If the next pageview of the session came within the visit (gap <= 1800 s), the time
// *     on this page is the measured engaged time when the row has one, else the bounded
// *     legacy estimate, else the gap itself — and never MORE than the gap, because the
// *     next page had already begun.
// *   - Otherwise (the visit's last page) it is the measured engaged time, else the
// *     bounded legacy estimate, else NULL: a last page with no beacon is unmeasured.
// *
// * What this replaces (the 26-08 expression: first row's beacon + each in-visit gap) had
// * two defects the audit measured on production. The first pageview of a SECOND visit in a
// * session hit the `gap > 1800 THEN 0` arm before its own beacon was read, publishing a
// * 0-second visit that the signal predicate still called measured (100 such visits in
// * 14 days; the reported 5m46s is exactly (3 + 0 + 1035) / 3). And a
// * multi-page visit counted its first page twice — beacon AND first gap — while its last
// * page's beacon was never read (multi-page mean 566 s vs 707 s honest). Attributing time
// * to the page it was spent on, with the gap as the ceiling, removes both.
// *
// * 🔴 The gap is computed with LEAD, so a page's time lands in the bucket THAT PAGE is in,
// * not the bucket of the pageview that followed it. TestPageTimeLandsInItsOwnBucket pins it.
const PageTimeExpr = `CASE
					WHEN next_ts IS NOT NULL AND ` + NextGapExpr + ` <= 1800
						THEN LEAST(COALESCE(` + RowDwellExpr + `, ` + NextGapExpr + `), ` + NextGapExpr + `)
					ELSE ` + RowDwellExpr + `
				END`

// * VisitDurationExpr sums a visit's time on its pages. SUM skips NULLs, so an unmeasured
// * last page contributes nothing rather than zero; a visit whose every page is unmeasured
// * sums to NULL and is kept out of the average by VisitSignalExpr.
const VisitDurationExpr = `SUM(` + PageTimeExpr + `)`

// * VisitSignalExpr decides whether a visit's duration was MEASURED at all —
// * unmeasured is NULL and excluded from the average, never a zero (F11). Measured means
// * at least one page carried a time: a beacon (engaged or legacy) or an in-visit gap.
// *
// * 🔴 It is spelled in terms of PageTimeExpr on purpose. The 26-08 predicate tested
// * `duration IS NOT NULL` directly and so called a visit measured whose only beacon the
// * duration expression had just thrown away (the second-visit defect above) — the
// * two constants disagreed about what a measurement was. Deriving the signal from the
// * same expression that produces the number makes that disagreement unrepresentable.
const VisitSignalExpr = `BOOL_OR((` + PageTimeExpr + `) IS NOT NULL)`

// * VisitorVisitDurationExpr and VisitorVisitSignalExpr are VisitDurationExpr and VisitSignalExpr for a visit whose
// * rows include custom events: the Visitors surface numbers its visits over EVERY event (a custom event bridges a
// * pause between pages), so its visit_marks hold clicks, outbound links and goals beside the pageviews. Only a
// * pageview row carries a page's time, and its next_ts must be the session's next PAGEVIEW (visitorNextPageviewPG),
// * as PageTimeExpr defines it. Summed over every row, a custom event fired while a page was read cut that page at the
// * event and added its own gap: a visit whose pages hold 14 s and 116 s read 30 s, its first-to-last span (ask 32,
// * 03-12-2026, an internal note). The ClickHouse twins are
// * chVisitorPageviewWindow and chVisitorPageTimeExpr (visitors_ch_seam.go).
const VisitorVisitDurationExpr = `SUM(CASE WHEN event_name = 'pageview' THEN ` + PageTimeExpr + ` END)`

// * VisitorVisitSignalExpr: a visit is measured when one of its PAGES carries a time.
const VisitorVisitSignalExpr = `BOOL_OR(event_name = 'pageview' AND (` + PageTimeExpr + `) IS NOT NULL)`

// * VisitMarksCTE numbers the visits inside each session. `SELECT *` carries whatever
// * dimension columns the caller's ordered_events selected, so one literal serves every
// * query shape.
const VisitMarksCTE = `visit_marks AS (
			SELECT *, ` + VisitNumberExpr + ` AS visit_no
			FROM ordered_events
		)`

// * VisitMarksFrom is VisitMarksCTE over a differently-named source CTE, for the
// * queries that do not call theirs `ordered_events` (the day-default series reads
// * `today_ordered`). Same expression, so the definition still lives in one place.
func VisitMarksFrom(src, alias string) string {
	return alias + ` AS (
			SELECT *, ` + VisitNumberExpr + ` AS visit_no
			FROM ` + src + `
		)`
}

// * VisitPropsCTE computes whole-VISIT properties: bounce = exactly one pageview in the
// * visit; duration and its measured-ness per the constants above.
const VisitPropsCTE = `visits AS (
			SELECT session_id, visit_no,
				COUNT(*) as event_count,
				` + VisitDurationExpr + ` as duration,
				` + VisitSignalExpr + ` as has_duration_signal
			FROM visit_marks
			GROUP BY session_id, visit_no
		)`

// * dimensionRatesSpec parameterizes the shared two-level dimension query so
// * the twelve standard dimension functions cannot drift apart the way
// * hand-copied SQL has before (the siteColumns lesson).
type dimensionRatesSpec struct {
	// selectExprs: the aliased output expressions, e.g. `COALESCE(browser, 'Unknown') as browser`.
	selectExprs string
	// outCols: how the outer query references them, e.g. `sl.browser` or `sl.city, sl.country`.
	outCols string
	// nDims: how many expressions selectExprs contains (drives positional GROUP BYs).
	nDims int
	// rawCols: the raw event columns those expressions read, carried through ordered_events.
	rawCols string
	// extraWhere: hide/filter clauses appended to the base predicate (which is
	// inlined in the template so the conviction-filter lint can SEE it).
	extraWhere string
	// orderBy: verbatim ORDER BY body, e.g. `pageviews DESC`.
	orderBy string
	// limit: verbatim limit clause (`LIMIT $4`) or empty.
	limit string
}

// * dimensionRatesQuery assembles:
// *   ordered_events — the filtered pageview set with LAG for gap math;
// *   visit_marks    — every row labelled with its visit ordinal (VisitMarksCTE);
// *   visits         — whole-VISIT properties (VisitPropsCTE, shared semantics);
// *   slice          — per (dimension value, visit): membership + pageview count +
// *                    the visitor key (COALESCE(MIN(visitor_id), session_id), 163).
// * visitors deduplicates PEOPLE per dimension value across the range (monthly
// * visitor hash; pre-rollout rows fall back to their session hash), while
// * bounce/duration are per VISIT: membership = ≥1 matching pageview in that visit, and
// * the rates describe those member visits' WHOLE-visit behaviour.
// *
// * 🔑 The slice key gained visit_no. Grouping the slice by session alone while the
// * rates came from visits would join one slice row to N visit rows and multiply both
// * the denominator and the pageview sum — the join key and the rate key must be the
// * same tuple.
func dimensionRatesQuery(s dimensionRatesSpec) string {
	q, _ := dimensionRatesBreakdown(s).query(nil, nil, nil)
	return q
}

// * dimensionRatesBreakdown is dimensionRatesQuery split where the imported-history seam
// * needs it (imported.go, rule 5): the aggregate without its ORDER BY and LIMIT, which a
// * merged read applies only after imported rows are added. With no span, breakdown.query
// * reassembles exactly dimensionRatesQuery.
func dimensionRatesBreakdown(s dimensionRatesSpec) breakdown {
	keys := make([]string, s.nDims)
	for i := range keys {
		keys[i] = strconv.Itoa(i + 1)
	}
	dimKeys := strings.Join(keys, ", ")
	var names []string
	for _, col := range strings.Split(s.outCols, ",") {
		names = append(names, strings.TrimPrefix(strings.TrimSpace(col), "sl."))
	}
	return breakdown{
		native: fmt.Sprintf(`
		WITH ordered_events AS (
			SELECT id, session_id, visitor_id, timestamp, duration, visible_duration, engaged_duration, %s,
				LAG(timestamp) OVER (PARTITION BY session_id ORDER BY timestamp, id) as prev_ts,
				LEAD(timestamp) OVER (PARTITION BY session_id ORDER BY timestamp, id) as next_ts
			FROM events
			WHERE site_id = $1 AND excluded = false AND cerberus_verdict_id IS NULL`+HeldSessionsExcludedPG("events.")+` AND event_name = 'pageview' AND timestamp >= $2 AND timestamp <= $3%s
		),
		%s,
		%s,
		slice AS (
			SELECT %s, session_id, visit_no, COALESCE(MIN(visitor_id), session_id) as vkey, COUNT(*) as slice_pageviews
			FROM visit_marks
			GROUP BY %s, session_id, visit_no
		)
		SELECT %s,
			SUM(sl.slice_pageviews)::bigint as pageviews,
			COUNT(DISTINCT sl.vkey) as visitors,
			(COUNT(*) FILTER (WHERE s.event_count = 1))::float / NULLIF(COUNT(*), 0) * 100 as bounce_rate,
			AVG(s.duration) FILTER (WHERE s.has_duration_signal) as avg_duration
		FROM slice sl
		JOIN visits s USING (session_id, visit_no)
		GROUP BY %s`, s.rawCols, s.extraWhere, VisitMarksCTE, VisitPropsCTE, s.selectExprs, dimKeys, s.outCols, dimKeys),
		keys:     names,
		counts:   []string{"pageviews", "visitors"},
		measured: []string{"bounce_rate", "avg_duration"},
		orderBy:  s.orderBy,
		limit:    s.limit,
	}
}

// * nullFloatPtr converts a scanned nullable rate into the struct's *float64 —
// * NULL stays nil (unmeasured), never coalesced to 0.
func nullFloatPtr(v sql.NullFloat64) *float64 {
	if !v.Valid {
		return nil
	}
	f := v.Float64
	return &f
}
