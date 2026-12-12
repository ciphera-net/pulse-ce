package database

import (
	"fmt"
	"strings"

	"github.com/ciphera/pulse-backend/internal/analytics/chevents"
)

// ─── Dashboard rollups: the ClickHouse dashboard statement (PULSE-236) ────────────────────────
//
// This is the ClickHouse twin of today_single_pass_sql.go's buildTodaySinglePassQuery: the SAME
// derivation (one scan, visit marks once, visits aggregated once, every card derived from
// `visits`/`nu`), engine-translated and generalised from "Today only" to an arbitrary
// [start, end] site-local range. It produces the IDENTICAL tagged result shape —
// t(card, ord, k1..k5, ts, n1..n5, f1..f4) — so database.ScanTodaySinglePassRows (the exported
// twin of scanTodaySinglePass) maps a ClickHouse *sql.Rows exactly the way it maps a Postgres
// one. Nothing in the Go-side mapping is engine-specific; only the SQL text and the bind
// mechanism differ.
//
// 🔴 FOUR STATEMENTS, NOT ONE — a correctness-forced change, measured, not stylistic. The first
// draft of this file was a single `WITH ev AS (...), marks AS (...), visits AS (...), nu AS
// (...), ... SELECT ...` exactly mirroring the Postgres statement's shape. ClickHouse's `WITH` is
// NOT materialized (unlike a Postgres `AS MATERIALIZED` CTE) — every reference to `marks`/
// `visits`/`nu` re-inlines the ENTIRE upstream derivation, and this statement references them
// a dozen-plus times (every dimension block, pages, entry/exit, campaigns, scroll, the two series
// arms). That measured as: default `max_expanded_ast_elements` (500000) exceeded outright: raising
// it to 5×10^7 traded that failure for `TOO_MANY_QUERY_PLAN_OPTIMIZATIONS` (limit 10000) after
// 13.9s of planning alone, on a QUERY WITH NO ROWS YET. So `ch_marks`/`ch_marks_narrow`/
// `ch_visits`/`ch_nu` are real ClickHouse TEMPORARY TABLEs (connection-scoped, dropped on
// disconnect — a `database/sql` `*sql.Conn` pinned for the request's lifetime, never a bare
// `*sql.DB` call, which may hand back a different pooled connection per statement), created in
// order by TodaySinglePassClickHouseSetupSQL, with TodaySinglePassClickHouseSQL then reading them
// as plain tables. This is MORE faithful to "one scan, computed once" than the inlined version
// was, not less: each of ev/marks/visits/nu is now LITERALLY computed once, stored, and reused,
// rather than textually duplicated and re-executed at every reference.
//
// 🔴 `toString(id)`, never bare `id`, in every window's final D3 tie-break ORDER BY — a SQL-text
// requirement, not a schema one (internal/cdc/schema.sql types `pulse.events.id` UUID, matching
// Postgres's own column, and this statement does not ask the CDC stream to change that). The two
// engines' NATIVE UUID comparisons disagree: Postgres's `uuid` type sorts byte-for-byte in the
// same order as its canonical text form, but ClickHouse's `UUID` type sorts by its own internal
// two-UInt64 layout, a DIFFERENT order (measured at the prompt: ORDER BY toUUID(x) put
// 'f47ac10b-...' before 'a0eebc99-...'; ORDER BY x::String put them the other way, matching
// Postgres). A same-microsecond tie (D3's own named scenario) resolved to a DIFFERENT winning
// event under each engine with a bare `id` ORDER BY — entry_path/exit_path disagreed outright —
// and resolved identically once every such ORDER BY cast it with toString() first
// (TestCHDashboardSameMicrosecondTieBreak pins this against the real UUID-typed column).
// `site_id`/`cerberus_verdict_id` need no such cast: they are
// only ever compared for EQUALITY or IS NULL, never ordered, and equality is byte-identity
// regardless of which order a type sorts under.
//
// Deliberate departures from the Postgres statement, each one documented at its own site below:
//
//   - uniqExact, never an HLL sketch. The Postgres statement's HLLAddAggExpr/HLLCardinalityExpr
//     exist ONLY to type-match a UNION against the (always-empty, `WHERE false`) rollup tables
//     dashboard_daily/dimension_daily — a plumbing artefact of a statement that was shelved before
//     shipping (PULSE-236 step 1). ClickHouse has no such rollup table to union against, and the
//     thing this statement must match byte-for-byte is the REAL per-card path
//     (COUNT(DISTINCT vkey) — exact, see stats.go's raw-arm GetStatsForDateRange), not the
//     shelved statement's own approximation. uniqExact matches that exactly, at every scale.
//   - No "_today UNION dashboard_daily/dimension_daily WHERE false" scaffolding anywhere: every
//     card is computed directly over the requested range in one aggregation, because there is no
//     separate rollup store on the ClickHouse side to merge against.
//   - Two coarseness bits, not one. The Postgres statement only ever needed "is this visit
//     uniform across the HOUR it happened in" because a pure period=today request is one day. A
//     general range needs the same question at DAY grain too (a visit spanning two hours of the
//     SAME site-local day is still uniform for the day series even though it is not for the hour
//     series), so `chg`/`vmask` here carry one bit per raw dimension plus one for hour plus one
//     for day — chDayBit, alongside the shared todaySinglePassHourBit.
//   - The series grid's upper bound is in.SeriesEnd as resolved by the CALLER (internal/api) —
//     never a second, independently-evaluated "now" on the ClickHouse side. The Postgres
//     statement re-applies LEAST($5, NOW()) in SQL on top of an already-now-clamped Go value;
//     doing that AGAIN here would let the two engines resolve "now" a few milliseconds apart for
//     the exact same request, which is a correctness hazard the exactness contract (same
//     snapshot, same answer) exists to rule out, not a feature worth reproducing.

// chRawCols is todaySinglePassRawCols, unchanged — the column list is pure data, not SQL dialect.
// Shared, not copied, so the two engines can never drift on WHICH columns define uniformity.
var chRawCols = todaySinglePassRawCols

// chDayBit is the series_day coarseness bit, one past chHourBit (todaySinglePassHourBit) in the
// shared bit layout — see the package doc above for why a general range needs both.
var chDayBit = todaySinglePassHourBit << 1

// chEpochDiff is EXTRACT(EPOCH FROM later - earlier)'s ClickHouse twin: the exact fractional
// seconds between two DateTime64(6) instants, computed from the same microsecond integers
// Postgres's own timestamptz subtraction is exact over — never dateDiff('second', ...), which
// truncates to whole seconds and would silently shift the 1800s visit-boundary/gap tests for any
// non-integer-second gap.
func chEpochDiff(later, earlier string) string {
	return fmt.Sprintf("((toUnixTimestamp64Micro(%s) - toUnixTimestamp64Micro(%s)) / 1000000.)", later, earlier)
}

// chVisitBoundaryPredicate is VisitBoundaryPredicate's ClickHouse twin (dimension_rates.go's
// Postgres original uses EXTRACT(EPOCH FROM ...), not portable as-is).
const chVisitBoundaryPredicateTpl = `prev_ts IS NULL OR %s > 1800`

func chVisitBoundaryPredicate() string {
	return fmt.Sprintf(chVisitBoundaryPredicateTpl, chEpochDiff("timestamp", "prev_ts"))
}

func chNextGapExpr() string { return chEpochDiff("next_ts", "timestamp") }

// chDayNextTsExpr/chDayNextGapExpr/chDayPageTimeExpr are the DAY-SERIES-ONLY twins of next_ts/
// chNextGapExpr/chPageTimeExpr — see their doc comment below for why the day series (and ONLY the
// day series) needs a second "next" pointer that is NULLed across a site-local-midnight boundary.
func chDayNextTsExpr(tzLiteral string) string {
	return fmt.Sprintf(`(CASE WHEN next_ts IS NOT NULL AND toStartOfDay(toTimeZone(next_ts, %[1]s)) = toStartOfDay(toTimeZone(timestamp, %[1]s)) THEN next_ts ELSE NULL END)`, tzLiteral)
}

func chDayNextGapExpr() string { return chEpochDiff("day_next_ts", "timestamp") }

// chDayPageTimeExpr is chPageTimeExpr's own shape, verbatim, with every `next_ts`/chNextGapExpr()
// reference swapped for day_next_ts/chDayNextGapExpr() — see buildCHMarksSQL's doc comment on
// `day_next_ts` for why this second page-time column exists and where it is (and is not) used.
func chDayPageTimeExpr() string {
	gap := chDayNextGapExpr()
	return fmt.Sprintf(`CASE
					WHEN day_next_ts IS NOT NULL AND %s <= 1800
						THEN least(coalesce(%s, %s), %s)
					ELSE %s
				END`, gap, chRowDwellExpr(), gap, gap, chRowDwellExpr())
}

// chLegacyPageTimeExpr/chRowDwellExpr/chPageTimeExpr are LegacyPageTimeExpr/RowDwellExpr/
// PageTimeExpr's ClickHouse twins: same three-tier definition (engaged, else the bounded legacy
// estimate, else the inter-page gap, capped at the gap). coalesce() is portable; least() is NOT,
// by construction, independent of which ClickHouse version or setting is live — corrected after
// a production check of a 204-day range found ClickHouse ≠ Postgres on the earliest days it
// covered. Root cause, confirmed on data: Postgres's LEAST() IGNORES a NULL argument
// (LEAST(duration, NULL, 1800) = LEAST(duration, 1800)) — the opposite of what the old version
// of this comment claimed when it called least()/coalesce() "already portable". Production
// carries 2,188 rows with `duration` NOT NULL and `visible_duration` NULL (a tracker older than
// v1.2.0, newest 2026-04-28, before visible_duration existed at all); on any ClickHouse server
// where least() PROPAGATES a NULL argument instead of ignoring it, every one of them silently
// goes from a measured LEAST(duration, 1800) on Postgres to an unmeasured NULL on ClickHouse
// alone — and no fixture in the equivalence suite had ever carried that exact combination, so
// every prior pass of it stayed green regardless.
//
// 🔑 MEASURED (03-10-2026) — this is NOT a fixed engine fact, which is exactly why the fix does
// not rely on it: ClickHouse PR #65519 (merged 24.12) flipped least()/greatest()'s OWN default
// to ignore a NULL argument, matching Postgres; the production-pinned tag (25.8.33.6, well past
// 24.12) already ignores one BY DEFAULT in a bare reproduction. The pre-fix PROPAGATING
// behaviour this comment describes is real and reproducible on this exact tag, but only under
// the setting that restores it, `least_greatest_legacy_null_behavior = 1` (confirmed directly at
// a live 25.8.33.6 prompt — see today_single_pass_ch_null_semantics_test.go's header comment for
// the exact queries). Whether production's actual server carries that setting (a `compatibility`
// override surviving a staged upgrade is the ordinary way a recent tag ends up on it) was not
// re-confirmed here and is worth checking directly
// (`SELECT value FROM system.settings WHERE name = 'least_greatest_legacy_null_behavior'`) — but
// the fix below is correct, and costs nothing, under EITHER convention, so it does not wait on
// that answer.
//
// The fix: coalesce visible_duration onto `duration` — the OTHER argument already present in the
// same least() call — before it reaches least(), so a NULL visible_duration becomes a value that
// cannot change the minimum, exactly reproducing LEAST()'s "ignore it" rule regardless of which
// NULL convention the engine it runs on happens to have active.
func chLegacyPageTimeExpr() string {
	return "CASE WHEN duration IS NULL THEN NULL ELSE least(duration, coalesce(visible_duration, duration), 1800) END"
}
func chRowDwellExpr() string {
	return fmt.Sprintf("coalesce(engaged_duration, %s)", chLegacyPageTimeExpr())
}

// CHPageTimeExpr is chPageTimeExpr for the other ClickHouse packages: the ONE ClickHouse spelling
// of PageTimeExpr (the per-day state builder used to carry its own byte-identical copy,
// dsPageTimeExpr, until Phase 4 step 4 collapsed the two — the F16 lesson: two definitions of one
// metric eventually disagree). It reads the row's next_ts, timestamp and the three duration
// measures, whatever FROM supplied them (chevents.Source).
func CHPageTimeExpr() string { return chPageTimeExpr() }

// chPageTimeExpr's own least(coalesce(RowDwell, gap), gap) call is NOT a second instance of the
// same bug: `gap` only ever reaches this branch when the surrounding CASE's WHEN has already
// proven next_ts IS NOT NULL, which makes chNextGapExpr() (an EXTRACT-equivalent over two
// non-nullable timestamp columns) itself non-NULL — so coalesce(RowDwell, gap) can never be NULL
// either, regardless of whether RowDwell is. Both of least()'s arguments here are guaranteed
// non-NULL by construction, so there is no NULL for ClickHouse's own convention — whichever one
// is active — to propagate, and ClickHouse's and Postgres's LEAST/least agree trivially.
// TestCHPageTimeExprLeastArgumentsAreNeverNullByConstruction pins this directly, under the
// legacy NULL-propagating convention, rather than leaving it asserted here only.
func chPageTimeExpr() string {
	gap := chNextGapExpr()
	return fmt.Sprintf(`CASE
					WHEN next_ts IS NOT NULL AND %s <= 1800
						THEN least(coalesce(%s, %s), %s)
					ELSE %s
				END`, gap, chRowDwellExpr(), gap, gap, chRowDwellExpr())
}

// chLanguageGroupKeyExpr is LanguageGroupKeyExpr's ClickHouse twin — SPLIT_PART has no ClickHouse
// equivalent; splitByChar(...)[1] is the array-indexing twin (ClickHouse arrays are 1-based, and
// splitByChar on a string with no separator returns a one-element array, matching SPLIT_PART's
// own "whole string when the separator is absent" behaviour).
//
// `coalesce(%s, ”)`, never the bare Nullable column, as splitByChar's argument — measured
// directly against the pinned production tag (25.8.33.6): `splitByChar('@', <Nullable(String)
// column>)` raises `Code: 43 ... Nested type Array(String) cannot be inside Nullable type`
// (ILLEGAL_TYPE_OF_ARGUMENT) outright, because ClickHouse tries to type the result
// `Nullable(Array(String))`, which it refuses to construct — reproduced in isolation down to
// `splitByChar('@', language)` alone, nothing deeper in the expression. The CASE's own WHEN
// already proves the column is neither NULL nor ” before this branch runs, so coalescing it to
// ” here changes no row's answer (the only input a non-NULL/non-empty column could coalesce
// away from), and gives splitByChar a plain non-Nullable String, which types cleanly.
func chLanguageGroupKeyExpr(col string) string {
	notNull := fmt.Sprintf("coalesce(%s, '')", col)
	return fmt.Sprintf(`CASE
			WHEN %s IS NULL OR %s = '' THEN 'Unknown'
			ELSE coalesce(nullIf(lower(splitByChar('-', splitByChar('@', %s)[1])[1]), ''), 'Unknown')
		END`, col, col, notNull)
}

