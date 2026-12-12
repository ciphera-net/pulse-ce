package database

import "github.com/ciphera/pulse-backend/internal/analytics/chevents"

// ─── A closed site-local day's visits on ClickHouse: ds_visit's definition ────────────────────────
//
// VisitRollupDaySelectCH is what the per-day state builder (internal/analytics/daystate's
// InsertVisitSQL) writes into ds_visit for every closed day — the one definition of a closed day's
// visits the Visitors surface reads (visitors_state.go). It began as the visits rollup writer's
// ClickHouse day read (PULSE-333 phase 2), the twin of that writer's Postgres row source, and was
// exported for ds_visit so the two stores could not drift apart; the writer, its Postgres row
// source, its router surface (CH_READ_VISIT_ROLLUP) and visit_rollup itself were retired on
// 09/10-10-2026 (an internal note §9). The name keeps the
// rollup era's spelling because the statement text is part of daystate.DefHash: renaming the Go
// identifier is free, but the text must not change without a deliberate rebuild of every day.
//
// The statement is the day-scoped, unkeyed sibling of VisitorRawVisitsByKeysCHSQL
// (visitors_ch_seam.go): the SAME scope filter (visitorLiveScopeCH), the SAME visit numbering
// (chVisitBoundaryPredicate) and the SAME page time (chVisitorPageTimeExpr: pageview rows only, next_ts over
// the session's pageviews; changed 03-12-2026, ask 32, a deliberate DefHash move) duration/signal composition, over every
// session active in [day_start, day_end) rather than a key set. vkey only — no vmonth: a visit
// cannot span two site-local days (session_id is salted by the site-local date, migration 207's
// header proves it three independent ways), so every row's month is the day's.
//
// 🔴 vkey is keyed PER VISIT — COALESCE(MIN(visitor_id), session_id) GROUP BY session_id, visit_no —
// NOT per session. `visit_no` itself depends only on prev_ts/timestamp (chVisitBoundaryPredicate),
// never on vkey, so it is computed first in `marked` over the whole session; `keyed` then
// aggregates `marked` a SECOND time, grouped by (session_id, visit_no), to derive each visit's own
// vkey independently of its sibling segments. A session with two visits where every event of the
// first has a NULL visitor_id and the second carries a real one gets vkey=session_id for the first
// visit and vkey=<that visitor_id> for the second (TestVisitDaySelectKeysEachVisitByItself pins it).
// The raw statements key per SESSION, so for such a session — or one whose visits carry different
// visitor ids, measured at 0.14 % of production sessions on 10-10-2026 — a closed day served from
// state and the same day read raw name the visits differently (TestVisitorStateKeysAClosedDayPerVisit).

// VisitRollupDaySelectCH is one site-local day's visits, every output column named: vkey,
// session_id, visit_no, started_at, ended_at, pageviews, events, entry_path, referrer, exit_path,
// duration, has_duration_signal, then the nine dimensions. entry_path/exit_path are "" (not NULL)
// for a visit with no pageview — path is a non-nullable column; the consumer applies the
// pageviews > 0 rule itself (daystate.InsertVisitSQL does, in SQL). Named parameters:
// {site_id:UUID}, {day_start:DateTime64(6)}, {day_end:DateTime64(6)}.
//
// Phase 4 step 4: m is where the duration measures come from (chevents.Source; the caller passes
// chevents.Current(), and the DefHash fingerprint always Columns). Columns is the former text.
func VisitRollupDaySelectCH(m chevents.Mode) string {
	return `
	WITH scoped AS (
		SELECT id, session_id, visitor_id, timestamp, event_name, path, referrer,
			country, region, city, device_type, browser, os, language, screen_resolution, timezone,
			duration, visible_duration, engaged_duration
		FROM ` + chevents.Source(m, "", visitDayScope) + `
		WHERE ` + visitorLiveScopeCH() + `
			AND timestamp >= {day_start:DateTime64(6)} AND timestamp < {day_end:DateTime64(6)}
	),
	ordered AS (
		SELECT s.*,
			lagInFrame(toNullable(s.timestamp)) OVER w AS prev_ts,
			leadInFrame(toNullable(s.timestamp)) OVER wp AS next_ts
		FROM scoped AS s
		WINDOW w AS (PARTITION BY s.session_id ORDER BY s.timestamp, toString(s.id)
			ROWS BETWEEN UNBOUNDED PRECEDING AND UNBOUNDED FOLLOWING),
			` + chVisitorPageviewWindow + `
	),
	marked AS (
		SELECT *, sum(if(` + chVisitBoundaryPredicate() + `, 1, 0))
				OVER (PARTITION BY session_id ORDER BY timestamp, toString(id)
					ROWS BETWEEN UNBOUNDED PRECEDING AND CURRENT ROW) AS visit_no,
			` + chVisitorPageTimeExpr() + ` AS page_time
		FROM ordered
	),
	keyed AS (
		SELECT session_id, visit_no, coalesce(min(visitor_id), session_id) AS vkey
		FROM marked GROUP BY session_id, visit_no
	)
	SELECT k.vkey AS vkey, agg.session_id AS session_id, agg.visit_no AS visit_no, agg.started_at AS started_at,
		agg.ended_at AS ended_at, agg.pageviews AS pageviews, agg.events AS events,
		tupleElement(agg.ft, 1) AS entry_path, tupleElement(agg.ft, 2) AS referrer, tupleElement(agg.lp, 1) AS exit_path,
		agg.visit_duration AS duration, agg.has_signal AS has_duration_signal,
		tupleElement(agg.la, 1) AS country, tupleElement(agg.la, 2) AS region, tupleElement(agg.la, 3) AS city,
		tupleElement(agg.la, 4) AS device_type, tupleElement(agg.la, 5) AS browser, tupleElement(agg.la, 6) AS os,
		tupleElement(agg.la, 7) AS language, tupleElement(agg.la, 8) AS screen_resolution, tupleElement(agg.la, 9) AS timezone
	FROM (
		SELECT session_id, visit_no,
			min(timestamp) AS started_at, max(timestamp) AS ended_at,
			countIf(event_name = 'pageview') AS pageviews, countIf(event_name != 'pageview') AS events,
			argMinIf(tuple(path, referrer), tuple(timestamp, toString(id)), event_name = 'pageview') AS ft,
			argMaxIf(tuple(path), tuple(timestamp, toString(id)), event_name = 'pageview') AS lp,
			sum(page_time) AS visit_duration,
			countIf(page_time IS NOT NULL) > 0 AS has_signal,
			argMax(tuple(country, region, city, device_type, browser, os, language, screen_resolution, timezone),
				tuple(timestamp, toString(id))) AS la
		FROM marked
		GROUP BY session_id, visit_no
	) AS agg
	INNER JOIN keyed AS k ON k.session_id = agg.session_id AND k.visit_no = agg.visit_no`
}

// visitDayScope is VisitRollupDaySelectCH's own site and [day_start, day_end).
var visitDayScope = chevents.Scope{
	Sites: "site_id = {site_id:UUID}",
	Time:  chevents.HalfOpen("{day_start:DateTime64(6)}", "{day_end:DateTime64(6)}"),
}
