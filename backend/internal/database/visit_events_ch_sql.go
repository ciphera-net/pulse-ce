package database

import "github.com/ciphera/pulse-backend/internal/analytics/chevents"

import "time"

// VisitEventCHRow is one step of a visit's trail as ClickHouse returns it (PULSE-306, the visit
// events trail). ListVisitEvents turns it into a VisitEvent exactly as it does a Postgres row:
// Type from event_name, Properties through decodeProperties. ClickHouse's `properties` is the
// Postgres jsonb's own text, copied verbatim by CDC, so the same decoder reads both.
type VisitEventCHRow struct {
	Timestamp   time.Time
	EventName   string
	Path        string
	Properties  *string
	Duration    *float64
	ScrollDepth *int16
}

// VisitEventsCHSQL is ListVisitEvents' statement on ClickHouse, step for step:
//
//   - scoped: the one session's events in the visit's range, visible rows only (visitorLiveScopeCH
//     is the Postgres query's `excluded = false AND cerberus_verdict_id IS NULL`, plus the mirror's
//     tombstone filter);
//   - keyed: the session's identity, coalesce(min(visitor_id), session_id) — the Postgres
//     session_keys CTE; the visitor key is part of the filter, never just the session id, so an
//     edited visit token returns nothing rather than another visitor's trail;
//   - ordered/marked: prev_ts and the running visit number over (timestamp, id) — Postgres's
//     visitStepWindowOrder and VisitNumberExpr, with toString(id) for the UUID tie-break (its
//     canonical text orders like Postgres's byte order; the native ClickHouse UUID order does not);
//   - the page: VisitStepOrder with event_name in byte order (the Postgres side says COLLATE "C"
//     for the same reason), the row's own dwell (chRowDwellExpr = RowDwellExpr), and the visit's
//     total before LIMIT, as COUNT(*) OVER () gives it on Postgres. The page parameters are
//     page_limit/page_offset, never limit/offset: those are ClickHouse SETTING names, and a query
//     parameter named after one is rejected ("Cannot parse quoted string … got '5'" for limit 50).
//
// Phase 4 step 4: m is where the four measures come from (chevents.Source; callers pass
// chevents.Current()). Columns is the former text.
func VisitEventsCHSQL(m chevents.Mode) string {
	return `
	WITH scoped AS (
		SELECT id, session_id, visitor_id, timestamp, event_name, path, properties,
			duration, visible_duration, engaged_duration, scroll_depth
		FROM ` + chevents.Source(m, "", visitEventsScope) + `
		WHERE ` + visitorLiveScopeCH() + `
			AND session_id = {session_id:String}
			AND timestamp >= {start:DateTime64(6)} AND timestamp <= {end:DateTime64(6)}
	),
	keyed AS (
		SELECT session_id, coalesce(min(visitor_id), session_id) AS vkey
		FROM scoped GROUP BY session_id
	),
	ordered AS (
		SELECT s.*, lagInFrame(toNullable(s.timestamp)) OVER w AS prev_ts
		FROM scoped AS s INNER JOIN keyed AS k ON k.session_id = s.session_id
		WHERE k.vkey = {key:String}
		WINDOW w AS (PARTITION BY s.session_id ORDER BY s.timestamp, toString(s.id)
			ROWS BETWEEN UNBOUNDED PRECEDING AND UNBOUNDED FOLLOWING)
	),
	marked AS (
		SELECT *, sum(if(` + chVisitBoundaryPredicate() + `, 1, 0))
				OVER (PARTITION BY session_id ORDER BY timestamp, toString(id)
					ROWS BETWEEN UNBOUNDED PRECEDING AND CURRENT ROW) AS visit_no
		FROM ordered
	)
	SELECT timestamp, event_name, path, properties, ` + chRowDwellExpr() + ` AS dwell, scroll_depth,
		count() OVER () AS total
	FROM marked
	WHERE visit_no = {visit_no:Int64}
	ORDER BY timestamp ASC, (event_name != 'pageview') ASC, event_name ASC, toString(id) ASC
	LIMIT {page_limit:UInt32} OFFSET {page_offset:UInt32}
	SETTINGS do_not_merge_across_partitions_select_final = 1`
}

// visitEventsScope is VisitEventsCHSQL's own site and [start, end].
var visitEventsScope = chevents.Scope{
	Sites: "site_id = {site_id:UUID}",
	Time:  chevents.Between("{start:DateTime64(6)}", "{end:DateTime64(6)}"),
}