// chChannelCaseExpr is database.ChannelCaseExpr, reused VERBATIM — it is already portable SQL
// (CASE/WHEN/LOWER/COALESCE/LIKE/IN, no Postgres-only syntax; a doubled '%%' in a LIKE pattern is
// a no-op under both engines' standard wildcard semantics, proven at the ClickHouse prompt before
// this file was written). Composing the exported constant directly, never a second copy, is the
// same discipline the Postgres statement's own doc comment states for channelCaseExpr.
func chChannelCaseExpr(referrerCol, utmMediumCol string) string {
	expr := ChannelCaseExpr
	expr = strings.ReplaceAll(expr, "COALESCE(utm_medium, '')", "coalesce("+utmMediumCol+", '')")
	expr = strings.ReplaceAll(expr, "LOWER(referrer)", "lower("+referrerCol+")")
	expr = strings.ReplaceAll(expr, "referrer IS NOT NULL AND referrer != ''", referrerCol+" IS NOT NULL AND "+referrerCol+" != ''")
	return expr
}

// ChannelCaseExprCH is chChannelCaseExpr for a ClickHouse statement outside this package that must file a row
// under the channel the dashboard files it under: the bot filter's read of how a visit arrived
// (internal/botfiltersettle).
func ChannelCaseExprCH(referrerCol, utmMediumCol string) string {
	return chChannelCaseExpr(referrerCol, utmMediumCol)
}

// chDimValueExpr/chDimParentExpr are todaySinglePassDim.valueExpr/parentExpr's ClickHouse twins —
// same todaySinglePassDim data (col/fallback/parentCol/special), different SQL for the two
// dimensions whose Postgres expression is engine-specific (channel composes channelCaseExpr,
// portable as-is; language_group composes LanguageGroupKeyExpr, which is NOT).
func chDimValueExpr(d todaySinglePassDim, alias string) string {
	ref := func(col string) string { return todaySPColRef(alias, col) }
	switch d.special {
	case "channel":
		return chChannelCaseExpr(ref("referrer"), ref("utm_medium"))
	case "language_group":
		return chLanguageGroupKeyExpr(ref("language"))
	default:
		return fmt.Sprintf("coalesce(%s, '%s')", ref(d.col), d.fallback)
	}
}

func chDimParentExpr(d todaySinglePassDim, alias string) string {
	if d.parentCol == "" {
		return "''"
	}
	return fmt.Sprintf("coalesce(%s, '%s')", todaySPColRef(alias, d.parentCol), d.parentFallback)
}

// chLimitParam maps the Postgres bind-parameter spelling todaySinglePassDim.limitParam already
// carries ("$6"/"$7"/"") onto this statement's own named parameters — same struct, same data,
// just read through the other engine's binding syntax.
func chLimitParam(pgParam string) string {
	switch pgParam {
	case "$6":
		return "{limit_n:UInt32}"
	case "$7":
		return "{country_limit:UInt32}"
	default:
		return ""
	}
}

// chIsDistinctFrom is a hand-rolled, null-safe "a IS DISTINCT FROM b" — NOT the literal SQL
// syntax. Measured directly at a live ClickHouse 25.8.33.6 prompt (the pinned production tag,
// NOT `:latest`, which is 26.8.2.7 and silently accepts the real syntax): `IS DISTINCT FROM` is a
// bare SYNTAX_ERROR outside a JOIN ON clause, and its only parseable spelling, `IS NOT DISTINCT
// FROM` (-> `isNotDistinctFrom`/`<=>`), raises `Function isNotDistinctFrom can be used only in
// the JOIN ON section` (Code 48, NOT_IMPLEMENTED) anywhere else — a version-specific regression a
// prior pass of this file did not catch, almost certainly because it was measured against
// `:latest`. This expression reproduces the exact four-way truth table (NULL/NULL -> not
// distinct, NULL/value and value/NULL -> distinct, equal values -> not distinct, unequal values
// -> distinct), verified against all four cases at the same prompt, and costs nothing semantic:
// it is `((a IS NULL) != (b IS NULL)) OR (a IS NOT NULL AND b IS NOT NULL AND a != b)`, which
// ClickHouse's planner can evaluate with ordinary comparisons on any type, nullable or not.
func chIsDistinctFrom(a, b string) string {
	return fmt.Sprintf("(((%s) IS NULL) != ((%s) IS NULL)) OR ((%s) IS NOT NULL AND (%s) IS NOT NULL AND (%s) != (%s))", a, b, a, b, a, b)
}

// chChangeMaskExpr is todaySinglePassChangeMaskExpr's ClickHouse twin: one term per raw column
// plus one for hour plus one for day, summed (every term is 0 or a distinct power of two, so sum
// and bitwise-OR agree) because ClickHouse's SQL dialect has no infix `|` operator (verified at
// the prompt: "|" is a syntax error; bitOr() is the named-function form, sum is simplest here).
func chChangeMaskExpr(tzLiteral string) string {
	var parts []string
	for i, c := range chRawCols {
		lag := fmt.Sprintf("lagInFrame(%s) OVER w", c)
		parts = append(parts, fmt.Sprintf("(CASE WHEN %s THEN %d ELSE 0 END)", chIsDistinctFrom(c, lag), 1<<i))
	}
	hourExpr := fmt.Sprintf("toStartOfHour(toTimeZone(timestamp, %s))", tzLiteral)
	dayExpr := fmt.Sprintf("toStartOfDay(toTimeZone(timestamp, %s))", tzLiteral)
	hourLag := fmt.Sprintf("lagInFrame(%s) OVER w", hourExpr)
	dayLag := fmt.Sprintf("lagInFrame(%s) OVER w", dayExpr)
	parts = append(parts, fmt.Sprintf("(CASE WHEN %s THEN %d ELSE 0 END)", chIsDistinctFrom(hourExpr, hourLag), todaySinglePassHourBit))
	parts = append(parts, fmt.Sprintf("(CASE WHEN %s THEN %d ELSE 0 END)", chIsDistinctFrom(dayExpr, dayLag), chDayBit))
	return strings.Join(parts, " +\n\t\t\t")
}

// chSrcCols is every source column ch_marks' `ev` reads: chRawCols' raw dimensions plus the
// identity, ordering and engagement columns. buildCHSrcSQL materializes exactly these.
var chSrcCols = []string{
	"id", "session_id", "visitor_id", "timestamp", "event_name", "path",
	"referrer", "utm_source", "utm_medium", "utm_campaign", "utm_term", "utm_content",
	"country", "city", "region", "device_type", "screen_resolution", "browser", "os", "language", "timezone",
	"duration", "visible_duration", "engaged_duration", "scroll_depth",
}

// buildCHSrcSQL materializes `ch_src`: the range's qualifying rows, read through chevents.Source with
// every row-level filter ch_marks needs. It is the ONLY stage that reads `pulse.events FINAL`, so
// `do_not_merge_across_partitions_select_final` is a SETTINGS clause here and nowhere else.
//
// 🔴 PERFORMANCE: WHY THE SOURCE IS ITS OWN STAGE (PUL-29, measured 15-10-2026 on production,
// ClickHouse 25.8.33, a live ?minutes=5 build). ch_marks used to read chevents.Source inline. In Join
// mode that source is a subquery (pulse.events FINAL LEFT JOIN pulse.event_engagement FINAL), and the
// analyzer resolves every column ch_marks' window expressions reference through it: a CPU profile of
// `EXPLAIN PLAN` (system.trace_log) put ~67 % of the statement's analysis in
// IQueryTreeNode::getTreeHash under QueryAnalyzer::resolveFunction, with QueryNode hashing in the
// leaves. ch_marks cost 349-433 ms (CREATE ... AS) for a window of two pageviews, almost all of it
// analysis, paid twice (CREATE ... AS analyses the SELECT once for the table's structure and again to
// fill it: EMPTY AS 151-158 ms + INSERT 220-240 ms = the CREATE's ~380 ms). Read from a plain table,
// the same ch_marks costs 162-179 ms, plus 47-57 ms for this stage: ~175 ms less per build, the
// ~180 ms of CPU the engagement join added at the ingest cut, with identical rows (compared on
// production, three runs). Computing each lag once, or flattening the change mask, saved nothing:
// the cost is the column source, not the expression.
//
// filterWhere is the same fragment buildCHMarksSQL used to splice into `ev` (see the doc comment
// below): it is evaluated against the source's own columns, before any window, exactly as before.
func buildCHSrcSQL(m chevents.Mode, filterWhere string) string {
	return `CREATE TEMPORARY TABLE ch_src AS
SELECT ` + strings.Join(chSrcCols, ", ") + `
FROM ` + chevents.Source(m, "", chMarksScope) + `
WHERE site_id = {site_id:UUID} AND _deleted = 0 AND excluded = false` + MarkedRowsExcludedCH("") + HeldSessionsExcludedCH("", HoldsScopeSite) + `
	AND timestamp >= {start_date:DateTime64(6)} AND timestamp <= {end_date:DateTime64(6)}` + filterWhere + `
SETTINGS do_not_merge_across_partitions_select_final = 1`
}

// chMarksStages is ch_marks with the stage it reads: ch_src, then ch_marks. Every setup sequence
// that builds ch_marks (the dashboard's, the Pages table's, the UTM dimension's) starts with these.
func chMarksStages(m chevents.Mode, filterWhere string) []string {
	return []string{buildCHSrcSQL(m, filterWhere), buildCHMarksSQL()}
}

