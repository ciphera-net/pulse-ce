package daystate

import (
	"fmt"
	"strings"

	"github.com/ciphera/pulse-backend/internal/database"
)

// ─── Per-table INSERT ... SELECT statements (§4.1 Builder step 3) ────────────────────────────
//
// Every statement here reads ONLY the already-materialized dstate_marks/dstate_visits/dstate_nu
// (build_sql.go) — no re-derivation of ev/marks, the same discipline today_single_pass_ch_sql.go
// documents for its own ch_* chain. Every statement is additive at build time: a sum, a count,
// or `uniqExactState` — NEVER a pre-divided ratio (avg_duration, bounce_rate) and never a final
// `uniqExact` count for anything a multi-day merge might need to union. Named-parameter
// contract shared by all of them: {site_id:UUID}, {generation:UInt64}, {days:Array(Date)}, and
// {built_at:DateTime64(6)} (settling tier only, the extra `built_at_part` column schema.sql adds
// to every *_settling table so its own PARTITION BY has something to key on).
//
// init() registers every statement's fixed text with DefHash via registerFingerprint — see
// tables.go's own doc comment on why that makes a definition change self-detecting.

func init() {
	for _, tier := range []Tier{Settled, Settling} {
		t := tier
		registerFingerprint(func() string { return InsertTotalSQL(t) })
		registerFingerprint(func() string { return InsertBucketSQL(t) })
		registerFingerprint(func() string { return InsertDimSQL(t) })
		registerFingerprint(func() string { return InsertPathSQL(t) })
		registerFingerprint(func() string { return InsertPageSQL(t) })
		registerFingerprint(func() string { return InsertCampaignSQL(t) })
		registerFingerprint(func() string { return InsertGoalSQL(t) })
		registerFingerprint(func() string { return InsertMetaSQL(t) })
	}
}

// settlingCols/settlingSelect: the one extra column + one extra SELECT expression every
// *_settling table carries over its settled twin (schema.sql's built_at_part, partitioned on).
func settlingCols(tier Tier) string {
	if tier == Settling {
		return ", built_at_part"
	}
	return ""
}
func settlingSelect(tier Tier) string {
	if tier == Settling {
		return ", {built_at:DateTime64(6)}"
	}
	return ""
}

