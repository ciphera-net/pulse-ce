package daystate

import (
	"fmt"
	"strings"

	"github.com/ciphera/pulse-backend/internal/analytics/chevents"
	"github.com/ciphera/pulse-backend/internal/database"
)

// ─── The day-scoped setup pipeline (§2.1, §4.1 Builder steps 1-4, the Q2 midnight split) ──────
//
// This is a SEPARATE derivation from database.BuildTodaySinglePassClickHouseSetupSQL, not a
// reuse of it, for one deliberate reason: the live dashboard engine's `vid` is windowed
// `PARTITION BY session_id` ALONE, so one continuous session is one visit even when its rows
// straddle a site-local midnight (correct for the LIVE/raw path, which answers over whatever
// range it is asked and must match Postgres's own un-day-bounded per-card queries). The STATE
// BUILDER must instead implement design ruling Q2 ("split visits at the site-local midnight"),
// because that is what makes a day's state decomposable "by definition" (design §4.3) rather
// than merely "structurally rare" (§1.4 finding 1) — C1 no longer needs a crossing-session
// escape hatch to raw, it holds unconditionally once a visit cannot physically span two days.
//
// The mechanism: every per-session window below partitions by (session_id, <site-local day
// expression>) instead of session_id alone. A session whose rows fall on two different
// site-local days is therefore windowed as if it were two separate sessions, one per day — the
// exact Q2 split — and because every window expression is inlined (never read back through a
// SELECT-list alias ClickHouse may or may not resolve inside a WINDOW clause), this holds
// whether the underlying scan covers one day or a whole small-site chunk of several days in one
// statement (chunk.go): a session's day-D rows and day-(D+1) rows land in different window
// partitions regardless of how wide the surrounding scan is, so chunking several days into one
// CREATE TEMPORARY TABLE call changes nothing about per-day correctness, only how many days'
// rows share one scan.
//
// A consequence worth stating plainly: because `vid` can never cross a day boundary here, every
// visit is trivially "uniform on day" — there is no day-coarseness change-mask bit and no
// day-clipped second `next_ts` (today_single_pass_ch_sql.go's `day_next_ts`/`day_page_time`
// machinery, which exists ONLY because the live engine's vid is NOT day-split). The change mask
// below carries one bit per raw dimension column plus one for the HOUR grain only (a visit can
// still legitimately span two hour buckets of the same day, e.g. 13:58-14:05, so ds_bucket's
// hour rows still need the uniform/non-uniform regroup the live engine's series machinery does).

// dsRawCols is database.DaystateRawCols, unchanged — the same shared registry the live CH/PG
// statements compose, never a fourth hand-copied literal of the column list.
var dsRawCols = database.DaystateRawCols

// dsEpochDiff/dsVisitBoundaryPredicate/dsNextGapExpr are the ClickHouse epoch-seconds arithmetic
// today_single_pass_ch_sql.go's chEpochDiff/chVisitBoundaryPredicate/chNextGapExpr already use,
// reproduced locally rather than imported (those are package-private in `database`, and this
// package already gets the genuinely shared pieces — ChannelCaseExpr, LanguageGroupKeyExpr, the
// dimension registry — through the exported surface added for exactly that purpose).
func dsEpochDiff(later, earlier string) string {
	return fmt.Sprintf("((toUnixTimestamp64Micro(%s) - toUnixTimestamp64Micro(%s)) / 1000000.)", later, earlier)
}

func dsVisitBoundaryPredicate() string {
	return fmt.Sprintf("prev_ts IS NULL OR %s > 1800", dsEpochDiff("timestamp", "prev_ts"))
}

func dsNextGapExpr() string { return dsEpochDiff("next_ts", "timestamp") }

// page_time is database.CHPageTimeExpr — the ONE ClickHouse definition of PageTimeExpr. This file
// carried its own byte-identical copy (dsLegacyPageTimeExpr/dsRowDwellExpr/dsPageTimeExpr) until
// Phase 4 step 4 collapsed them, so DefHash did not move (TestPageTimeIsTheSharedDefinition).

// dsIsDistinctFrom is chIsDistinctFrom's hand-rolled null-safe "a IS DISTINCT FROM b" — see that
// function's doc comment (today_single_pass_ch_sql.go) for why the literal SQL syntax is unusable
// on the pinned production ClickHouse tag outside a JOIN ON clause.
func dsIsDistinctFrom(a, b string) string {
	return fmt.Sprintf("(((%s) IS NULL) != ((%s) IS NULL)) OR ((%s) IS NOT NULL AND (%s) IS NOT NULL AND (%s) != (%s))", a, b, a, b, a, b)
}