// buildCHMarksSQL materializes `ch_marks` (ev + marks) from `ch_src` (buildCHSrcSQL, which reads the
// events and applies every row filter).
//
// filterWhere is the dashboard filter compiler's (chfilter.Compile) row-level WHERE fragment,
// already rewritten onto this statement's own named-parameter placeholders by the caller
// (internal/analytics/chdash) — "" for the unfiltered build, which reproduces this function's
// pre-PULSE-236-filters text byte for byte. It is spliced into `ev`'s WHERE, which every Postgres
// per-card query's OWN row-level filter application (BuildFilterClause, applied to that query's
// `ordered_events`/`e`/`per_session` CTE before ITS OWN LAG/LEAD or GROUP BY) also does BEFORE
// deriving anything downstream — headline, series, every standard dimension, pages, campaigns,
// goals and scroll all read their population through exactly this one shared derivation
// (ch_marks → ch_marks_narrow → ch_visits → ch_nu), so filtering once here is equivalent to each
// of those Postgres queries' own independent row-filtered recomputation, not a shortcut around
// it: every one of them computes LAG/LEAD-equivalent visit marks over the SAME filtered row
// subset, using the SAME VisitMarksCTE-equivalent logic, so there is exactly one way to combine
// "which rows" with "how a visit is cut" regardless of which card asks. Entry/exit are the single
// documented exception (PULSE-229: a filter decides SESSION qualification via bool_or, never
// which row is the entry/exit page) and are built from a SEPARATE, unfiltered derivation — see
// this file's own buildCHEqVisitsSQL (a setup-stage TEMPORARY TABLE, `ch_eq_visits`).
//
// Phase 4 step 4: the scan's FROM is chevents.Source — `pulse.events FINAL` in Columns mode,
// pulse.events with pulse.event_engagement max-merged on in Join mode, bounded by this statement's own
// site and [start_date, end_date]. Since PUL-29 that scan and filterWhere live in ch_src
// (buildCHSrcSQL), which ch_marks reads as a plain table.
func buildCHMarksSQL() string {
	tz := "{tz:String}"
	rawCols := strings.Join(chRawCols, ", ")

	// ONE sort over every qualifying event of the range, read from ch_src (buildCHSrcSQL), whose
	// scan FINAL-dedupes the ReplacingMergeTree to each (site_id, timestamp, id)'s latest version
	// and drops a tombstone row with `_deleted = 0` (an erasure, a retention drop, a quarantine
	// move) the SAME way a restore's own re-INSERT un-drops it — never `_deleted IS NULL`, which a
	// soft-deleted row would still satisfy under some CDC encodings.
	//
	// The window `w` partitions by (session_id, is_pv) — a pageview's prev/next/chg never looks
	// across a custom event, exactly mirroring the Postgres statement's own
	// `PARTITION BY session_id COLLATE "C", (event_name = 'pageview')` (COLLATE "C" dropped: a
	// ClickHouse String already compares as raw bytes, which is what COLLATE "C" asks Postgres
	// for — there is nothing left to ask ClickHouse for).
	ev := fmt.Sprintf(`ev AS (
		SELECT id, session_id, visitor_id, timestamp, event_name, (event_name = 'pageview') AS is_pv,
			path, referrer, utm_source, utm_medium, utm_campaign, utm_term, utm_content,
			country, city, region, device_type, screen_resolution, browser, os, language, timezone,
			duration, visible_duration, engaged_duration, scroll_depth,
			lagInFrame(toNullable(timestamp)) OVER w AS prev_ts,
			leadInFrame(toNullable(timestamp)) OVER w AS next_ts,
			(%s) AS chg
		FROM ch_src
		WINDOW w AS (PARTITION BY session_id, (event_name = 'pageview') ORDER BY timestamp, toString(id)
			ROWS BETWEEN UNBOUNDED PRECEDING AND UNBOUNDED FOLLOWING)
	)`, chChangeMaskExpr(tz))

	// Visit marks: vid/sno/is_first/is_last/page_time exactly mirror the Postgres statement's
	// `marks`; `hour`/`day` are this range's own site-local buckets (day is new here — a
	// pure-Today request never needed one beyond the single row series_day already gave it).
	//
	// 🔴 PERFORMANCE: vid/sno are PARTITIONED, not two of this statement's four global
	// (no-PARTITION-BY) windows — see the package doc's "Performance round" note. Measured via
	// EXPLAIN PIPELINE against ch-perf: the ORIGINAL `OVER (ORDER BY session_id, is_pv, ...)` with
	// no PARTITION BY ran as `WindowTransform` (ONE instance, no `× N`) fed by a
	// `MergingSortedTransform N → 1` — every row in the range funnelled through a single thread
	// and a single global sort, the one piece of this statement that could not scale past one
	// CPU regardless of `--cpus`. Neither window needs that: downstream, `vid` is used ONLY as a
	// GROUP BY/JOIN key (never ordered, compared for magnitude, or displayed — grepped), and `sno`
	// is used ONLY as `uniqExact(sno)`'s dedup input (same — never ordered or displayed), so
	// EITHER can be any value that preserves exactly the same equality classes as the original
	// global counter, not its literal integer.
	//   - `vid` becomes the TUPLE `(session_id, <local running visit index>)`, with the running
	//     index computed `PARTITION BY session_id` instead of unpartitioned — same boundary
	//     predicate, same ORDER BY within the partition (`is_pv, timestamp, toString(id)`, the
	//     session-id component dropped from ORDER BY because PARTITION BY already fixes it), so
	//     visit numbering within one session is bit-for-bit what it always was; two different
	//     sessions can no longer collide on a bare integer because the tuple's first element
	//     disambiguates them by construction (not a hash, not probabilistic — an exact value
	//     ClickHouse groups/joins on natively, verified at the prompt: `GROUP BY <tuple>` and
	//     `JOIN ON <tuple> = <tuple>` both work). Computed unconditionally (no `CASE WHEN is_pv`
	//     wrapper) rather than CASE-guarded to NULL for non-pageview rows: a Tuple branch and a
	//     bare NULL branch have NO_COMMON_TYPE in ClickHouse (measured), and `vid` was never read
	//     for a non-pageview row anyway (every consumer filters `WHERE is_pv` or
	//     `WHERE m.is_pv` before touching it) — the non-pageview rows' tuple values are inert
	//     filler, exactly as `vid`'s old NULL was.
	//   - `sno` becomes the bare `session_id` string — no window at all. It was already constant
	//     across every row of one (session_id, is_pv=true) group (the old global counter only
	//     advances at that group's FIRST row), and every reader of it
	//     (`visits_raw`/`ch_nu`/`buildSeries`'s `uniqExact(sno)`) only ever sees it already
	//     filtered to `is_pv = true` rows, where `session_id` and the old integer were already in
	//     a 1:1 relationship — `uniqExact(session_id)` counts the identical set of distinct
	//     sessions `uniqExact(sno)` did, by construction, not by coincidence.
	// 🔴 PULSE-236 MIDNIGHT-CROSSING DIVERGENCE (found on a 204-day production equivalence check,
	// 2026-10-03): `day_next_ts`/`day_page_time` exist ONLY so the DAY series can disagree with
	// `page_time` for the one row that sits right before a site-local midnight inside a visit
	// that continues past it.
	//
	// Root cause, confirmed on data. Postgres has NO per-day-clipped "ordered_events" at read
	// time for a CLOSED day's `day` series point — GetTimeSeriesStats' own unfiltered day branch
	// (stats.go) reads whatever `daily_stats`/`dashboard_daily` already stores for that date, and
	// EVERY writer of those rows (aggregator.go's `aggregateSite`, rollups.go's
	// `buildRollupTempTables`) runs its OWN `ordered_events` CTE bounded
	// `WHERE timestamp >= $dayStart AND timestamp < $dayEnd` — ONE SITE-LOCAL DAY AT A TIME. A
	// session that continues across midnight is real and keeps its single `session_id` either
	// side (sessions rotated at UTC, not site-local, midnight before 26-08-2026 — e.g. a
	// Europe/Brussels session active 23:50–00:05 never crosses the UTC day in winter), but the
	// day-D aggregation run never sees day D+1's rows at all: for the last pageview before
	// midnight, `next_ts` is NULL inside THAT run's own CTE even though the visit truly continues,
	// so it is priced as if it were its visit's own last page (RowDwellExpr direct, uncapped by
	// any gap) — never gap-capped against a page the day-D run cannot see. ClickHouse's `ch_marks`
	// has no such per-day boundary (`ev`'s window spans the WHOLE requested range), so
	// `page_time` — built from the TRUE, un-clipped `next_ts` — gap-caps that same row against the
	// real next page on the OTHER side of midnight, a smaller number. Measured: a legacy
	// (duration-only) page worth 1200s capped to 900s by a 15-minute gap to the page just after
	// midnight, dragging that day's ClickHouse avg_duration below Postgres's stored figure by
	// exactly the amount the cap removed — pageviews/visitors/bounce_rate/visits all agree
	// (the boundary determination itself, `is_first`/`is_last`/`vid`, is NOT in dispute, only the
	// duration this one row contributes to ITS OWN day).
	//
	// The fix reproduces the day-clipped reader's own blind spot rather than trying to make
	// ClickHouse's `page_time` "more correct" (it is already the right number for the headline and
	// every other whole-range card, which never clip): `day_next_ts` is `next_ts` with a day change
	// in BETWEEN masked to NULL, and `day_page_time` is `chPageTimeExpr()`'s identical shape
	// composed from `day_next_ts` instead of `next_ts` — see chDayNextTsExpr/chDayPageTimeExpr's
	// own doc comments. Used ONLY by the UNFILTERED day series' non-uniform regroup
	// (buildTodaySinglePassCHFinalQuery's `buildSeries`, pageTimeCol="day_page_time" when
	// sessionScopeSQL == "") — `page_time` itself, and every other reader of
	// `ch_marks`/`ch_visits`/`ch_nu` (headline, hour series, every standard dimension, pages,
	// entry/exit, campaigns, goals, AND the FILTERED day series), is UNCHANGED, because none of
	// them clip at a day boundary on the Postgres side either: GetStatsForDateRange, GetTopPages,
	// the hour-series raw fallback and rollups.go's own `rollup_hour_slices` all run their LAG/LEAD
	// over the WHOLE requested/day range UN-clipped and bucket afterwards, exactly like ch_marks
	// already does — and neither does Postgres's own FILTERED day branch (stats.go's
	// `if len(filters) > 0` block), which is always computed live rather than read from a
	// day-clipped stored row, so a filtered build keeps reading the unclipped `page_time` even
	// at day grain (buildTodaySinglePassCHFinalQuery's own doc comment on `dayPageTimeCol` has
	// the full reasoning).
	marks := fmt.Sprintf(`marks AS (
		SELECT session_id, visitor_id, timestamp, id, is_pv, event_name,
			path, utm_source, utm_campaign, utm_term, utm_content, %s,
			visible_duration, scroll_depth, chg,
			(session_id, sum(CASE WHEN is_pv AND (%s) THEN 1 ELSE 0 END)
				OVER (PARTITION BY session_id ORDER BY is_pv, timestamp, toString(id) ROWS BETWEEN UNBOUNDED PRECEDING AND CURRENT ROW)) AS vid,
			session_id AS sno,
			(%s) AS is_first,
			(next_ts IS NULL OR %s > 1800) AS is_last,
			%s AS page_time,
			%s AS day_next_ts,
			%s AS day_page_time,
			toStartOfHour(toTimeZone(timestamp, %s)) AS hour,
			toStartOfDay(toTimeZone(timestamp, %s)) AS day
		FROM ev
	)`, rawCols, chVisitBoundaryPredicate(), chVisitBoundaryPredicate(), chNextGapExpr(), chPageTimeExpr(),
		chDayNextTsExpr(tz), chDayPageTimeExpr(), tz, tz)

	return "CREATE TEMPORARY TABLE ch_marks AS\nWITH " + ev + ",\n" + marks + "\nSELECT * FROM marks"
}

func buildCHMarksNarrowSQL() string {
	return `CREATE TEMPORARY TABLE ch_marks_narrow AS
SELECT session_id, visitor_id, timestamp, id, is_pv, path, vid,
	utm_source, utm_medium, utm_campaign, utm_term, utm_content, scroll_depth
FROM ch_marks`
}

// buildCHVisitsSQL materializes `ch_visits` (visits_raw + visits) from the already-materialized
// `ch_marks` — no re-derivation of ev/marks here, just a plain table scan.
func buildCHVisitsSQL() string {
	rawCols := strings.Join(chRawCols, ", ")

	var unis []string
	for _, d := range todaySinglePassDims {
		unis = append(unis, fmt.Sprintf("bitAnd(vmask, %d) = 0 AS uni_%s", d.changeMaskBits(), d.key))
	}
	unis = append(unis, fmt.Sprintf("bitAnd(vmask, %d) = 0 AS uni_hour", todaySinglePassHourBit))
	unis = append(unis, fmt.Sprintf("bitAnd(vmask, %d) = 0 AS uni_day", chDayBit))
	firsts := make([]string, len(chRawCols))
	for i, c := range chRawCols {
		firsts[i] = fmt.Sprintf("anyIf(%s, is_first) AS %s", c, c)
	}

	// 🔴 vsession_id, not session_id: ClickHouse resolves a bare column identifier against an
	// EARLIER alias in the SAME select list (unlike Postgres, where sibling SELECT-list aliases
	// are not visible to each other) — "any(session_id) AS session_id" followed by vkey's own
	// "any(session_id)" reference is read as any() wrapping the ALREADY-AGGREGATED alias, i.e.
	// any(any(...)), which ClickHouse rejects as a nested aggregate (ILLEGAL_AGGREGATION,
	// confirmed at the prompt). Aliasing to a name that does not shadow the source column sidesteps
	// it entirely; `visits` renames it back to session_id for every downstream reader (campaigns'
	// join on v.session_id, in particular).
	visitsRaw := fmt.Sprintf(`visits_raw AS (
		SELECT vid,
			any(session_id) AS vsession_id,
			any(sno) AS sno,
			coalesce(min(visitor_id), any(session_id)) AS vkey,
			count(*) AS event_count,
			sum(page_time) AS duration,
			max(page_time IS NOT NULL) AS has_duration_signal,
			avg(scroll_depth) AS avg_scroll_depth,
			avg(visible_duration) AS avg_visible_duration,
			min(timestamp) AS t0, max(timestamp) AS t1,
			anyIf(path, is_first) AS entry_path,
			anyIf(path, is_last) AS exit_path,
			anyIf(hour, is_first) AS first_hour,
			anyIf(day, is_first) AS first_day,
			%s,
			coalesce(groupBitOr(chg) FILTER (WHERE NOT is_first), 0) AS vmask
		FROM ch_marks WHERE is_pv
		GROUP BY vid
	)`, strings.Join(firsts, ",\n\t\t\t"))

	visits := fmt.Sprintf(`visits AS (
		SELECT vid, vsession_id AS session_id, sno, vkey, event_count, duration, has_duration_signal,
			avg_scroll_depth, avg_visible_duration, t0, t1, entry_path, exit_path, first_hour, first_day,
			%s,
			%s
		FROM visits_raw
	)`, rawCols, strings.Join(unis, ",\n\t\t\t"))

	return "CREATE TEMPORARY TABLE ch_visits AS\nWITH " + visitsRaw + ",\n" + visits + "\nSELECT * FROM visits"
}

// buildCHNuSQL materializes `ch_nu` — every pageview belonging to a visit that is NOT uniform on
// at least one dimension or bucket granularity, carrying that visit's already-aggregated
// properties — from the already-materialized `ch_marks`/`ch_visits`.
func buildCHNuSQL() string {
	var allUniConds []string
	for _, d := range todaySinglePassDims {
		allUniConds = append(allUniConds, "v.uni_"+d.key)
	}
	allUniConds = append(allUniConds, "v.uni_hour", "v.uni_day")
	uniCols := make([]string, len(todaySinglePassDims))
	for i, d := range todaySinglePassDims {
		uniCols[i] = "v.uni_" + d.key + " AS uni_" + d.key
	}
	nuRaw := make([]string, len(chRawCols))
	for i, c := range chRawCols {
		nuRaw[i] = "m." + c + " AS " + c
	}

	// Every projected column is explicitly `AS`-named, deliberately — ClickHouse was observed (at
	// the prompt) failing to resolve an implicitly-named qualified column (`v.sno`) once this CTE
	// was consumed through an outer alias ("Identifier 'm.sno' cannot be resolved ... Maybe you
	// meant: ['v.sno']"); naming every column explicitly removes the ambiguity.
	// m.day_page_time (PULSE-236 midnight-crossing fix, buildCHMarksSQL's own doc comment): the
	// day-clipped twin of m.page_time, read ONLY by the UNFILTERED day series' non-uniform regroup
	// (buildTodaySinglePassCHFinalQuery's buildSeries, pageTimeCol="day_page_time" when there is no
	// active filter) — every other reader of this CTE (the hour series' regroup, and the FILTERED
	// day series' regroup, in particular) keeps reading m.page_time.
	nu := fmt.Sprintf(`nu AS (
		SELECT m.vid AS vid, m.session_id AS session_id, m.visitor_id AS visitor_id, %s,
			m.visible_duration AS visible_duration, m.scroll_depth AS scroll_depth, m.page_time AS page_time,
			m.day_page_time AS day_page_time,
			m.hour AS hour, m.day AS day,
			v.sno AS sno, v.event_count AS v_event_count, v.duration AS v_duration, v.has_duration_signal AS v_sig,
			%s, v.uni_hour AS uni_hour, v.uni_day AS uni_day
		FROM ch_marks m JOIN ch_visits v ON v.vid = m.vid
		WHERE m.is_pv AND NOT (%s)
	)`, strings.Join(nuRaw, ", "), strings.Join(uniCols, ", "), strings.Join(allUniConds, " AND "))

	return "CREATE TEMPORARY TABLE ch_nu AS\nWITH " + nu + "\nSELECT * FROM nu"
}