// InsertTotalSQL: the headline card (§2.2 row 1) plus scroll depth (row 8) — see schema.sql's
// own doc comment on why they share ds_total. The scroll population is its OWN session-
// partitioned visit marking over dstate_marks (never dstate_visits' vid — PULSE-236's own scroll
// card reads its OWN population, reproduced here identically), day-split the same way every
// other window in this package is.
func InsertTotalSQL(tier Tier) string {
	days := "{days:Array(Date)}"
	h := fmt.Sprintf(`h AS (
		SELECT day,
			coalesce(sum(event_count), 0) AS pageviews,
			count(*) AS visits,
			sum(CASE WHEN event_count = 1 THEN 1 ELSE 0 END) AS bounce_visits,
			sum(duration) FILTER (WHERE has_duration_signal) AS duration_sum,
			count(*) FILTER (WHERE has_duration_signal) AS duration_measured_visits,
			sum(avg_scroll_depth) FILTER (WHERE avg_scroll_depth IS NOT NULL) AS scroll_depth_sum,
			count(avg_scroll_depth) AS scroll_depth_measured_visits,
			sum(avg_visible_duration) FILTER (WHERE avg_visible_duration IS NOT NULL) AS visible_duration_sum,
			count(avg_visible_duration) AS visible_duration_measured_visits,
			uniqExactState(vkey) AS visitors
		FROM %s WHERE day IN %s
		GROUP BY day
	)`, tmpVisit, days)

	scPre := fmt.Sprintf(`sc_pre AS (
		SELECT session_id, day, timestamp, id, scroll_depth,
			lagInFrame(toNullable(timestamp)) OVER (PARTITION BY session_id, day ORDER BY timestamp, toString(id)
				ROWS BETWEEN UNBOUNDED PRECEDING AND UNBOUNDED FOLLOWING) AS prev_ts
		FROM %s WHERE scroll_depth IS NOT NULL AND day IN %s
	)`, tmpMarks, days)

	scMarked := fmt.Sprintf(`sc_marked AS (
		SELECT day, scroll_depth,
			tuple(session_id, day, sum(CASE WHEN %s THEN 1 ELSE 0 END)
				OVER (PARTITION BY session_id, day ORDER BY timestamp, toString(id)
					ROWS BETWEEN UNBOUNDED PRECEDING AND CURRENT ROW)) AS svid
		FROM sc_pre
	)`, dsVisitBoundaryPredicate())

	sc := `sc AS (
		SELECT day,
			sum(CASE WHEN max_depth >= 25 THEN 1 ELSE 0 END) AS scroll_25,
			sum(CASE WHEN max_depth >= 50 THEN 1 ELSE 0 END) AS scroll_50,
			sum(CASE WHEN max_depth >= 75 THEN 1 ELSE 0 END) AS scroll_75,
			sum(CASE WHEN max_depth >= 100 THEN 1 ELSE 0 END) AS scroll_100,
			count(*) AS scroll_sessions
		FROM (SELECT day, svid, max(scroll_depth) AS max_depth FROM sc_marked GROUP BY day, svid) sm
		GROUP BY day
	)`

	return fmt.Sprintf(`INSERT INTO %s (site_id, day, generation, pageviews, visits, bounce_visits,
			duration_sum, duration_measured_visits, scroll_depth_sum, scroll_depth_measured_visits,
			visible_duration_sum, visible_duration_measured_visits,
			scroll_25, scroll_50, scroll_75, scroll_100, scroll_sessions, visitors%s)
		WITH %s,
			%s,
			%s,
			%s
		SELECT {site_id:UUID}, h.day, {generation:UInt64}, h.pageviews, h.visits, h.bounce_visits,
			h.duration_sum, h.duration_measured_visits, h.scroll_depth_sum, h.scroll_depth_measured_visits,
			h.visible_duration_sum, h.visible_duration_measured_visits,
			coalesce(sc.scroll_25, 0), coalesce(sc.scroll_50, 0), coalesce(sc.scroll_75, 0),
			coalesce(sc.scroll_100, 0), coalesce(sc.scroll_sessions, 0), h.visitors%s
		FROM h LEFT JOIN sc ON sc.day = h.day`,
		TableName("ds_total", tier), settlingCols(tier), h, scPre, scMarked, sc, settlingSelect(tier))
}

// InsertBucketSQL: hour-series rows (§2.2 row 2). Every row is a FINISHED value — `visits` NULL
// iff `visitors = 0`, the exact rule h_out/s_out already apply — because a bucket lies inside
// exactly one day and nothing downstream ever merges two buckets together.
func InsertBucketSQL(tier Tier) string {
	days := "{days:Array(Date)}"
	shA := fmt.Sprintf(`hour_sh AS (
		SELECT day, first_hour AS bucket, sno, event_count, duration, has_duration_signal, avg_scroll_depth, avg_visible_duration
		FROM %s WHERE uni_hour AND day IN %s
		UNION ALL
		SELECT m.day, m.hour, any(m.session_id), count(*), sum(m.page_time), max(m.page_time IS NOT NULL), avg(m.scroll_depth), avg(m.visible_duration)
		FROM %s m WHERE NOT m.uni_hour AND m.day IN %s
		GROUP BY m.day, m.hour, m.vid
	)`, tmpVisit, days, tmpNu, days)

	hourOut := `hour_out AS (
		SELECT day, bucket,
			coalesce(sum(event_count), 0) AS pageviews,
			count(*) AS n_visits,
			uniqExact(sno) AS visitors,
			sum(CASE WHEN event_count = 1 THEN 1 ELSE 0 END) AS n_bounce_visits,
			sum(duration) FILTER (WHERE has_duration_signal) / nullIf(toFloat64(count(*) FILTER (WHERE has_duration_signal)), 0) AS avg_duration,
			toFloat64(sum(CASE WHEN event_count = 1 THEN 1 ELSE 0 END)) / nullIf(toFloat64(count(*)), 0) * 100 AS bounce_rate,
			sum(avg_scroll_depth) FILTER (WHERE avg_scroll_depth IS NOT NULL) / nullIf(toFloat64(count(avg_scroll_depth)), 0) AS avg_scroll_depth,
			sum(avg_visible_duration) FILTER (WHERE avg_visible_duration IS NOT NULL) / nullIf(toFloat64(count(avg_visible_duration)), 0) AS avg_visible_duration
		FROM hour_sh GROUP BY day, bucket
	)`

	return fmt.Sprintf(`INSERT INTO %s (site_id, day, generation, hour, pageviews, visitors, visits,
			bounce_rate, avg_duration, avg_scroll_depth, avg_visible_duration%s)
		WITH %s,
			%s
		SELECT {site_id:UUID}, day, {generation:UInt64}, bucket, pageviews, visitors,
			CASE WHEN visitors > 0 THEN toInt64(n_visits) ELSE NULL END,
			bounce_rate, avg_duration, avg_scroll_depth, avg_visible_duration%s
		FROM hour_out`,
		TableName("ds_bucket", tier), settlingCols(tier), shA, hourOut, settlingSelect(tier))
}