// dsHourBit is one past the last raw-dimension bit — the ONLY coarseness bit this builder needs
// (see the package doc above for why there is no day bit here).
var dsHourBit = 1 << len(dsRawCols)

// dsChangeMaskExpr composes `chg`: one term per raw dimension column, plus one for the hour
// grain, summed (ClickHouse has no infix `|`; sum and bitwise-OR agree because every term is 0
// or a distinct power of two). hourCol is the ALREADY-COMPUTED `hour` column from the `raw` CTE
// (buildMarksSQL's own doc comment on why: a query parameter may appear inside a window
// FUNCTION's argument, as `lagInFrame(hourCol) OVER w` does here, but never inside the WINDOW
// definition's own PARTITION BY — this expression lives entirely in the former, so there is
// nothing left here that needs {tz} at all).
func dsChangeMaskExpr(hourCol string) string {
	var parts []string
	for i, c := range dsRawCols {
		lag := fmt.Sprintf("lagInFrame(%s) OVER w", c)
		parts = append(parts, fmt.Sprintf("(CASE WHEN %s THEN %d ELSE 0 END)", dsIsDistinctFrom(c, lag), 1<<i))
	}
	hourLag := fmt.Sprintf("lagInFrame(%s) OVER w", hourCol)
	parts = append(parts, fmt.Sprintf("(CASE WHEN %s THEN %d ELSE 0 END)", dsIsDistinctFrom(hourCol, hourLag), dsHourBit))
	return strings.Join(parts, " +\n\t\t\t")
}

// dsDimValueExpr/dsDimParentExpr: todaySinglePassDim.valueExpr/parentExpr's ClickHouse shape
// (chDimValueExpr/chDimParentExpr), composed from the EXPORTED registry (database.DaystateDim)
// and the two genuinely portable shared constants (database.ChannelCaseExpr,
// database.LanguageGroupKeyExpr) rather than a local re-derivation of either expression.
func dsChannelExpr(referrerCol, utmMediumCol string) string {
	expr := database.ChannelCaseExpr
	expr = strings.ReplaceAll(expr, "COALESCE(utm_medium, '')", "coalesce("+utmMediumCol+", '')")
	expr = strings.ReplaceAll(expr, "LOWER(referrer)", "lower("+referrerCol+")")
	expr = strings.ReplaceAll(expr, "referrer IS NOT NULL AND referrer != ''", referrerCol+" IS NOT NULL AND "+referrerCol+" != ''")
	return expr
}

func dsLanguageGroupExpr(col string) string {
	notNull := fmt.Sprintf("coalesce(%s, '')", col)
	return fmt.Sprintf(`CASE
			WHEN %s IS NULL OR %s = '' THEN 'Unknown'
			ELSE coalesce(nullIf(lower(splitByChar('-', splitByChar('@', %s)[1])[1]), ''), 'Unknown')
		END`, col, col, notNull)
}

func dsDimValueExpr(d database.DaystateDim) string {
	switch d.Special {
	case "channel":
		return dsChannelExpr("referrer", "utm_medium")
	case "language_group":
		return dsLanguageGroupExpr("language")
	default:
		return fmt.Sprintf("coalesce(%s, '%s')", d.Col, d.Fallback)
	}
}

func dsDimParentExpr(d database.DaystateDim) string {
	if d.ParentCol == "" {
		return "''"
	}
	return fmt.Sprintf("coalesce(%s, '%s')", d.ParentCol, d.ParentFallback)
}

// ─── Temporary table names, fixed per connection — see buildMarksAndVisitsSQL's own doc comment
// on why they are plain constants rather than request-derived (a day-state build never runs two
// chunks concurrently on the same *sql.Conn, so there is no collision to avoid by naming).
const (
	tmpMarks = "dstate_marks"
	tmpVisit = "dstate_visits"
	tmpNu    = "dstate_nu"
)

func init() {
	// Columns, whatever the process's mode: Join reads the same values (chevents' doc; proven by the
	// engagement equivalence suite), so switching CH_ENGAGEMENT_READ must not invalidate every day's
	// state the way a real change to this SQL does.
	registerFingerprint(func() string { return buildMarksSQL(chevents.Columns) })
	registerFingerprint(func() string { return buildVisitsSQL() })
	registerFingerprint(func() string { return buildNuSQL() })
	registerFingerprint(func() string { return strings.Join(DropTemporaryTablesSQL(), ";") })
}