// buildCHDimOutSQL materializes `ch_dim_out` — the standard-dimensions (referrer, channel,
// country, city, region, language, language_group, timezone, browser, os, device,
// screen_resolution) breakdown, one row per (dim, value, parent).
//
// 🔴 PERFORMANCE: THIS WAS A TEMPORARY-TABLE-BOUNDARY BUG, not a missing index or a slow join —
// measured directly via EXPLAIN PIPELINE + system.query_log.ProfileEvents['SelectedRows'] against
// ch-perf (458k-event single day): the final query alone read 73,959,829 rows, ~161× ch_marks'
// own 458,432 — far beyond anything the per-dimension/pages/entry-exit/campaigns/scroll fan-out
// this file's OWN doc comment above (buildTodaySinglePassCHFinalQuery's doc, "costs nothing extra
// here") accounted for. Root cause: that doc comment is true for every `ch_*` name EXCEPT this
// one, because `dim_out` (and the three CTEs under it — `v_slice`, `nu_pre`, `nu_slice`) used to
// be `WITH` CTEs defined INSIDE the final query, not real temporary tables — and ClickHouse's
// `WITH` is not materialized (this file's own top-of-file doc comment on "FOUR STATEMENTS, NOT
// ONE" already explains why for ev/marks/visits/nu; the same mechanism applies one layer down,
// just missed for this one CTE). The final query's outer SELECT references `dim_out` THIRTEEN
// times — once per standard-dimension card, plus one more for `language_all` reusing
// dim='language' — so each of those 13 references re-executed the ENTIRE v_slice (11-way UNION
// ALL over `ch_visits`, 157,048 rows) + nu_pre (11-way UNION ALL over `ch_nu`, 280,802 rows) +
// nu_slice (GROUP BY over nu_pre's ~3.09M-row output) chain from scratch: 13 × (11×157,048 +
// 11×280,802) ≈ 62.6M rows, which plus the other CTEs' own single-reference cost (~9-11M) lands
// almost exactly on the measured 73.9M. Moving the chain into its own CREATE TEMPORARY TABLE —
// the same fix this file already applied to ev/marks/visits/nu — computes it ONCE; every one of
// the 13 outer references then reads a plain, already-materialized table whose row count is the
// number of distinct (dim, value, parent) tuples (tiny — low thousands at this fixture's
// cardinality, not hundreds of thousands), exactly like every other `ch_*` table this statement
// already relies on. See the doc comment this moved out of
// (buildTodaySinglePassCHFinalQuery) and the "Performance round" section of
// an internal note for the measured before/after.
func buildCHDimOutSQL() string {
	var uniformBlocks, nonUniformBlocks []string
	for _, d := range todaySinglePassDims {
		uniformBlocks = append(uniformBlocks, fmt.Sprintf(
			`SELECT '%s' AS dim, %s AS value, %s AS parent, event_count, has_duration_signal, duration, vkey
				FROM ch_visits WHERE uni_%s`,
			d.key, chDimValueExpr(d, ""), chDimParentExpr(d, ""), d.key))
		nonUniformBlocks = append(nonUniformBlocks, fmt.Sprintf(
			`SELECT '%s' AS dim, %s AS value, %s AS parent, vid, visitor_id, session_id, v_event_count, v_duration, v_sig
				FROM ch_nu WHERE NOT uni_%s`,
			d.key, chDimValueExpr(d, ""), chDimParentExpr(d, ""), d.key))
	}
	vSlice := "v_slice AS (\n\t\t" + strings.Join(uniformBlocks, "\n\t\tUNION ALL\n\t\t") + "\n\t)"
	nuPre := `nu_pre AS (
		` + strings.Join(nonUniformBlocks, "\n\t\tUNION ALL\n\t\t") + `
	)`
	nuSlice := `nu_slice AS (
		SELECT dim, value, parent, vid, min(visitor_id) AS mv, count(*) AS cnt, any(session_id) AS sid,
			any(v_event_count) AS ec, any(v_duration) AS dur, any(v_sig) AS sig
		FROM nu_pre
		GROUP BY dim, value, parent, vid
	)`
	dimOut := `dim_out AS (
		SELECT dim, value, parent,
			coalesce(sum(pageviews), 0) AS pageviews, uniqExact(vk) AS visitors,
			sum(bounce_visits) AS n_bounce_visits, sum(visits) AS n_visits,
			sum(duration_sum) FILTER (WHERE duration_measured_visits > 0) / nullIf(toFloat64(sum(duration_measured_visits)), 0) AS avg_duration,
			toFloat64(n_bounce_visits) / nullIf(toFloat64(n_visits), 0) * 100 AS bounce_rate
		FROM (
			SELECT dim, value, parent, vkey AS vk,
				event_count AS pageviews, (CASE WHEN event_count = 1 THEN 1 ELSE 0 END) AS bounce_visits,
				1 AS visits, (CASE WHEN has_duration_signal THEN duration ELSE 0 END) AS duration_sum,
				(CASE WHEN has_duration_signal THEN 1 ELSE 0 END) AS duration_measured_visits
			FROM v_slice
			UNION ALL
			SELECT dim, value, parent, coalesce(mv, sid) AS vk,
				cnt AS pageviews, (CASE WHEN ec = 1 THEN 1 ELSE 0 END) AS bounce_visits,
				1 AS visits, (CASE WHEN sig THEN dur ELSE 0 END) AS duration_sum,
				(CASE WHEN sig THEN 1 ELSE 0 END) AS duration_measured_visits
			FROM nu_slice
		) u
		GROUP BY dim, value, parent
	)`
	return "CREATE TEMPORARY TABLE ch_dim_out AS\nWITH " + vSlice + ",\n" + nuPre + ",\n" + nuSlice + ",\n" + dimOut + "\nSELECT * FROM dim_out"
}

// chMarksScope is ch_marks' own site and range, applied to both sides of the engagement join.
var chMarksScope = chevents.Scope{
	Sites: "site_id = {site_id:UUID}",
	Time:  chevents.Between("{start_date:DateTime64(6)}", "{end_date:DateTime64(6)}"),
}

// TodaySinglePassClickHouseSetupSQL is the ordered sequence of CREATE TEMPORARY TABLE statements
// that must run, IN ORDER, on the SAME connection, before TodaySinglePassClickHouseSQL — each one
// depends on the table(s) the previous ones created. The only per-request variation is the named
// parameters every statement binds natively (internal/analytics/chdash), never interpolated. The
// unfiltered case — every caller until the filtered dashboard engine (internal/analytics/chdash's
// GetDashboardCHFiltered, which calls BuildTodaySinglePassClickHouseSetupSQLFiltered instead) — so
// this is BuildTodaySinglePassClickHouseSetupSQL(""), byte for byte. Rendered per call, not frozen
// at package init: ch_marks composes the held-session anti-join, which depends on
// CERBERUS_HOLDS_VISIBILITY as NewClient applied it, after init (holds_visibility.go), and its FROM
// depends on the process's engagement read mode (chevents.Current, Phase 4 step 4), set at boot.
func TodaySinglePassClickHouseSetupSQL() []string { return BuildTodaySinglePassClickHouseSetupSQL("") }

// BuildTodaySinglePassClickHouseSetupSQL builds the six-statement setup sequence (ch_src, ch_marks,
// ch_marks_narrow, ch_visits, ch_nu, ch_dim_out) with filterWhere spliced into ch_src's WHERE (see
// buildCHSrcSQL and buildCHMarksSQL's doc comments) — "" for the unfiltered build. Only ch_src's
// text varies with filterWhere; the other stages (including ch_dim_out, the materialized standard-dimensions breakdown — see
// buildCHDimOutSQL's own doc comment) read whatever ch_marks produced as a plain table scan and
// need no filter awareness of their own.
func BuildTodaySinglePassClickHouseSetupSQL(filterWhere string) []string {
	return append(chMarksStages(chevents.Current(), filterWhere),
		buildCHMarksNarrowSQL(),
		buildCHVisitsSQL(),
		buildCHNuSQL(),
		buildCHDimOutSQL(),
	)
}

// buildCHEqVisitsSQL materializes `ch_eq_visits` — the PULSE-229 qualifying-session population
// (entry/exit under a filtered build: a filter decides which SESSION qualifies, never which row
// is that session's entry/exit page) — as a real ClickHouse TEMPORARY TABLE, built ONCE during
// setup, instead of the three inline `WITH` CTEs (eq_base/eq_marks/eq_visits) the final query used
// to carry.
//
// 🔴 PERFORMANCE: THIS WAS THE SAME TEMPORARY-TABLE-BOUNDARY BUG buildCHDimOutSQL's own doc
// comment already documents for `dim_out`, missed for this one CTE chain — measured directly from
// production `system.query_log` (largest site, a single-page filter): the final query's own text
// referenced `eq_visits` FIVE times (its own definition plus four downstream readers —
// entry_cheap, entry_out, exit_cheap, exit_out), and ClickHouse's `WITH` is not materialized (this
// file's own top-of-file "FOUR STATEMENTS, NOT ONE" doc comment), so every one of those four
// references re-ran the ENTIRE eq_base → eq_marks → eq_visits chain from scratch — a full
// `pulse.events FINAL` scan with a per-session window function over EVERY pageview in range,
// UNREDUCED by the row-level filter (eq_base's own population is deliberately unfiltered — see
// this function's body). On a single site-local day this cost 852,902 read_rows / 812 ms for the
// final query alone (query_id ea6b242c-843f-4184-9c44-75c76c2f13cb, 2026-10-07); on a wider range
// the same shape cost 7,525,589 read_rows / 2.78–3.12 s (92b4686e-fed1-4387-8ab1-977154bb7e30 and
// siblings) — both runs' query text confirmed by grep: 2 occurrences of `eq_base`, 2 of
// `eq_marks`, 5 of `eq_visits`. Moving the chain into its own CREATE TEMPORARY TABLE computes it
// ONCE; every downstream reference then reads a plain, already-materialized table, cutting the
// repeated full-range scan from 4 runs to 1.
//
// 🔴 MEMORY: THE QUALIFYING SESSIONS ARE DECIDED FIRST, AND THE WINDOW SEES ONLY THEIR ROWS.
// eq_base used to decide qualification with a window, `max(toUInt8(scope)) OVER (PARTITION BY
// session_id)`, over EVERY pageview in range, then keep the sessions that qualified — so the
// full-frame window sorted the whole range however narrow the filter, and its cost escaped the
// row guard, which admits a filtered build on the rows of the QUALIFYING sessions alone
// (estimateFilteredRowCountQueryFmt in internal/analytics/chdash). Measured on production
// 08-10-2026, largest site, 30 days, read only: a single-page filter admitting 132 sessions
// peaked at 1.16 GiB (cap 1.5 GB) and a country filter at 1.28–1.36 GiB; on 07-10 two such builds
// failed MEMORY_LIMIT_EXCEEDED ("would use 1.40 GiB") and fell back to Postgres. Deciding the
// sessions with the row guard's own device — `session_id IN (… WHERE <scope>)` — and running the
// window over their rows only: 1.08 GiB → 75 MiB and 3.4 → 2.2 s (page filter), 1.28 GiB → 748
// MiB (country), identical results on both (closed range, count and content hash).
//
// Equivalence: a session qualified iff max(toUInt8(scope)) over its pageviews was 1, i.e. some
// pageview's scope is true — exactly the rows `WHERE (scope)` keeps (NULL is not true in either;
// Postgres' own oracle is bool_or(scope)). The IN filter keeps WHOLE sessions, so each kept
// session's window partition (prev_ts) and eq_marks' running visit index are computed over the
// same rows as before. Both scans carry the same FINAL and guards.
//
// sessionScope is the caller's own already-compiled qualifying-session expression — in
// production, through internal/analytics/chdash's GetDashboardCHFiltered (which runs only when
// len(filters) > 0, so chfilter.Compile has already given it the compiled, non-"1" clause, never
// its empty-filter default). This function itself never checks for "" — the caller
// (BuildTodaySinglePassClickHouseSetupSQLFiltered) does, and must: an empty sessionScope renders
// `AND ()`, a ClickHouse syntax error, not a harmless always-true predicate (the earlier
// `max(toUInt8())` form failed NUMBER_OF_ARGUMENTS_DOESNT_MATCH on 25.8.33.6 the same way).
func buildCHEqVisitsSQL(sessionScope string) string {
	eqRange := `site_id = {site_id:UUID} AND _deleted = 0 AND excluded = false` + MarkedRowsExcludedCH("") + HeldSessionsExcludedCH("", HoldsScopeSite) + `
			AND event_name = 'pageview'
			AND timestamp >= {start_date:DateTime64(6)} AND timestamp <= {end_date:DateTime64(6)}`
	eqBase := fmt.Sprintf(`eq_base AS (
		SELECT id, session_id, visitor_id, timestamp, path,
			lagInFrame(toNullable(timestamp)) OVER eqw AS prev_ts
		FROM pulse.events FINAL
		WHERE %s
			AND session_id IN (SELECT session_id FROM pulse.events FINAL WHERE %s AND (%s))
		WINDOW eqw AS (PARTITION BY session_id ORDER BY timestamp, toString(id)
			ROWS BETWEEN UNBOUNDED PRECEDING AND UNBOUNDED FOLLOWING)
	)`, eqRange, eqRange, sessionScope)
	eqMarks := fmt.Sprintf(`eq_marks AS (
		SELECT session_id, visitor_id, timestamp, id, path,
			sum(CASE WHEN %s THEN 1 ELSE 0 END)
				OVER (ORDER BY session_id, timestamp, toString(id) ROWS BETWEEN UNBOUNDED PRECEDING AND CURRENT ROW) AS eq_vid
		FROM eq_base
	)`, chVisitBoundaryPredicate())
	eqVisits := `eq_visits AS (
		SELECT session_id, eq_vid AS vid,
			coalesce(min(visitor_id), any(session_id)) AS vkey,
			argMin(path, (timestamp, toString(id))) AS entry_path,
			argMax(path, (timestamp, toString(id))) AS exit_path
		FROM eq_marks
		GROUP BY session_id, eq_vid
	)`
	return "CREATE TEMPORARY TABLE ch_eq_visits AS\nWITH " + eqBase + ",\n" + eqMarks + ",\n" + eqVisits + "\nSELECT * FROM eq_visits"
}