// InsertDimSQL: the 12 standard dimensions (§2.2 row 3) — day-split twin of buildCHDimOutSQL,
// grouped additionally by `day` and storing uniqExactState + a duration SUM/COUNT pair instead
// of a final uniqExact/avg_duration.
func InsertDimSQL(tier Tier) string {
	days := "{days:Array(Date)}"
	dims := database.DaystateDims()
	var vBlocks, nuBlocks []string
	for _, d := range dims {
		vBlocks = append(vBlocks, fmt.Sprintf(
			`SELECT day, '%s' AS dim, %s AS value, %s AS parent, event_count, has_duration_signal, duration, vkey
				FROM %s WHERE uni_%s AND day IN %s`,
			d.Key, dsDimValueExpr(d), dsDimParentExpr(d), tmpVisit, d.Key, days))
		nuBlocks = append(nuBlocks, fmt.Sprintf(
			`SELECT day, '%s' AS dim, %s AS value, %s AS parent, vid, visitor_id, session_id, v_event_count, v_duration, v_sig
				FROM %s WHERE NOT uni_%s AND day IN %s`,
			d.Key, dsDimValueExpr(d), dsDimParentExpr(d), tmpNu, d.Key, days))
	}
	vSlice := "v_slice AS (\n\t\t" + strings.Join(vBlocks, "\n\t\tUNION ALL\n\t\t") + "\n\t)"
	nuPre := "nu_pre AS (\n\t\t" + strings.Join(nuBlocks, "\n\t\tUNION ALL\n\t\t") + "\n\t)"
	nuSlice := `nu_slice AS (
		SELECT day, dim, value, parent, vid, min(visitor_id) AS mv, count(*) AS cnt, any(session_id) AS sid,
			any(v_event_count) AS ec, any(v_duration) AS dur, any(v_sig) AS sig
		FROM nu_pre GROUP BY day, dim, value, parent, vid
	)`
	dimOut := `dim_out AS (
		SELECT day, dim, value, parent,
			coalesce(sum(pageviews), 0) AS pageviews, uniqExactState(vk) AS visitors,
			sum(bounce_visits) AS bounce_visits, sum(visits) AS visits,
			sum(duration_sum) AS duration_sum, sum(duration_measured_visits) AS duration_measured_visits
		FROM (
			SELECT day, dim, value, parent, vkey AS vk,
				event_count AS pageviews, (CASE WHEN event_count = 1 THEN 1 ELSE 0 END) AS bounce_visits,
				1 AS visits, (CASE WHEN has_duration_signal THEN duration ELSE 0 END) AS duration_sum,
				(CASE WHEN has_duration_signal THEN 1 ELSE 0 END) AS duration_measured_visits
			FROM v_slice
			UNION ALL
			SELECT day, dim, value, parent, coalesce(mv, sid) AS vk,
				cnt AS pageviews, (CASE WHEN ec = 1 THEN 1 ELSE 0 END) AS bounce_visits,
				1 AS visits, (CASE WHEN sig THEN dur ELSE 0 END) AS duration_sum,
				(CASE WHEN sig THEN 1 ELSE 0 END) AS duration_measured_visits
			FROM nu_slice
		) u
		GROUP BY day, dim, value, parent
	)`

	return fmt.Sprintf(`INSERT INTO %s (site_id, day, generation, dim, value, parent, pageviews, visits,
			bounce_visits, duration_sum, duration_measured_visits, visitors%s)
		WITH %s,
			%s,
			%s,
			%s
		SELECT {site_id:UUID}, day, {generation:UInt64}, dim, value, parent, pageviews, visits,
			bounce_visits, duration_sum, duration_measured_visits, visitors%s
		FROM dim_out`,
		TableName("ds_dim", tier), settlingCols(tier), vSlice, nuPre, nuSlice, dimOut, settlingSelect(tier))
}