// buildMarksSQL materializes dstate_marks: every qualifying pageview/event row of the scanned
// chunk range, tagged with its site-local `day`/`hour`, its (session_id, day)-partitioned `vid`,
// `is_first`/`is_last`, and `page_time` — the day-split twin of today_single_pass_ch_sql.go's
// `ev`+`marks` CTEs. Named-parameter contract: {site_id:UUID}, {chunk_start:DateTime64(6)},
// {chunk_end:DateTime64(6)}, {tz:String}.
//
// 🔴 THREE CTEs, not two — a correctness-forced split, measured, not stylistic (mirrors
// today_single_pass_ch_sql.go's own "FOUR STATEMENTS, NOT ONE" doc comment in spirit: a real
// ClickHouse limitation found by running this, not by reading the manual). The first draft
// computed `day`/`hour` inline (`toStartOfDay(toTimeZone(timestamp, {tz:String}))`) directly
// inside a WINDOW clause's own PARTITION BY list, nested inside a `WITH name AS (...)` CTE.
// That raises `Code: 456 … Query parameter 'tz' was not set` on the pinned production tag
// (25.8.33.6) — reproduced down to the minimal case (a bare WITH-CTE whose WINDOW clause's
// PARTITION BY references ANY query parameter), even though the SAME parameter resolves fine
// everywhere else in the SAME statement: a plain SELECT-list expression inside that CTE's WHERE
// clause, or a window FUNCTION's ARGUMENT (`lagInFrame(toStartOfHour(toTimeZone(timestamp, tz)))
// OVER w`, which chChangeMaskExpr/dsChangeMaskExpr's hour bit already uses safely, because `tz`
// there sits inside the function call being windowed, never inside the WINDOW definition's own
// PARTITION BY). So `raw` computes `day`/`hour` as ordinary, parameter-using SELECT-list columns
// with NO window function in the same CTE; `ev` and `marks` each window over the PRECEDING CTE's
// already-materialized `day` column — a bare column reference, never a parameter — which is
// exactly the shape every WINDOW clause in today_single_pass_ch_sql.go already uses (it never
// puts a parameter inside a PARTITION BY list either, for what is now a confirmed reason rather
// than a style choice this file independently arrived at).
//
// Phase 4 step 4: the scan's FROM is chevents.Source (pulse.events, or pulse.events with
// pulse.event_engagement max-merged on), bounded by this chunk's site and [chunk_start, chunk_end).
func buildMarksSQL(m chevents.Mode) string {
	tz := "{tz:String}"
	rawCols := strings.Join(dsRawCols, ", ")

	// 🔴 `hour` is the REAL zoned instant (toStartOfHour(toTimeZone(...))), never the
	// wall-clock-digits-reparsed-as-UTC trick today_single_pass_ch_sql.go's `s_out`/`s_day_out`
	// apply — and that file applies it only at FINAL OUTPUT time, as a display-only relabelling,
	// after every row the result could ever need already exists and is correctly distinct (see
	// that file's own doc comment on `s_out`). This column used to apply the same relabelling
	// HERE instead, before any grouping, which collapses two real, 1-hour-apart UTC instants
	// that share one local wall-clock label into a SINGLE value on a DST fall-back day
	// (toStartOfHour truncates each instant correctly; the toString/toDateTime64 round trip
	// formats both to the identical "02:00:00" digits and reparses them as the same UTC
	// instant) — InsertBucketSQL's GROUP BY day, bucket then silently sums both into one row,
	// dropping a whole hour-slot from the series and merging two real hours' traffic into one.
	// Keeping the real zoned value here (matching today_single_pass_ch_sql.go's own upstream
	// `hourExpr`) keeps `hour` correctly distinct through marks/visits/nu and into ds_bucket's
	// GROUP BY; ClickHouse implicitly reattaches ds_bucket.hour's declared DateTime64(6,'UTC')
	// on INSERT, which changes the DISPLAY tag but never the underlying instant.
	raw := fmt.Sprintf(`raw AS (
		SELECT id, session_id, visitor_id, timestamp, event_name, (event_name = 'pageview') AS is_pv,
			path, referrer, utm_source, utm_medium, utm_campaign, utm_term, utm_content,
			country, city, region, device_type, screen_resolution, browser, os, language, timezone,
			duration, visible_duration, engaged_duration, scroll_depth,
			toDate(toStartOfDay(toTimeZone(timestamp, %[1]s))) AS day,
			toStartOfHour(toTimeZone(timestamp, %[1]s)) AS hour
		FROM %[2]s
		WHERE site_id = {site_id:UUID} AND _deleted = 0 AND excluded = false`+database.MarkedRowsExcludedCH("")+database.HeldSessionsExcludedCH("", database.HoldsScopeSite)+`
			AND timestamp >= {chunk_start:DateTime64(6)} AND timestamp < {chunk_end:DateTime64(6)}
	)`, tz, chevents.Source(m, "", dsMarksScope))

	ev := fmt.Sprintf(`ev AS (
		SELECT id, session_id, visitor_id, timestamp, event_name, is_pv,
			path, utm_source, utm_campaign, utm_term, utm_content, %s,
			visible_duration, scroll_depth, duration, engaged_duration, day, hour,
			lagInFrame(toNullable(timestamp)) OVER w AS prev_ts,
			leadInFrame(toNullable(timestamp)) OVER w AS next_ts,
			(%s) AS chg
		FROM raw
		WINDOW w AS (PARTITION BY session_id, is_pv, day ORDER BY timestamp, toString(id)
			ROWS BETWEEN UNBOUNDED PRECEDING AND UNBOUNDED FOLLOWING)
	)`, rawCols, dsChangeMaskExpr("hour"))

	marks := fmt.Sprintf(`marks AS (
		SELECT session_id, visitor_id, timestamp, id, is_pv, event_name,
			path, utm_source, utm_campaign, utm_term, utm_content, %s,
			visible_duration, scroll_depth, chg, day, hour,
			tuple(session_id, day,
				sum(CASE WHEN is_pv AND (%s) THEN 1 ELSE 0 END)
					OVER (PARTITION BY session_id, day ORDER BY is_pv, timestamp, toString(id)
						ROWS BETWEEN UNBOUNDED PRECEDING AND CURRENT ROW)) AS vid,
			session_id AS sno,
			(%s) AS is_first,
			(next_ts IS NULL OR %s > 1800) AS is_last,
			%s AS page_time
		FROM ev
	)`, rawCols, dsVisitBoundaryPredicate(), dsVisitBoundaryPredicate(), dsNextGapExpr(), database.CHPageTimeExpr())

	return "CREATE TEMPORARY TABLE " + tmpMarks + " AS\nWITH " + raw + ",\n" + ev + ",\n" + marks +
		"\nSELECT * FROM marks\nSETTINGS do_not_merge_across_partitions_select_final = 1"
}