// BuildTodaySinglePassClickHouseSetupSQLFiltered is BuildTodaySinglePassClickHouseSetupSQL plus,
// when sessionScope is non-empty, a sixth stage, `ch_eq_visits` (buildCHEqVisitsSQL's own doc
// comment has the measured cost this fixes). GetDashboardCHFiltered calls this — GetDashboardCH's
// own setup sequence (BuildTodaySinglePassClickHouseSetupSQL, byte-for-byte unchanged) never
// needed eq_* at all: an unfiltered build's entry/exit reads `ch_visits` directly
// (buildTodaySinglePassCHFinalQuery's own entrySource switch), so it has nothing to materialize
// here.
//
// 🔴 sessionScope == "" is a REAL caller shape, not just chfilter.Compile's own empty-filter
// default (which is "1", never "") — TestCHDashboardRowGuardSkipsOversizedRange calls
// GetDashboardCHFiltered directly with sessionScope "" (bypassing chfilter.Compile entirely) to
// exercise the row guard alone, and the final query's own entrySource switch
// (buildTodaySinglePassCHFinalQuery) reads `ch_visits`, never `ch_eq_visits`, whenever
// sessionScopeSQL == "" — so building `ch_eq_visits` in that case would be dead weight at best
// and, worse, a syntax error at this function's very first version: `max(toUInt8(%s))` with an
// empty `%s` is `max(toUInt8())`, which ClickHouse 25.8.33.6 refuses outright
// (`NUMBER_OF_ARGUMENTS_DOESNT_MATCH`, measured directly from this test). Skipping the sixth
// stage here when sessionScope == "" is not an optimisation, it is REQUIRED for this function to
// agree with buildTodaySinglePassCHFinalQuery's own identical empty-string check on the exact
// same input.
func BuildTodaySinglePassClickHouseSetupSQLFiltered(filterWhere, sessionScope string) []string {
	stages := BuildTodaySinglePassClickHouseSetupSQL(filterWhere)
	if sessionScope == "" {
		return stages
	}
	return append(stages, buildCHEqVisitsSQL(sessionScope))
}

// TodaySinglePassClickHouseDropSQL drops the five temporary tables, idempotently (IF EXISTS). Run
// it on a pinned connection before AND after the setup+query sequence: before, to undo a previous
// borrower's leftovers if its own cleanup never ran (a panic, a cancelled request); after, to
// leave the connection clean for the pool's next borrower. Order matters only in that a later
// DROP must not depend on an earlier one still existing, which IF EXISTS already guarantees
// regardless of order — listed dependency-reverse anyway, for a human reading it top to bottom.
// `ch_eq_visits` depends on nothing else here (its own eq_base/eq_marks/eq_visits are WITH CTEs
// inside its own single CREATE statement, buildCHEqVisitsSQL) and is a no-op DROP on every
// unfiltered build, which never creates it — IF EXISTS makes that silent, same as every other
// entry here on a run that failed before reaching its own CREATE.
var TodaySinglePassClickHouseDropSQL = []string{
	"DROP TEMPORARY TABLE IF EXISTS ch_eq_visits",
	"DROP TEMPORARY TABLE IF EXISTS ch_dim_out",
	"DROP TEMPORARY TABLE IF EXISTS ch_nu",
	"DROP TEMPORARY TABLE IF EXISTS ch_visits",
	"DROP TEMPORARY TABLE IF EXISTS ch_marks_narrow",
	"DROP TEMPORARY TABLE IF EXISTS ch_marks",
	"DROP TEMPORARY TABLE IF EXISTS ch_src",
}

// buildTodaySinglePassCHFinalQuery assembles the final statement: every card derived from the
// already-materialized ch_marks/ch_marks_narrow/ch_visits/ch_nu. Every reference below is a plain
// scan of a real table, so the per-dimension/pages/entry-exit/campaigns/scroll fan-out that made
// the single-inlined-statement draft blow ClickHouse's query-tree limits costs nothing extra here.
//
// sessionScopeSQL is chfilter.Compile's own bare-boolean SessionScope output — "" for the
// unfiltered build (byte-identical to this function's pre-PULSE-236-filters text), non-empty to
// also build entry/exit from the qualifying-session population instead of the row-filtered
// ch_visits every other card already reads: PULSE-229's entry/exit exception — the filter decides
// which SESSIONS qualify, never which row is that session's true entry/exit page — ported from
// the Postgres per-card GetEntryPages/GetExitPages bool_or query, the one card pair this statement
// cannot answer from ch_visits once ch_visits itself is row-filtered.
//
// 🔑 The qualifying-session population itself (eq_base/eq_marks/eq_visits) is NOT built here any
// more — it is read from `ch_eq_visits`, a setup-stage TEMPORARY TABLE
// (buildCHEqVisitsSQL/BuildTodaySinglePassClickHouseSetupSQLFiltered) built from the IDENTICAL
// sessionScopeSQL text, once, before this statement runs. See buildCHEqVisitsSQL's own doc
// comment for the measured production cost (4 re-evaluations of a full-range window-function
// scan per request) this split fixes — this function only decides WHETHER to read ch_eq_visits
// (sessionScopeSQL != ""), never how it was built. sessionScopeSQL therefore still fully
// determines this function's OWN output (entrySource, dayPageTimeCol below), so a caller passing
// it and the setup-stage builder the SAME text still gets one coherent, filter-consistent answer —
// this function just no longer needs to ALSO expand that text into SQL of its own.
func buildTodaySinglePassCHFinalQuery(sessionScopeSQL string, minuteSeries bool) string {
	return buildTodaySinglePassCHFinalQueryWith(chFinalQueryOpts{sessionScope: sessionScopeSQL, minuteSeries: minuteSeries})
}

// chFinalQueryOpts selects the final statement's variant. imported (PUL-17, imported_ch.go) makes
// every mergeable card read its merged source — ch_dim_merged for the standard dimensions, and
// pages, entry, exit, campaigns and goals each adding ch_imp's rows BEFORE its ranking (pages,
// entry and exit inside the cheap ranking phase too, so the candidate cut stays exact) — and
// carry the presence flags in a slot the card otherwise leaves NULL. Only an unfiltered build
// without the minute series ever merges (a filter leaves imported days out, and a live or minute
// window is never whole days), and with imported false the text is byte-for-byte the statement
// this function built before the option existed (TestCHImportedFinalQueryLeavesTheOthersByteIdentical).
type chFinalQueryOpts struct {
	sessionScope string
	minuteSeries bool
	imported     bool
}