// InsertPathSQL: pages, entry pages and exit pages (§2.2 rows 4-5) share ds_path's (day, kind,
// path) grain. `visitors` is stored for EVERY path unconditionally — see schema.sql's own doc
// comment on why "candidates only" (the design table's phrasing) is a read-time optimisation,
// never a build-time omission.
func InsertPathSQL(tier Tier) string {
	days := "{days:Array(Date)}"
	pageX := fmt.Sprintf(`page_x AS (
		SELECT m.day AS day, m.path AS path, m.vid AS vid, min(m.visitor_id) AS mv, count(*) AS cnt
		FROM %s m WHERE m.is_pv AND m.day IN %s
		GROUP BY m.day, m.path, m.vid
	)`, tmpMarks, days)
	pagePv := fmt.Sprintf(`page_pv AS (
		SELECT x.day AS day, x.path AS path, coalesce(x.mv, v.session_id) AS vk, x.cnt AS pageviews,
			(CASE WHEN v.event_count = 1 THEN 1 ELSE 0 END) AS bounce_visits, 1 AS visits,
			(CASE WHEN v.has_duration_signal THEN v.duration ELSE 0 END) AS duration_sum,
			(CASE WHEN v.has_duration_signal THEN 1 ELSE 0 END) AS duration_measured_visits
		FROM page_x x JOIN %s v ON v.vid = x.vid
	)`, tmpVisit)
	pageOut := `page_out AS (
		SELECT day, path AS value, sum(pageviews) AS pageviews, uniqExactState(vk) AS visitors,
			sum(bounce_visits) AS bounce_visits, sum(visits) AS visits,
			sum(duration_sum) AS duration_sum, sum(duration_measured_visits) AS duration_measured_visits
		FROM page_pv GROUP BY day, path
	)`
	entryExit := func(name, col string) string {
		return fmt.Sprintf(`%s_out AS (
			SELECT day, %s AS value, count(*) AS visits, uniqExactState(vkey) AS visitors
			FROM %s WHERE day IN %s GROUP BY day, %s
		)`, name, col, tmpVisit, days, col)
	}

	final := fmt.Sprintf(`SELECT {site_id:UUID}, day, {generation:UInt64}, 'page', value, pageviews, visits,
			bounce_visits, duration_sum, duration_measured_visits, visitors%[1]s
		FROM page_out
		UNION ALL
		SELECT {site_id:UUID}, day, {generation:UInt64}, 'entry', value, 0, visits, 0, 0, 0, visitors%[1]s
		FROM entry_out
		UNION ALL
		SELECT {site_id:UUID}, day, {generation:UInt64}, 'exit', value, 0, visits, 0, 0, 0, visitors%[1]s
		FROM exit_out`, settlingSelect(tier))

	return fmt.Sprintf(`INSERT INTO %s (site_id, day, generation, kind, path, pageviews, visits,
			bounce_visits, duration_sum, duration_measured_visits, visitors%s)
		WITH %s,
			%s,
			%s,
			%s,
			%s
		%s`,
		TableName("ds_path", tier), settlingCols(tier),
		pageX, pagePv, pageOut, entryExit("entry", "entry_path"), entryExit("exit", "exit_path"), final)
}