// buildVisitsSQL materializes dstate_visits (one row per vid) from dstate_marks — visits_raw +
// visits, day-split twin of buildCHVisitsSQL. `day`/`hour` are carried through via any() because
// every row of one vid shares both by construction (the window above cannot mix days, and a
// visit's own FIRST pageview's hour is what every "uniform on hour" card reads, matching the live
// engine's own first_hour convention).
func buildVisitsSQL() string {
	rawCols := strings.Join(dsRawCols, ", ")
	var unis []string
	for _, d := range database.DaystateDims() {
		unis = append(unis, fmt.Sprintf("bitAnd(vmask, %d) = 0 AS uni_%s", dsDimChangeMaskBits(d), d.Key))
	}
	unis = append(unis, fmt.Sprintf("bitAnd(vmask, %d) = 0 AS uni_hour", dsHourBit))
	firsts := make([]string, len(dsRawCols))
	for i, c := range dsRawCols {
		firsts[i] = fmt.Sprintf("anyIf(%s, is_first) AS %s", c, c)
	}

	visitsRaw := fmt.Sprintf(`visits_raw AS (
		SELECT vid,
			any(session_id) AS vsession_id,
			any(sno) AS sno,
			any(day) AS day,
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
			%s,
			coalesce(groupBitOr(chg) FILTER (WHERE NOT is_first), 0) AS vmask
		FROM %s WHERE is_pv
		GROUP BY vid
	)`, strings.Join(firsts, ",\n\t\t\t"), tmpMarks)

	visits := fmt.Sprintf(`visits AS (
		SELECT vid, vsession_id AS session_id, sno, day, vkey, event_count, duration, has_duration_signal,
			avg_scroll_depth, avg_visible_duration, t0, t1, entry_path, exit_path, first_hour,
			%s,
			%s
		FROM visits_raw
	)`, rawCols, strings.Join(unis, ",\n\t\t\t"))

	return "CREATE TEMPORARY TABLE " + tmpVisit + " AS\nWITH " + visitsRaw + ",\n" + visits + "\nSELECT * FROM visits"
}