func buildTodaySinglePassCHFinalQueryWith(o chFinalQueryOpts) string {
	sessionScopeSQL, minuteSeries := o.sessionScope, o.minuteSeries
	tz := "{tz:String}"
	var ctes []string

	// ─── headline ─────────────────────────────────────────────────────────────────────────────
	ctes = append(ctes, `h_out AS (
		SELECT coalesce(sum(event_count), 0) AS pageviews, uniqExact(vkey) AS visitors,
			sum(CASE WHEN event_count = 1 THEN 1 ELSE 0 END) AS bounce_visits,
			count(*) AS visits,
			toFloat64(sum(CASE WHEN event_count = 1 THEN 1 ELSE 0 END)) / nullIf(toFloat64(count(*)), 0) * 100 AS bounce_rate,
			sum(duration) FILTER (WHERE has_duration_signal) / nullIf(toFloat64(count(*) FILTER (WHERE has_duration_signal)), 0) AS avg_duration,
			count(*) FILTER (WHERE has_duration_signal) AS duration_measured_visits,
			sum(avg_scroll_depth) FILTER (WHERE avg_scroll_depth IS NOT NULL) / nullIf(toFloat64(count(avg_scroll_depth)), 0) AS avg_scroll_depth,
			sum(avg_visible_duration) FILTER (WHERE avg_visible_duration IS NOT NULL) / nullIf(toFloat64(count(avg_visible_duration)), 0) AS avg_visible_duration
		FROM ch_visits
	)`)

	// ─── hourly + daily series: visits uniform on the bucket are one row (first_hour/first_day),
	// everything else re-grouped per (bucket, vid) from `ch_nu` — identical pattern for both
	// granularities, parametrised by bucket column / uniformity flag / page-time column.
	//
	// pageTimeCol is "page_time" for the hour series (Postgres never clips at an hour boundary
	// either — its own hour branch and rollups.go's rollup_hour_slices both bucket an already
	// WHOLE-DAY-unclipped LAG/LEAD pass) and, for the day series, "day_page_time" ONLY on an
	// UNFILTERED build (Postgres's unfiltered day branch, for any closed day, reads a stored row a
	// writer built from a per-day-CLIPPED LAG/LEAD pass — buildCHMarksSQL's own doc comment on
	// day_next_ts/day_page_time has the full root cause) and "page_time" on a FILTERED build
	// (Postgres's own filtered day branch, stats.go's `if len(filters) > 0` block, is always
	// computed live over the whole requested range unclipped, never from a day-clipped stored row
	// — see dayPageTimeCol's selection at this function's buildSeries call site for the full
	// reasoning). Only this regroup branch's `sum`/`max` arguments differ; the uniform branch
	// above is unaffected because a visit uniform on `day` by construction never has a row whose
	// true next page sits on a different day.
	buildSeries := func(bucketCol, uniCol, pageTimeCol string) (string, string, string) {
		shName, todayName, outName := bucketCol+"_sh", bucketCol+"_series_agg", bucketCol+"_series_out"
		ctes2a := fmt.Sprintf(`%s AS (
			SELECT first_%s AS bucket, sno, event_count, duration, has_duration_signal, avg_scroll_depth, avg_visible_duration
			FROM ch_visits WHERE %s
			UNION ALL
			SELECT m.%s, any(m.sno), count(*), sum(m.%s), max(m.%s IS NOT NULL), avg(m.scroll_depth), avg(m.visible_duration)
			FROM ch_nu m WHERE NOT m.%s
			GROUP BY m.%s, m.vid
		)`, shName, bucketCol, uniCol, bucketCol, pageTimeCol, pageTimeCol, uniCol, bucketCol)
		ctes2b := fmt.Sprintf(`%s AS (
			SELECT bucket, coalesce(sum(event_count), 0) AS pageviews, count(*) AS visits,
				sum(CASE WHEN event_count = 1 THEN 1 ELSE 0 END) AS bounce_visits,
				uniqExact(sno) AS visitors,
				sum(duration) FILTER (WHERE has_duration_signal) / nullIf(toFloat64(count(*) FILTER (WHERE has_duration_signal)), 0) AS avg_duration,
				toFloat64(sum(CASE WHEN event_count = 1 THEN 1 ELSE 0 END)) / nullIf(toFloat64(count(*)), 0) * 100 AS bounce_rate,
				sum(avg_scroll_depth) FILTER (WHERE avg_scroll_depth IS NOT NULL) / nullIf(toFloat64(count(avg_scroll_depth)), 0) AS avg_scroll_depth,
				sum(avg_visible_duration) FILTER (WHERE avg_visible_duration IS NOT NULL) / nullIf(toFloat64(count(avg_visible_duration)), 0) AS avg_visible_duration
			FROM %s GROUP BY bucket
		)`, todayName, shName)
		return ctes2a, ctes2b, outName
	}
	hA, hB, _ := buildSeries("hour", "uni_hour", "page_time")
	// PULSE-236 FILTER-AWARENESS (found on the auditor's own review of b11c9d99/c115598c):
	// day_page_time reproduces ONLY the UNFILTERED Postgres day branch's day-clipped blind spot
	// (GetTimeSeriesStats' past_stats/daily_stats path, sourced from aggregator.go/rollups.go's
	// own per-day-bounded ordered_events — see buildCHMarksSQL's doc comment above). Postgres's
	// FILTERED day branch (stats.go's `if len(filters) > 0` block) never reads a day-clipped
	// stored row at all — a filtered day series is always computed live, from its own
	// `ordered_events` CTE spanning the WHOLE requested range UNCLIPPED, exactly like the
	// hour/week/month branches (it only buckets by day afterward). sessionScopeSQL != "" is
	// filtered-build-or-not's own exact signal here: chfilter.Compile returns sessionScope "1"
	// only when `filters` is empty and a non-empty, already-parenthesized clause set otherwise
	// (chfilter.go's own doc comment), and BuildTodaySinglePassClickHouseFinalQuery is called
	// with "" for literally every unfiltered build (GetDashboardCH's package-level
	// TodaySinglePassClickHouseSQL) and with that non-empty sessionScope for literally every
	// GetDashboardCHFiltered call (chdash/client.go), which itself only runs when len(filters) >
	// 0 (internal/api/stats.go). So reading day_page_time only when sessionScopeSQL == ""
	// matches Postgres's own unfiltered/filtered day-branch split exactly, rather than
	// introducing a NEW divergence for the filtered case that did not exist before the
	// unconditional day_page_time fix.
	dayPageTimeCol := "day_page_time"
	if sessionScopeSQL != "" {
		dayPageTimeCol = "page_time"
	}
	dA, dB, _ := buildSeries("day", "uni_day", dayPageTimeCol)
	ctes = append(ctes, hA, hB, dA, dB)

	// ─── minute series (PUL-16 Phase 2): built only when the caller asks for it ───────────────
	// The minute twin of GetTimeSeriesStats' own minute branch (stats.go), the only Postgres
	// implementation of a minute grain: one row per (minute, visit) — event_count, the visit's
	// page time inside that minute (PageTimeExpr summed, VisitDurationExpr), whether any of it was
	// measured (VisitSignalExpr), the averages of scroll depth and visible time — then one row per
	// minute over those. There is no uniform-visit shortcut here, unlike the hour and day arms
	// above: every pageview is regrouped per (minute, vid) directly from ch_marks, which is what
	// the Postgres branch does too, and the shapes that ask for a minute grain are small (a live
	// window of at most 1,440 minutes, the first three hours of a site-local Today, or an explicit
	// interval=minute range, which ValidateIntervalSpan caps at 7 days). page_time is the
	// unclipped one: the Postgres minute branch always computes live over the whole range, never
	// from a day-clipped stored row, filtered or not. Skipped entirely (minuteSeries false) for
	// every other build, so an hour or day dashboard pays nothing for it.
	if minuteSeries {
		ctes = append(ctes, fmt.Sprintf(`minute_sh AS (
			SELECT toStartOfMinute(toTimeZone(timestamp, %s)) AS bucket, any(sno) AS sno, count(*) AS event_count,
				sum(page_time) AS duration, max(page_time IS NOT NULL) AS has_duration_signal,
				avg(scroll_depth) AS avg_scroll_depth, avg(visible_duration) AS avg_visible_duration
			FROM ch_marks WHERE is_pv
			GROUP BY bucket, vid
		)`, tz))
		ctes = append(ctes, `minute_series_agg AS (
			SELECT bucket, coalesce(sum(event_count), 0) AS pageviews, count(*) AS visits,
				uniqExact(sno) AS visitors,
				sum(duration) FILTER (WHERE has_duration_signal) / nullIf(toFloat64(count(*) FILTER (WHERE has_duration_signal)), 0) AS avg_duration,
				toFloat64(sum(CASE WHEN event_count = 1 THEN 1 ELSE 0 END)) / nullIf(toFloat64(count(*)), 0) * 100 AS bounce_rate,
				sum(avg_scroll_depth) FILTER (WHERE avg_scroll_depth IS NOT NULL) / nullIf(toFloat64(count(avg_scroll_depth)), 0) AS avg_scroll_depth,
				sum(avg_visible_duration) FILTER (WHERE avg_visible_duration IS NOT NULL) / nullIf(toFloat64(count(avg_visible_duration)), 0) AS avg_visible_duration
			FROM minute_sh GROUP BY bucket
		)`)
	}

	ctes = append(ctes, fmt.Sprintf(`hour_grid AS (
		SELECT addHours(toStartOfHour(toTimeZone({start_date:DateTime64(6)}, %s)), number) AS bucket
		FROM numbers(toUInt32(greatest(dateDiff('hour',
			toStartOfHour(toTimeZone({start_date:DateTime64(6)}, %s)),
			toStartOfHour(toTimeZone(least({end_date:DateTime64(6)}, {series_end:DateTime64(6)}), %s))
		) + 1, 0)))
	)`, tz, tz, tz))
	ctes = append(ctes, fmt.Sprintf(`day_grid AS (
		SELECT addDays(toStartOfDay(toTimeZone({start_date:DateTime64(6)}, %s)), number) AS bucket
		FROM numbers(toUInt32(greatest(dateDiff('day',
			toStartOfDay(toTimeZone({start_date:DateTime64(6)}, %s)),
			toStartOfDay(toTimeZone(least({end_date:DateTime64(6)}, {series_end:DateTime64(6)}), %s))
		) + 1, 0)))
	)`, tz, tz, tz))

	// 🔑 `date` is the bucket's REAL INSTANT rendered in UTC (toTimeZone(..., 'UTC')), and
	// ScanTodaySinglePassRows places it in the site's zone with In(loc). Two things this must
	// survive, both measured:
	//   - The UNION below: a DateTime64 carrying a real IANA zone loses the zone when ClickHouse
	//     resolves the common type against the statement's many `CAST(NULL AS Nullable(DateTime64(6)))`
	//     branches, and reaches Go tagged UTC with its ORIGINAL (Brussels) wall-clock digits — i.e.
	//     shifted by the offset. UTC digits are unaffected by that reinterpretation.
	//   - A DST fall-back night (PUL-17): the grid walks real hours, so 26-10-2025 has 25 buckets
	//     and 02:00 CEST and 02:00 CET are two of them. This used to render each bucket through its
	//     wall-clock digits (toString, reparsed as UTC) for Go's rebindWallClock, which gave both
	//     02:00 buckets the SAME timestamp — a duplicated point on every EU site's hourly chart for
	//     one night a year. Per-day state (chdash mergeSeriesHour) always placed them by instant.
	ctes = append(ctes, `s_out AS (
		SELECT toTimeZone(toDateTime64(g.bucket, 6), 'UTC') AS date, coalesce(s.pageviews, 0) AS pageviews, coalesce(s.visitors, 0) AS visitors,
			s.visits, s.bounce_rate, s.avg_duration, s.avg_scroll_depth, s.avg_visible_duration
		FROM hour_grid g LEFT JOIN hour_series_agg s ON s.bucket = g.bucket
		ORDER BY g.bucket
	)`)
	ctes = append(ctes, `s_day_out AS (
		SELECT toTimeZone(toDateTime64(g.bucket, 6), 'UTC') AS date, coalesce(s.pageviews, 0) AS pageviews, coalesce(s.visitors, 0) AS visitors,
			s.visits, s.bounce_rate, s.avg_duration, s.avg_scroll_depth, s.avg_visible_duration
		FROM day_grid g LEFT JOIN day_series_agg s ON s.bucket = g.bucket
		ORDER BY g.bucket
	)`)
	if minuteSeries {
		// The grid walks REAL minutes, from the start's minute to the minute of least(end,
		// series_end), the bound the caller resolved (never a second "now" here) — like hour_grid
		// above and the per-day-state hour grid (chdash mergeSeriesHour), NOT the site's wall
		// clock: a fall-back night's repeated 02:xx minutes are two real minutes each, and a
		// spring-forward night's skipped 02:xx minutes do not exist. 🔴 Here the two engines
		// DIFFER on purpose: GetTimeSeriesStats' minute branch generates WALL-CLOCK minutes, so on
		// those two nights a year it merges two real minutes into one bucket and invents an hour
		// of empty ones; a rolling "last 30 minutes" must be 30 real minutes. Every other minute
		// agrees exactly (TestCHDashboardMinuteSeries*).
		//
		// 🔑 `date` is the bucket's real instant, rendered in UTC, exactly as s_out's (see its
		// comment); ScanTodaySinglePassRows maps it with In(loc).
		ctes = append(ctes, fmt.Sprintf(`minute_grid AS (
			SELECT addMinutes(toStartOfMinute(toTimeZone({start_date:DateTime64(6)}, %s)), number) AS bucket
			FROM numbers(toUInt32(greatest(dateDiff('minute',
				toStartOfMinute(toTimeZone({start_date:DateTime64(6)}, %s)),
				toStartOfMinute(toTimeZone(least({end_date:DateTime64(6)}, {series_end:DateTime64(6)}), %s))
			) + 1, 0)))
		)`, tz, tz, tz))
		ctes = append(ctes, `s_minute_out AS (
			SELECT toTimeZone(toDateTime64(g.bucket, 6), 'UTC') AS date, coalesce(s.pageviews, 0) AS pageviews, coalesce(s.visitors, 0) AS visitors,
				s.visits, s.bounce_rate, s.avg_duration, s.avg_scroll_depth, s.avg_visible_duration
			FROM minute_grid g LEFT JOIN minute_series_agg s ON s.bucket = g.bucket
			ORDER BY g.bucket
		)`)
	}

	// ─── standard dimensions ─────────────────────────────────────────────────────────────────
	// 🔴 PERFORMANCE: `ch_dim_out` is a real TEMPORARY TABLE (buildCHDimOutSQL, a setup stage),
	// NOT a `WITH` CTE defined here — see that function's own doc comment for the measured,
	// 13-reference-re-execution bug this fixed. Every `FROM ch_dim_out WHERE dim = '...'` below
	// is a plain, already-materialized scan, exactly like every other `ch_*` table this final
	// query reads.

	// ─── pages: rank on plain row counts; uniqExact only for the candidate set — same two-phase
	// shape as the Postgres statement, never computing an exact visitor count for a path that
	// cannot make the cut ─────────────────────────────────────────────────────────────────────
	if o.imported {
		// * The cheap ranking counts the imported pageviews too, so a path the import ranks into
		// * the top N is a candidate: the first ranking key (pageviews) is fully known here, and
		// * every row that ranks in the final top N has it at least the N-th largest (design §4.3).
		ctes = append(ctes, `pg_cheap AS (SELECT path, sum(pv) AS pageviews FROM (
			SELECT path, toInt64(count(*)) AS pv FROM ch_marks_narrow WHERE is_pv GROUP BY path
			UNION ALL
			SELECT k1, pageviews FROM ch_imp WHERE card = 'page'
		) GROUP BY path)`)
	} else {
		ctes = append(ctes, `pg_cheap AS (SELECT path, count(*) AS pageviews FROM ch_marks_narrow WHERE is_pv GROUP BY path)`)
	}
	// greatest({limit_n},1), never a bare {limit_n}: a limit of 0 must degrade to the single
	// highest-ranked row, the same escape hatch the Postgres statement's own pg_cand comment
	// documents.
	ctes = append(ctes, `pg_cand AS (
		SELECT path FROM pg_cheap WHERE pageviews >= (
			SELECT coalesce(min(pageviews), 0) FROM (
				SELECT pageviews FROM pg_cheap ORDER BY pageviews DESC LIMIT greatest({limit_n:UInt32}, 1)
			)
		)
	)`)
	ctes = append(ctes, `pg_out AS (
		SELECT path, coalesce(sum(pageviews), 0) AS pageviews, uniqExact(vk) AS visitors,
			sum(bounce_visits) AS n_bounce_visits, sum(visits) AS n_visits,
			sum(duration_sum) FILTER (WHERE duration_measured_visits > 0) / nullIf(toFloat64(sum(duration_measured_visits)), 0) AS avg_duration,
			toFloat64(n_bounce_visits) / nullIf(toFloat64(n_visits), 0) * 100 AS bounce_rate
		FROM (
			SELECT x.path AS path, coalesce(x.mv, v.session_id) AS vk, x.cnt AS pageviews,
				(CASE WHEN v.event_count = 1 THEN 1 ELSE 0 END) AS bounce_visits, 1 AS visits,
				(CASE WHEN v.has_duration_signal THEN v.duration ELSE 0 END) AS duration_sum,
				(CASE WHEN v.has_duration_signal THEN 1 ELSE 0 END) AS duration_measured_visits
			FROM (
				SELECT m.path, m.vid, min(m.visitor_id) AS mv, count(*) AS cnt
				FROM ch_marks_narrow m WHERE m.is_pv AND m.path IN (SELECT path FROM pg_cand)
				GROUP BY m.path, m.vid
			) x
			JOIN ch_visits v ON v.vid = x.vid
		) pv
		GROUP BY path
	)`)

	if o.imported {
		ctes = append(ctes, `pg_merged AS (
		SELECT path, sum(pv) AS pageviews, sum(vis) AS visitors,
			anyIf(br, is_n = 1) AS bounce_rate, anyIf(ad, is_n = 1) AS avg_duration,
			toUInt8(max(is_n) = 0) AS no_native, max(is_i) AS has_imported
		FROM (
			SELECT path, toInt64(pageviews) AS pv, toInt64(visitors) AS vis, bounce_rate AS br, avg_duration AS ad, toUInt8(1) AS is_n, toUInt8(0) AS is_i
			FROM pg_out
			UNION ALL
			SELECT k1, pageviews, visitors, CAST(NULL AS Nullable(Float64)), CAST(NULL AS Nullable(Float64)), toUInt8(0), toUInt8(1)
			FROM ch_imp WHERE card = 'page' AND k1 IN (SELECT path FROM pg_cand)
		) u
		GROUP BY path
	)`)
	}

	// ─── entry / exit ─────────────────────────────────────────────────────────────────────────
	// entrySource is ch_visits for the unfiltered build (unchanged) and ch_eq_visits (the
	// setup-stage qualifying-session population, buildCHEqVisitsSQL) once a filter is active —
	// the ONE place this statement reads a visit population other than ch_visits/ch_nu, and why.
	entrySource := "ch_visits"
	if sessionScopeSQL != "" {
		entrySource = "ch_eq_visits"
	}
	for _, ee := range []struct{ name, col string }{{"entry", "entry_path"}, {"exit", "exit_path"}} {
		if o.imported {
			ctes = append(ctes, fmt.Sprintf(`%s_cheap AS (SELECT value, sum(v) AS visits FROM (
			SELECT %s AS value, toInt64(count(*)) AS v FROM %s GROUP BY %s
			UNION ALL
			SELECT k1, visits FROM ch_imp WHERE card = '%s'
		) GROUP BY value)`, ee.name, ee.col, entrySource, ee.col, ee.name))
		} else {
			ctes = append(ctes, fmt.Sprintf(`%s_cheap AS (SELECT %s AS value, count(*) AS visits FROM %s GROUP BY %s)`, ee.name, ee.col, entrySource, ee.col))
		}
		ctes = append(ctes, fmt.Sprintf(`%s_cand AS (
			SELECT value FROM %s_cheap WHERE visits >= (
				SELECT coalesce(min(visits), 0) FROM (
					SELECT visits FROM %s_cheap ORDER BY visits DESC LIMIT greatest({limit_n:UInt32}, 1)
				)
			)
		)`, ee.name, ee.name, ee.name))
		ctes = append(ctes, fmt.Sprintf(`%s_out AS (
			SELECT %s AS path, count(*) AS visits, uniqExact(vkey) AS visitors
			FROM %s WHERE %s IN (SELECT value FROM %s_cand)
			GROUP BY %s
		)`, ee.name, ee.col, entrySource, ee.col, ee.name, ee.col))
		if o.imported {
			ctes = append(ctes, fmt.Sprintf(`%[1]s_merged AS (
			SELECT path, sum(vs) AS visits, sum(vis) AS visitors, toUInt8(max(is_n) = 0) AS no_native, max(is_i) AS has_imported
			FROM (
				SELECT path, toInt64(visits) AS vs, toInt64(visitors) AS vis, toUInt8(1) AS is_n, toUInt8(0) AS is_i FROM %[1]s_out
				UNION ALL
				SELECT k1, visits, visitors, toUInt8(0), toUInt8(1) FROM ch_imp WHERE card = '%[1]s' AND k1 IN (SELECT value FROM %[1]s_cand)
			) u
			GROUP BY path
		)`, ee.name))
		}
	}

	// ─── campaigns ────────────────────────────────────────────────────────────────────────────
	//
	// The non-pageview (custom event) branch below attributes each event to the visit whose
	// pageview-derived [t0,t1] window contains it, via LEFT ASOF JOIN rather than the natural
	// "LEFT JOIN ... ON v.session_id = m.session_id AND m.timestamp BETWEEN v.t0 AND v.t1": the
	// pinned production ClickHouse (25.8.33.6) REJECTS that outright — "LEFT JOIN ON expression
	// ... contains column from left and right table, which is not supported with
	// join_use_nulls" (code 403) — because this statement's own closing SETTINGS turns
	// join_use_nulls on (for the hour/day zero-fill joins below) and 25.8 refuses ANY
	// join_use_nulls=1 LEFT JOIN whose ON clause mixes a left- and right-table column inside a
	// non-equality comparison, independent of join_algorithm (checked hash/full_sorting_merge/
	// grace_hash/partial_merge directly — all four refuse it identically). ASOF JOIN is built for
	// exactly this "nearest preceding match" shape and is exempt: for each event it picks the
	// visit with the LARGEST t0 at or before the event's timestamp in the same session; the
	// trailing t1 check then drops a match the event's timestamp actually falls AFTER (the
	// gap-between-visits and after-the-last-visit cases), reproducing the original BETWEEN's
	// upper bound exactly. Verified against all five relevant cases (inside a visit, in the gap
	// after one, inside a later visit, after the last visit, before the first visit) and against
	// visit rows arriving out of t0 order.
	//
	// A SENTINEL tuple, not NULL, stands in for "no enclosing visit" below: the perf stream's
	// window-partitioning fix (buildCHMarksSQL) made vid a Tuple(String, UInt64), not a scalar,
	// and ClickHouse refuses BOTH a bare NULL literal unified with a bare Tuple branch ("There is
	// no supertype for types Tuple(...), Nullable(Nothing)", code 386) AND wrapping a Tuple in
	// toNullable ("Nested type Tuple(...) cannot be inside Nullable type", code 43 — the same
	// restriction as splitByChar's Array(String) above, generalised: ClickHouse never allows
	// Nullable to wrap a composite type) — reproduced directly once both fixes landed together;
	// neither alone exposed it. `(m.session_id, maxUInt64)` can never equal a real vid (the
	// window fix's own running index is a per-session sequential count that cannot reach
	// 2^64-1), so c_out's later `LEFT JOIN ch_visits v ON v.vid = sl.vid` finds no match for a
	// sentinel row — byte-identical to what a NULL vid would have produced there — while GROUP BY
	// keeps every event-plus-session's unattributed rows together, exactly as before.
	ctes = append(ctes, `c_slice AS (
		SELECT utm_source, utm_medium, utm_campaign, utm_term, utm_content, session_id, vid,
			coalesce(min(visitor_id), session_id) AS vkey, count(*) AS slice_pageviews
		FROM (
			SELECT m.utm_source, coalesce(m.utm_medium, '') AS utm_medium, coalesce(m.utm_campaign, '') AS utm_campaign,
				coalesce(m.utm_term, '') AS utm_term, coalesce(m.utm_content, '') AS utm_content, m.session_id, m.vid, m.visitor_id
			FROM ch_marks_narrow m WHERE m.is_pv AND m.utm_source IS NOT NULL AND m.utm_source != ''
			UNION ALL
			SELECT m.utm_source, coalesce(m.utm_medium, ''), coalesce(m.utm_campaign, ''),
				coalesce(m.utm_term, ''), coalesce(m.utm_content, ''), m.session_id,
				if(v.vid IS NOT NULL AND m.timestamp <= v.t1, v.vid, (m.session_id, toUInt64(18446744073709551615))) AS vid, m.visitor_id
			FROM ch_marks_narrow m
			LEFT ASOF JOIN ch_visits v ON v.session_id = m.session_id AND m.timestamp >= v.t0
			WHERE NOT m.is_pv AND m.utm_source IS NOT NULL AND m.utm_source != ''
		) e
		GROUP BY utm_source, utm_medium, utm_campaign, utm_term, utm_content, session_id, vid
	)`)
	// 🔴 EXACTNESS: `visits` below is match-aware (`v.event_count > 0`), never a bare literal 1.
	// c_slice carries one row per (utm tuple, session, vid) EVEN when vid is the sentinel
	// `(session_id, maxUInt64)` from the no-enclosing-visit case above — a UTM-tagged session
	// whose only matching event is a custom event with NO pageview ever (so the ASOF join that
	// built c_slice's vid never found a visit to attach to). This statement carries no `SETTINGS
	// join_use_nulls = 1` (see buildTodaySinglePassCHFinalQuery's own doc comment on why), so the
	// LEFT JOIN below fills an unmatched `v.*` with ClickHouse's per-type DEFAULT, not NULL:
	// `v.event_count` reads 0, never NULL. A literal `1 AS visits` therefore counted that
	// sentinel row as a real visit, inflating `n_visits` and (when a group has ZERO real visits)
	// turning bounce_rate's NULL/0 divide into a false, confident `0%` instead of the unmeasured
	// NULL the Postgres oracle's `COUNT(v.vid)` produces — Postgres's LEFT JOIN always NULLs an
	// unmatched right side regardless of any setting, so `COUNT(v.vid)` naturally excludes the
	// no-match rows from its count; `v.event_count > 0` is the ClickHouse-side equivalent, since
	// `ch_visits.event_count` is `count(*) FROM ch_marks WHERE is_pv GROUP BY vid` and can never
	// be 0 for a genuine match (every real visit has at least one pageview by construction) —
	// matched and "zero" cannot be confused. `bounce_visits`/`duration_sum`/
	// `duration_measured_visits` already read correctly on no-match (0, since `v.event_count = 1`
	// and `v.has_duration_signal` are both false against the type-default 0) and needed no change.
	ctes = append(ctes, `c_out AS (
		SELECT utm_source, utm_medium, utm_campaign, utm_term, utm_content,
			uniqExact(vk) AS visitors, coalesce(sum(pageviews), 0) AS pageviews,
			sum(bounce_visits) AS n_bounce_visits, sum(visits) AS n_visits,
			sum(duration_sum) FILTER (WHERE duration_measured_visits > 0) / nullIf(toFloat64(sum(duration_measured_visits)), 0) AS avg_duration,
			toFloat64(n_bounce_visits) / nullIf(toFloat64(n_visits), 0) * 100 AS bounce_rate
		FROM (
			SELECT sl.utm_source, sl.utm_medium, sl.utm_campaign, sl.utm_term, sl.utm_content, sl.vkey AS vk,
				sl.slice_pageviews AS pageviews,
				(CASE WHEN v.event_count = 1 THEN 1 ELSE 0 END) AS bounce_visits,
				(CASE WHEN v.event_count > 0 THEN 1 ELSE 0 END) AS visits,
				(CASE WHEN v.has_duration_signal THEN v.duration ELSE 0 END) AS duration_sum,
				(CASE WHEN v.has_duration_signal THEN 1 ELSE 0 END) AS duration_measured_visits
			FROM c_slice sl LEFT JOIN ch_visits v ON v.vid = sl.vid
		) cc
		GROUP BY utm_source, utm_medium, utm_campaign, utm_term, utm_content
	)`)

	if o.imported {
		ctes = append(ctes, `c_merged AS (
		SELECT utm_source, utm_medium, utm_campaign, utm_term, utm_content, sum(vis) AS visitors, sum(pv) AS pageviews,
			anyIf(br, is_n = 1) AS bounce_rate, anyIf(ad, is_n = 1) AS avg_duration,
			toUInt8(max(is_n) = 0) AS no_native, max(is_i) AS has_imported
		FROM (
			SELECT assumeNotNull(utm_source) AS utm_source, utm_medium, utm_campaign, utm_term, utm_content,
				toInt64(visitors) AS vis, toInt64(pageviews) AS pv, bounce_rate AS br, avg_duration AS ad, toUInt8(1) AS is_n, toUInt8(0) AS is_i
			FROM c_out
			UNION ALL
			SELECT k1, k2, k3, k4, k5, visitors, pageviews, CAST(NULL AS Nullable(Float64)), CAST(NULL AS Nullable(Float64)), toUInt8(0), toUInt8(1)
			FROM ch_imp WHERE card = 'campaign'
		) u
		GROUP BY utm_source, utm_medium, utm_campaign, utm_term, utm_content
	)`)
	}

	// ─── goals: SESSION grain ─────────────────────────────────────────────────────────────────
	ctes = append(ctes, `g_out AS (
		SELECT event_name, toInt32(count) AS count, toInt32(visitors) AS visitors
		FROM (
			SELECT event_name, sum(cnt) AS count, uniqExact(vkey) AS visitors
			FROM (
				SELECT event_name, session_id, coalesce(min(visitor_id), session_id) AS vkey, count(*) AS cnt
				FROM ch_marks WHERE NOT is_pv GROUP BY event_name, session_id
			) ps
			GROUP BY event_name
		) n
	)`)

	if o.imported {
		// * The goals card's merge (GetGoalCounts' n/i/m CTEs): counts and visitors add, the
		// * native parts are kept apart (native_count is the Outbound card's denominator), and an
		// * imported-only name ranks among the rest before the goals limit.
		ctes = append(ctes, `g_merged AS (
		SELECT event_name, sum(c) AS count, sum(v) AS visitors, sum(nc) AS native_count, sum(nv) AS native_visitors,
			toUInt8(max(is_n) = 0) AS no_native, max(is_i) AS has_imported
		FROM (
			SELECT event_name, toInt64(count) AS c, toInt64(visitors) AS v, toInt64(count) AS nc, toInt64(visitors) AS nv,
				toUInt8(1) AS is_n, toUInt8(0) AS is_i
			FROM g_out
			UNION ALL
			SELECT k1, pageviews, visitors, toInt64(0), toInt64(0), toUInt8(0), toUInt8(1) FROM ch_imp WHERE card = 'goal'
		) u
		GROUP BY event_name
	)`)
	}

	// ─── scroll depth: its OWN population and its OWN visit marking ──────────────────────────
	ctes = append(ctes, `sc_pre AS (
		SELECT session_id, timestamp, id, scroll_depth,
			lagInFrame(toNullable(timestamp)) OVER (PARTITION BY session_id ORDER BY timestamp, toString(id)
				ROWS BETWEEN UNBOUNDED PRECEDING AND UNBOUNDED FOLLOWING) AS prev_ts
		FROM ch_marks_narrow WHERE scroll_depth IS NOT NULL
	)`)
	// 🔴 PERFORMANCE: svid is PARTITIONED, same fix and same reasoning as vid/sno above — svid is
	// used ONLY as sc_out's own GROUP BY key (never ordered or displayed), so the tuple
	// `(session_id, <local running index>)`, computed `PARTITION BY session_id` instead of
	// unpartitioned, preserves the identical grouping (one group per real visit) without the
	// single-threaded global sort the original `OVER (ORDER BY session_id, ...)` with no
	// PARTITION BY required.
	ctes = append(ctes, fmt.Sprintf(`sc_marked AS (
		SELECT scroll_depth,
			(session_id, sum(CASE WHEN %s THEN 1 ELSE 0 END)
				OVER (PARTITION BY session_id ORDER BY timestamp, toString(id) ROWS BETWEEN UNBOUNDED PRECEDING AND CURRENT ROW)) AS svid
		FROM sc_pre
	)`, chVisitBoundaryPredicate()))
	ctes = append(ctes, `sc_out AS (
		SELECT
			coalesce(sum(CASE WHEN max_depth >= 25 THEN 1 ELSE 0 END), 0) AS scroll_25,
			coalesce(sum(CASE WHEN max_depth >= 50 THEN 1 ELSE 0 END), 0) AS scroll_50,
			coalesce(sum(CASE WHEN max_depth >= 75 THEN 1 ELSE 0 END), 0) AS scroll_75,
			coalesce(sum(CASE WHEN max_depth >= 100 THEN 1 ELSE 0 END), 0) AS scroll_100,
			coalesce(count(*), 0) AS total_sessions
		FROM (SELECT svid, max(scroll_depth) AS max_depth FROM sc_marked GROUP BY svid) sm
	)`)

	// ─── tagged result set — SAME shape the Postgres statement produces, so
	// database.ScanTodaySinglePassRows needs no engine-specific branch ───────────────────────
	const T = "NULL"
	var sel []string
	sel = append(sel, fmt.Sprintf(`SELECT 'headline' AS card, 1 AS ord, %[1]s AS k1, %[1]s AS k2, %[1]s AS k3, %[1]s AS k4, %[1]s AS k5, CAST(NULL AS Nullable(DateTime64(6))) AS ts,
		toInt64(pageviews) AS n1, toInt64(visitors) AS n2, toInt64(bounce_visits) AS n3, toInt64(duration_measured_visits) AS n4, toInt64(visits) AS n5,
		bounce_rate AS f1, avg_duration AS f2, avg_scroll_depth AS f3, avg_visible_duration AS f4 FROM h_out`, T))
	// 🔴 `visits` is CASE-guarded here too, not just on series_day — a regression this stream's
	// own removal of the blanket `SETTINGS join_use_nulls = 1` (see the final query's doc comment)
	// would otherwise have introduced. `pageviews`/`visitors` are already `coalesce(_, 0)`'d in
	// s_out, and `bounce_rate`/`avg_duration`/`avg_scroll_depth`/`avg_visible_duration` are already
	// Nullable from their own `nullIf`-based division (NULL on no match regardless of
	// join_use_nulls) — proven equal to the Postgres oracle by TestCHDashboardDaySeriesEquivalence
	// and TestCHDashboardDSTAndMultiDayRange. `visits` (`count(*)`, a plain non-nullable int) is
	// the ONE raw column this statement reads with no coalesce and no Nullable type of its own: at
	// an unmatched (zero-visitor) hour it read ClickHouse's type-default 0 once join_use_nulls
	// stopped promoting it to NULL, where the per-card Postgres oracle reports NULL — caught by
	// TestCHDashboardHeadlineSeriesScrollEquivalence before this guard was added.
	sel = append(sel, fmt.Sprintf(`SELECT 'series', row_number() OVER (ORDER BY date), %[1]s, %[1]s, %[1]s, %[1]s, %[1]s, date,
		toInt64(pageviews), toInt64(visitors), CASE WHEN visitors > 0 THEN toInt64(visits) END, NULL, NULL, bounce_rate, avg_duration, avg_scroll_depth, avg_visible_duration FROM s_out`, T))
	if minuteSeries {
		// The minute twin of 'series' above, with the same visits guard: an unmatched minute reads
		// NULL visits, as the Postgres LEFT JOIN does, never ClickHouse's type-default 0.
		sel = append(sel, fmt.Sprintf(`SELECT 'series_minute', row_number() OVER (ORDER BY date), %[1]s, %[1]s, %[1]s, %[1]s, %[1]s, date,
		toInt64(pageviews), toInt64(visitors), CASE WHEN visitors > 0 THEN toInt64(visits) END, NULL, NULL, bounce_rate, avg_duration, avg_scroll_depth, avg_visible_duration FROM s_minute_out`, T))
	}
	sel = append(sel, fmt.Sprintf(`SELECT 'series_day', row_number() OVER (ORDER BY date), %[1]s, %[1]s, %[1]s, %[1]s, %[1]s, date,
		toInt64(pageviews), toInt64(visitors),
		CASE WHEN visitors > 0 THEN toInt64(visits) END, NULL, NULL,
		CASE WHEN visitors > 0 THEN bounce_rate END, CASE WHEN visitors > 0 THEN avg_duration END,
		CASE WHEN visitors > 0 THEN avg_scroll_depth END, CASE WHEN visitors > 0 THEN avg_visible_duration END
		FROM s_day_out`, T))

	for _, d := range todaySinglePassDims {
		if d.special == "language_group" {
			sel = append(sel, `SELECT 'language_group', row_number() OVER (ORDER BY value), value, NULL, NULL, NULL, NULL, CAST(NULL AS Nullable(DateTime64(6))),
				toInt64(pageviews), toInt64(visitors), NULL, NULL, NULL, bounce_rate, avg_duration, NULL, NULL
				FROM ch_dim_out WHERE dim = 'language_group'`)
			continue
		}
		k2 := T
		keys := "value"
		if d.parentCol != "" {
			k2 = "parent"
			keys = "value, parent"
		}
		hide := ""
		if d.hide {
			hide = " AND ({hide_unknown:UInt8} = 0 OR (value NOT IN ('Unknown', '')"
			if d.parentCol != "" {
				hide += " AND parent NOT IN ('Unknown', '')"
			}
			hide += "))"
		}
		limitClause := ""
		if lp := chLimitParam(d.limitParam); lp != "" {
			limitClause = "WHERE rn <= " + lp
		}
		if o.imported && d.key != "timezone" {
			// * ch_dim_merged: native + imported, one row per key, ranked and limited only now
			// * (rule 5); n3 carries the row's presence flags. timezone is never imported.
			sel = append(sel, fmt.Sprintf(`SELECT * FROM (SELECT '%s' AS card, row_number() OVER (ORDER BY %s, %s) AS rn, value AS k1, %s AS k2, NULL AS k3, NULL AS k4, NULL AS k5, CAST(NULL AS Nullable(DateTime64(6))) AS ts,
			toInt64(pageviews) AS n1, toInt64(visitors) AS n2, toInt64(no_native) + %d * toInt64(has_imported) AS n3, NULL AS n4, NULL AS n5, bounce_rate AS f1, avg_duration AS f2, NULL AS f3, NULL AS f4
			FROM ch_dim_merged WHERE dim = '%s'%s) z %s`,
				d.key, todaySinglePassDimOrderBy, keys, k2, importedFlagImported, d.key, hide, limitClause))
		} else {
			sel = append(sel, fmt.Sprintf(`SELECT * FROM (SELECT '%s' AS card, row_number() OVER (ORDER BY %s, %s) AS rn, value AS k1, %s AS k2, NULL AS k3, NULL AS k4, NULL AS k5, CAST(NULL AS Nullable(DateTime64(6))) AS ts,
			toInt64(pageviews) AS n1, toInt64(visitors) AS n2, NULL AS n3, NULL AS n4, NULL AS n5, bounce_rate AS f1, avg_duration AS f2, NULL AS f3, NULL AS f4
			FROM ch_dim_out WHERE dim = '%s'%s) z %s`,
				d.key, todaySinglePassDimOrderBy, keys, k2, d.key, hide, limitClause))
		}
		if d.key == "language" {
			sel = append(sel, `SELECT 'language_all', row_number() OVER (ORDER BY value), value, NULL, NULL, NULL, NULL, CAST(NULL AS Nullable(DateTime64(6))),
				toInt64(pageviews), toInt64(visitors), NULL, NULL, NULL, bounce_rate, avg_duration, NULL, NULL
				FROM ch_dim_out WHERE dim = 'language'`)
		}
	}

	if o.imported {
		flags := fmt.Sprintf("toInt64(no_native) + %d * toInt64(has_imported)", importedFlagImported)
		sel = append(sel, `SELECT * FROM (SELECT 'page' AS card, row_number() OVER (ORDER BY pageviews DESC, visitors DESC, path) AS rn, path AS k1, NULL AS k2, NULL AS k3, NULL AS k4, NULL AS k5, CAST(NULL AS Nullable(DateTime64(6))) AS ts,
		toInt64(pageviews) AS n1, toInt64(visitors) AS n2, `+flags+` AS n3, NULL AS n4, NULL AS n5, bounce_rate AS f1, avg_duration AS f2, NULL AS f3, NULL AS f4
		FROM pg_merged) z WHERE rn <= {limit_n:UInt32}`)
		for _, name := range []string{"entry", "exit"} {
			sel = append(sel, fmt.Sprintf(`SELECT * FROM (SELECT '%s' AS card, row_number() OVER (ORDER BY visits DESC, path) AS rn, path AS k1, NULL AS k2, NULL AS k3, NULL AS k4, NULL AS k5, CAST(NULL AS Nullable(DateTime64(6))) AS ts,
			toInt64(visits) AS n1, toInt64(visitors) AS n2, %s AS n3, NULL AS n4, NULL AS n5, NULL AS f1, NULL AS f2, NULL AS f3, NULL AS f4
			FROM %s_merged) z WHERE rn <= {limit_n:UInt32}`, name, flags, name))
		}
		sel = append(sel, `SELECT * FROM (SELECT 'campaign' AS card, row_number() OVER (ORDER BY visitors DESC, utm_source, utm_medium, utm_campaign, utm_term, utm_content) AS rn,
		utm_source AS k1, utm_medium AS k2, utm_campaign AS k3, utm_term AS k4, utm_content AS k5, CAST(NULL AS Nullable(DateTime64(6))) AS ts,
		toInt64(visitors) AS n1, toInt64(pageviews) AS n2, `+flags+` AS n3, NULL AS n4, NULL AS n5, bounce_rate AS f1, avg_duration AS f2, NULL AS f3, NULL AS f4
		FROM c_merged) z WHERE rn <= {limit_n:UInt32}`)
		sel = append(sel, `SELECT * FROM (SELECT 'goal' AS card, row_number() OVER (ORDER BY count DESC, event_name) AS rn, event_name AS k1, CAST(NULL AS Nullable(String)) AS k2, NULL AS k3, NULL AS k4, NULL AS k5, CAST(NULL AS Nullable(DateTime64(6))) AS ts,
		toInt64(count) AS n1, toInt64(visitors) AS n2, toInt64(native_count) AS n3, toInt64(native_visitors) AS n4, `+flags+` AS n5, NULL AS f1, NULL AS f2, NULL AS f3, NULL AS f4
		FROM g_merged) z WHERE rn <= {goals_limit:UInt32}`)
	} else {
		sel = append(sel, `SELECT * FROM (SELECT 'page' AS card, row_number() OVER (ORDER BY pageviews DESC, visitors DESC, path) AS rn, path AS k1, NULL AS k2, NULL AS k3, NULL AS k4, NULL AS k5, CAST(NULL AS Nullable(DateTime64(6))) AS ts,
		toInt64(pageviews) AS n1, toInt64(visitors) AS n2, NULL AS n3, NULL AS n4, NULL AS n5, bounce_rate AS f1, avg_duration AS f2, NULL AS f3, NULL AS f4
		FROM pg_out) z WHERE rn <= {limit_n:UInt32}`)

		for _, name := range []string{"entry", "exit"} {
			sel = append(sel, fmt.Sprintf(`SELECT * FROM (SELECT '%s' AS card, row_number() OVER (ORDER BY visits DESC, path) AS rn, path AS k1, NULL AS k2, NULL AS k3, NULL AS k4, NULL AS k5, CAST(NULL AS Nullable(DateTime64(6))) AS ts,
			toInt64(visits) AS n1, toInt64(visitors) AS n2, NULL AS n3, NULL AS n4, NULL AS n5, NULL AS f1, NULL AS f2, NULL AS f3, NULL AS f4
			FROM %s_out) z WHERE rn <= {limit_n:UInt32}`, name, name))
		}

		sel = append(sel, `SELECT * FROM (SELECT 'campaign' AS card, row_number() OVER (ORDER BY visitors DESC, utm_source, utm_medium, utm_campaign, utm_term, utm_content) AS rn,
		utm_source AS k1, utm_medium AS k2, utm_campaign AS k3, utm_term AS k4, utm_content AS k5, CAST(NULL AS Nullable(DateTime64(6))) AS ts,
		toInt64(visitors) AS n1, toInt64(pageviews) AS n2, NULL AS n3, NULL AS n4, NULL AS n5, bounce_rate AS f1, avg_duration AS f2, NULL AS f3, NULL AS f4
		FROM c_out) z WHERE rn <= {limit_n:UInt32}`)

		sel = append(sel, `SELECT * FROM (SELECT 'goal' AS card, row_number() OVER (ORDER BY count DESC, event_name) AS rn, event_name AS k1, CAST(NULL AS Nullable(String)) AS k2, NULL AS k3, NULL AS k4, NULL AS k5, CAST(NULL AS Nullable(DateTime64(6))) AS ts,
		toInt64(count) AS n1, toInt64(visitors) AS n2, NULL AS n3, NULL AS n4, NULL AS n5, NULL AS f1, NULL AS f2, NULL AS f3, NULL AS f4
		FROM g_out) z WHERE rn <= {goals_limit:UInt32}`)
	}

	sel = append(sel, `SELECT 'scroll' AS card, 1 AS ord, NULL AS k1, NULL AS k2, NULL AS k3, NULL AS k4, NULL AS k5, CAST(NULL AS Nullable(DateTime64(6))) AS ts,
		toInt64(scroll_25) AS n1, toInt64(scroll_50) AS n2, toInt64(scroll_75) AS n3, toInt64(scroll_100) AS n4, toInt64(total_sessions) AS n5, NULL AS f1, NULL AS f2, NULL AS f3, NULL AS f4
		FROM sc_out`)

	// 🔴 NO `SETTINGS join_use_nulls = 1` here — measured against the pinned production tag
	// (25.8.33.6): with that setting on, ClickHouse refuses ANY LEFT JOIN whose ON clause carries
	// so much as one non-equality predicate referencing both tables (`Cannot determine join keys`
	// / `contains column from left and right table, which is not supported with join_use_nulls`),
	// even alongside a perfectly good equality key — reproduced in isolation down to a bare
	// `ON a = b AND x >= y`. The campaigns derivation's `ch_marks_narrow m LEFT JOIN ch_visits v
	// ON v.session_id = m.session_id AND m.timestamp BETWEEN v.t0 AND v.t1` needs exactly that
	// shape (attach a custom event to the one visit whose time range contains it), so the setting
	// and this join cannot coexist. It is also not needed: every aggregate this statement reads
	// through a LEFT JOIN with no match is already Nullable in its OWN type (`avg_duration`,
	// `bounce_rate`, `avg_scroll_depth`, `avg_visible_duration` all divide through `nullIf`, so an
	// unmatched row reads NULL regardless of this setting — join_use_nulls only changes
	// NON-nullable columns), and the one non-nullable case (`pageviews`/`visitors`/`visits`,
	// plain counts) is already wrapped in `coalesce(_, 0)` everywhere a zero-vs-absent read
	// matters, which returns the identical 0 whether the unmatched value arrives as ClickHouse's
	// own type-default 0 (this setting off) or as NULL (this setting on). Verified by running
	// every TestCHDashboard* equivalence case (including the DST/multi-day and empty-bucket
	// scenarios most likely to expose a difference) with the setting removed: all pass, byte-for-
	// byte, against the real Postgres oracle.
	return "WITH " + strings.Join(ctes, ",\n") +
		"\nSELECT * FROM (\n" + strings.Join(sel, "\nUNION ALL\n") + "\n) AS t\nORDER BY card, ord"
}