// InsertPageSQL: the Pages table's per-pageview columns (PULSE-236 B1, plan §9.1), the half of a
// Pages-table row ds_path cannot carry — schema.sql's ds_page comment. Per (day, path):
//
//   - time on page: Σ and count of the non-NULL `page_time` of every pageview of the path — the
//     per-PAGEVIEW number (GetPagesTable's AVG(PageTimeExpr) per path), never the visit-level
//     `duration` ds_path's page rows hold for the dashboard card;
//   - scroll depth: Σ and count of the non-NULL `scroll_depth` of those pageviews (AVG(scroll_depth)
//     FILTER (WHERE scroll_depth IS NOT NULL));
//   - entry bounce: visits whose FIRST pageview was the path and that had exactly one pageview
//     (`event_count` counts a visit's pageviews: dstate_visits is built from `is_pv` rows only).
//
// Sums and counts only, never a ratio, so N days merge by addition (this file's own rule). A path
// that nobody entered on gets entry_bounce_visits = 0; every entry path is a pageview path of the
// same day, so the LEFT JOIN from the pageview side loses no entry row.
func InsertPageSQL(tier Tier) string {
	days := "{days:Array(Date)}"
	return fmt.Sprintf(`INSERT INTO %[1]s (site_id, day, generation, path, page_time_sum, page_time_measured,
			scroll_sum, scroll_measured, entry_bounce_visits%[2]s)
		WITH pv AS (
			SELECT day, path,
				sum(toFloat64(coalesce(page_time, 0))) AS page_time_sum, count(page_time) AS page_time_measured,
				sum(toFloat64(coalesce(scroll_depth, 0))) AS scroll_sum, count(scroll_depth) AS scroll_measured
			FROM %[3]s WHERE is_pv AND day IN %[5]s
			GROUP BY day, path
		),
		eb AS (
			SELECT day, entry_path AS path, count(*) AS entry_bounces
			FROM %[4]s WHERE day IN %[5]s AND event_count = 1
			GROUP BY day, entry_path
		)
		SELECT {site_id:UUID}, pv.day, {generation:UInt64}, pv.path, pv.page_time_sum, pv.page_time_measured,
			pv.scroll_sum, pv.scroll_measured, coalesce(eb.entry_bounces, 0)%[6]s
		FROM pv LEFT JOIN eb ON eb.day = pv.day AND eb.path = pv.path`,
		TableName("ds_page", tier), settlingCols(tier), tmpMarks, tmpVisit, days, settlingSelect(tier))
}