// buildNuSQL materializes dstate_nu — every pageview of a visit that is non-uniform on at least
// one dimension OR the hour grain, carrying that visit's already-aggregated properties. Day-split
// twin of buildCHNuSQL; there is no day bit to check (every visit is day-uniform by construction).
func buildNuSQL() string {
	dims := database.DaystateDims()
	var allUniConds []string
	for _, d := range dims {
		allUniConds = append(allUniConds, "v.uni_"+d.Key)
	}
	allUniConds = append(allUniConds, "v.uni_hour")
	uniCols := make([]string, len(dims))
	for i, d := range dims {
		uniCols[i] = "v.uni_" + d.Key + " AS uni_" + d.Key
	}
	nuRaw := make([]string, len(dsRawCols))
	for i, c := range dsRawCols {
		nuRaw[i] = "m." + c + " AS " + c
	}

	nu := fmt.Sprintf(`nu AS (
		SELECT m.vid AS vid, m.session_id AS session_id, m.visitor_id AS visitor_id, %s,
			m.visible_duration AS visible_duration, m.scroll_depth AS scroll_depth, m.page_time AS page_time,
			m.hour AS hour, m.day AS day,
			v.event_count AS v_event_count, v.duration AS v_duration, v.has_duration_signal AS v_sig,
			%s, v.uni_hour AS uni_hour
		FROM %s m JOIN %s v ON v.vid = m.vid
		WHERE m.is_pv AND NOT (%s)
	)`, strings.Join(nuRaw, ", "), strings.Join(uniCols, ", "), tmpMarks, tmpVisit, strings.Join(allUniConds, " AND "))

	return "CREATE TEMPORARY TABLE " + tmpNu + " AS\nWITH " + nu + "\nSELECT * FROM nu"
}

// dsDimChangeMaskBits returns the OR of every raw column bit a dimension's own value expression
// reads — the bits dstate_visits' uni_<dim> flag must check the visit's vmask against. Mirrors
// todaySinglePassDim.changeMaskBits (today_single_pass_sql.go), re-derived here because that
// method is unexported and its two inputs (Col, and for "channel"/"language_group" a fixed small
// set of raw columns) are simple enough that reproducing the mapping beats exporting a method.
func dsDimChangeMaskBits(d database.DaystateDim) int {
	colBit := func(col string) int {
		for i, c := range dsRawCols {
			if c == col {
				return 1 << i
			}
		}
		panic(fmt.Sprintf("daystate: dimension %q reads unknown column %q", d.Key, col))
	}
	switch d.Special {
	case "channel":
		return colBit("referrer") | colBit("utm_medium")
	case "language_group":
		return colBit("language")
	default:
		bits := colBit(d.Col)
		if d.ParentCol != "" {
			bits |= colBit(d.ParentCol)
		}
		return bits
	}
}

// dsMarksScope is dstate_marks' own site and chunk, applied to both sides of the engagement join.
var dsMarksScope = chevents.Scope{
	Sites: "site_id = {site_id:UUID}",
	Time:  chevents.HalfOpen("{chunk_start:DateTime64(6)}", "{chunk_end:DateTime64(6)}"),
}

// SetupSQL is the ordered sequence of CREATE TEMPORARY TABLE statements a build must run, in
// order, on one connection, before any of the per-table INSERT ... SELECT statements in insert_sql.go,
// for the process's engagement read mode (chevents.Current).
func SetupSQL() []string {
	return []string{buildMarksSQL(chevents.Current()), buildVisitsSQL(), buildNuSQL()}
}

// DropTemporaryTablesSQL drops the three temporary tables, idempotently — run before AND after a
// build on a pinned connection, the same discipline TodaySinglePassClickHouseDropSQL documents.
func DropTemporaryTablesSQL() []string {
	return []string{
		"DROP TEMPORARY TABLE IF EXISTS " + tmpNu,
		"DROP TEMPORARY TABLE IF EXISTS " + tmpVisit,
		"DROP TEMPORARY TABLE IF EXISTS " + tmpMarks,
	}
}