// TodaySinglePassClickHouseSQL is the final statement, built once at package init — a pure
// function of its named parameters (site_id, start_date, end_date, tz, series_end, limit_n,
// country_limit, goals_limit, hide_unknown), never of anything else, run AFTER
// TodaySinglePassClickHouseSetupSQL on the same connection. One statement covers both series
// granularities (like its Postgres twin always computes both `series` and `series_day`); the
// caller picks the one matching TodaySinglePassInput.Interval. Unfiltered —
// BuildTodaySinglePassClickHouseFinalQuery("") frozen at init, byte for byte.
var TodaySinglePassClickHouseSQL = BuildTodaySinglePassClickHouseFinalQuery("")

// TodaySinglePassClickHouseMinuteSQL is TodaySinglePassClickHouseSQL plus the minute series
// ('series_minute', TodayDashboard.SeriesMinute), frozen at init the same way. GetDashboardCH runs
// it instead whenever TodaySinglePassInput.WantsMinuteSeries is true.
var TodaySinglePassClickHouseMinuteSQL = BuildTodaySinglePassClickHouseFinalQueryOpts("", true)

// BuildTodaySinglePassClickHouseFinalQuery is buildTodaySinglePassCHFinalQuery, exported for the
// filtered dashboard engine (internal/analytics/chdash) to call per request with a compiled
// filter's SessionScope — see that function's own doc comment for sessionScopeSQL's contract.
// It never carries the minute series; BuildTodaySinglePassClickHouseFinalQueryOpts does on request.
func BuildTodaySinglePassClickHouseFinalQuery(sessionScopeSQL string) string {
	return buildTodaySinglePassCHFinalQuery(sessionScopeSQL, false)
}