// InsertCampaignSQL: the UTM 5-tuple (§2.2 row 6). The ASOF attribution of a non-pageview event
// to its enclosing visit is the SAME shape today_single_pass_ch_sql.go's c_slice/c_out use —
// `t0`/`t1` on dstate_visits exist for exactly this.
func InsertCampaignSQL(tier Tier) string {
	days := "{days:Array(Date)}"
	cSlice := fmt.Sprintf(`c_slice AS (
		SELECT day, utm_source, utm_medium, utm_campaign, utm_term, utm_content, session_id, vid,
			coalesce(min(visitor_id), session_id) AS vkey, count(*) AS slice_pageviews
		FROM (
			SELECT m.day AS day, m.utm_source, coalesce(m.utm_medium, '') AS utm_medium, coalesce(m.utm_campaign, '') AS utm_campaign,
				coalesce(m.utm_term, '') AS utm_term, coalesce(m.utm_content, '') AS utm_content, m.session_id, m.vid, m.visitor_id
			FROM %[1]s m WHERE m.is_pv AND m.utm_source IS NOT NULL AND m.utm_source != '' AND m.day IN %[2]s
			UNION ALL
			SELECT m.day AS day, m.utm_source, coalesce(m.utm_medium, ''), coalesce(m.utm_campaign, ''),
				coalesce(m.utm_term, ''), coalesce(m.utm_content, ''), m.session_id,
				if(v.vid IS NOT NULL AND m.timestamp <= v.t1, v.vid, (m.session_id, m.day, toUInt64(18446744073709551615))) AS vid, m.visitor_id
			FROM %[1]s m
			LEFT ASOF JOIN %[3]s v ON v.session_id = m.session_id AND v.day = m.day AND m.timestamp >= v.t0
			WHERE NOT m.is_pv AND m.utm_source IS NOT NULL AND m.utm_source != '' AND m.day IN %[2]s
		) e
		GROUP BY day, utm_source, utm_medium, utm_campaign, utm_term, utm_content, session_id, vid
	)`, tmpMarks, days, tmpVisit)

	cOut := fmt.Sprintf(`c_out AS (
		SELECT day, utm_source, utm_medium, utm_campaign, utm_term, utm_content,
			uniqExactState(vk) AS visitors, coalesce(sum(pageviews), 0) AS pageviews,
			sum(bounce_visits) AS bounce_visits, sum(visits) AS visits,
			sum(duration_sum) AS duration_sum, sum(duration_measured_visits) AS duration_measured_visits
		FROM (
			SELECT sl.day AS day, sl.utm_source, sl.utm_medium, sl.utm_campaign, sl.utm_term, sl.utm_content, sl.vkey AS vk,
				sl.slice_pageviews AS pageviews,
				(CASE WHEN v.event_count = 1 THEN 1 ELSE 0 END) AS bounce_visits,
				(CASE WHEN v.event_count > 0 THEN 1 ELSE 0 END) AS visits,
				(CASE WHEN v.has_duration_signal THEN v.duration ELSE 0 END) AS duration_sum,
				(CASE WHEN v.has_duration_signal THEN 1 ELSE 0 END) AS duration_measured_visits
			FROM c_slice sl LEFT JOIN %s v ON v.vid = sl.vid
		) cc
		GROUP BY day, utm_source, utm_medium, utm_campaign, utm_term, utm_content
	)`, tmpVisit)

	return fmt.Sprintf(`INSERT INTO %s (site_id, day, generation, utm_source, utm_medium, utm_campaign,
			utm_term, utm_content, pageviews, visits, bounce_visits, duration_sum, duration_measured_visits, visitors%s)
		WITH %s,
			%s
		SELECT {site_id:UUID}, day, {generation:UInt64}, utm_source, utm_medium, utm_campaign, utm_term, utm_content,
			pageviews, visits, bounce_visits, duration_sum, duration_measured_visits, visitors%s
		FROM c_out`,
		TableName("ds_campaign", tier), settlingCols(tier), cSlice, cOut, settlingSelect(tier))
}

// InsertGoalSQL: session-grain custom-event counts (§2.2 row 7).
func InsertGoalSQL(tier Tier) string {
	days := "{days:Array(Date)}"
	ps := fmt.Sprintf(`ps AS (
		SELECT day, event_name, session_id, coalesce(min(visitor_id), session_id) AS vkey, count(*) AS cnt
		FROM %s WHERE NOT is_pv AND day IN %s
		GROUP BY day, event_name, session_id
	)`, tmpMarks, days)
	g := `g AS (
		SELECT day, event_name, sum(cnt) AS count, uniqExactState(vkey) AS visitors
		FROM ps GROUP BY day, event_name
	)`
	return fmt.Sprintf(`INSERT INTO %s (site_id, day, generation, event_name, count, visitors%s)
		WITH %s,
			%s
		SELECT {site_id:UUID}, day, {generation:UInt64}, event_name, count, visitors%s
		FROM g`, TableName("ds_goal", tier), settlingCols(tier), ps, g, settlingSelect(tier))
}