// BuildTodaySinglePassClickHouseFinalQueryOpts is BuildTodaySinglePassClickHouseFinalQuery with the
// minute series added when minuteSeries is true (buildTodaySinglePassCHFinalQuery's minute arm).
func BuildTodaySinglePassClickHouseFinalQueryOpts(sessionScopeSQL string, minuteSeries bool) string {
	return buildTodaySinglePassCHFinalQuery(sessionScopeSQL, minuteSeries)
}

// TodaySinglePassClickHouseParams returns every statement's named parameters as a plain map,
// built from the SAME TodaySinglePassInput the Postgres path consumes — one input shape, two
// engines. A map, not clickhouse-go's own driver.NamedValue, so this package (database) never
// imports a specific SQL driver: internal/analytics/chdash converts each entry with
// clickhouse.Named at the call site, where the driver dependency belongs. The SAME map is passed
// to every one of TodaySinglePassClickHouseSetupSQL's statements and to the final query — every
// statement only uses the subset of parameters it needs, and passing extras is harmless.
func TodaySinglePassClickHouseParams(in TodaySinglePassInput) map[string]any {
	hideUnknown := uint8(0)
	if in.HideUnknownLocations {
		hideUnknown = 1
	}
	return map[string]any{
		"site_id":       in.SiteID,
		"start_date":    in.StartDate.UTC(),
		"end_date":      in.EndDate.UTC(),
		"tz":            in.Timezone,
		"series_end":    in.SeriesEnd.UTC(),
		"limit_n":       uint32(in.Limit),
		"country_limit": uint32(in.CountryLimit),
		"goals_limit":   uint32(in.GoalsLimit),
		"hide_unknown":  hideUnknown,
	}
}