// InsertMetaSQL: the atomic pointer, written LAST (build.go enforces the ordering) — readers
// switch to the new generation the instant this row's write is visible. crossing_prev/
// crossing_next are computed from a bare scan of pulse.events, NOT from dstate_marks (which is
// scoped to the chunk's own days and cannot see the day BEFORE/AFTER a chunk boundary) — see
// CrossingCountsSQL.
func InsertMetaSQL(tier Tier) string {
	// {day_str:String} -> toDate(...), never a {day:Date} parameter bound from a Go time.Time:
	// a scalar Date-typed query parameter rejects the epoch-seconds text Named() sends for any
	// time.Time (measured against 25.8.33.6 — "Value … cannot be parsed as Date … only 8 of 10
	// bytes was parsed"), the same underlying issue buildMarksSQL's own {days:Array(Date)} would
	// have hit were its elements time.Time instead of ISO date strings. DateStrings/BuildChunk's
	// own doc comment is the one place this is explained at length; every OTHER call site that
	// needs a single Date parameter follows the same convention.
	return fmt.Sprintf(`INSERT INTO %s (site_id, day, generation, built_lsn, built_commit_time, tz,
			def_hash, crossing_prev, crossing_next, row_count, built_at)
		SELECT {site_id:UUID}, toDate({day_str:String}), {generation:UInt64}, {built_lsn:UInt64}, {built_commit_time:DateTime64(6)},
			{tz:String}, {def_hash:String}, {crossing_prev:UInt32}, {crossing_next:UInt32}, {row_count:UInt64}, {built_at:DateTime64(6)}`,
		TableName("ds_meta", tier))
}

// CrossingCountsSQL returns the one query that computes crossing_prev AND crossing_next for a
// single day in one pass: the count of distinct session_ids in the day's own dashboard
// population (§2.3's definition — `_deleted = 0`, not excluded, no verdict, deliberately NOT the
// day-split `vid` population) that also appear on the PREVIOUS site-local day, and the same
// against the NEXT day. Reads pulse.events directly (never the chunk-scoped temp tables) because
// a chunk's own scan range may not include the neighbouring day at all. Named parameters:
// {site_id:UUID}, {day_start:DateTime64(6)}, {day_end:DateTime64(6)}, {prev_start:DateTime64(6)},
// {next_end:DateTime64(6)} (prev day's [prev_start, day_start) and next day's [day_end, next_end)).
func CrossingCountsSQL() string {
	return `WITH
		cur AS (
			SELECT DISTINCT session_id FROM pulse.events FINAL
			WHERE site_id = {site_id:UUID} AND _deleted = 0 AND NOT coalesce(excluded, false)` + database.MarkedRowsExcludedCH("") + database.HeldSessionsExcludedCH("", database.HoldsScopeSite) + `
				AND timestamp >= {day_start:DateTime64(6)} AND timestamp < {day_end:DateTime64(6)}
		),
		prev AS (
			SELECT DISTINCT session_id FROM pulse.events FINAL
			WHERE site_id = {site_id:UUID} AND _deleted = 0 AND NOT coalesce(excluded, false)` + database.MarkedRowsExcludedCH("") + database.HeldSessionsExcludedCH("", database.HoldsScopeSite) + `
				AND timestamp >= {prev_start:DateTime64(6)} AND timestamp < {day_start:DateTime64(6)}
		),
		next AS (
			SELECT DISTINCT session_id FROM pulse.events FINAL
			WHERE site_id = {site_id:UUID} AND _deleted = 0 AND NOT coalesce(excluded, false)` + database.MarkedRowsExcludedCH("") + database.HeldSessionsExcludedCH("", database.HoldsScopeSite) + `
				AND timestamp >= {day_end:DateTime64(6)} AND timestamp < {next_end:DateTime64(6)}
		)
	SELECT
		(SELECT count(*) FROM cur WHERE session_id IN (SELECT session_id FROM prev)) AS crossing_prev,
		(SELECT count(*) FROM cur WHERE session_id IN (SELECT session_id FROM next)) AS crossing_next`
}
