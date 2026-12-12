package database

import (
	"strings"

	"github.com/ciphera/pulse-backend/internal/analytics/chevents"
)

// ─── The Visitors page in beta: the scoped list, each row's day, the strip (20-11-2026) ─────────────────────────────
//
// Design and rulings: an internal note ("The build", R98 to R116).
//
// The page asks three things the roster's per-day state cannot answer:
//
//   - the dashboard's filter, a quick tab (only=converted|went_on|one_page) or a sort by the site's own events: a
//     SCOPED list. The stored per-day identity sets cannot be narrowed, so a scoped request is answered by ONE raw
//     statement over the range (VisitorScopedAggCHSQL), bounded by the dashboard's scan budget (chdash's guard, a 422
//     past it). An unscoped request keeps the per-day-state roster unchanged (visitors_state.go).
//   - each row's day for the page's marks: its visits in order, each its steps in the trail's own shape, keyed by the
//     page's keys (VisitorDaysByKeysCHSQL), with the identity's count of the site's own events over ALL its steps.
//   - the strip: visitors, pages, time and Converted (the visitors who fired a NAMED event) for the range and the
//     period before (VisitorScopedSummaryCHSQL for a scoped request; chdash's state summary for an unscoped one).
//
// Every statement reads the population every visitors read reads (visitorLiveScopeCH), keys a session as
// coalesce(min(visitor_id), session_id) and a month as the site-local month of the session's first event in range, and
// numbers visits with chVisitBoundaryPredicate over (timestamp, id): the roster's own definitions, so a scoped row and
// an unscoped row of the same visitor carry the same figures.

// VisitorOnly is a quick tab's value (the `only` query parameter).
type VisitorOnly string

const (
	// VisitorOnlyConverted keeps the identities that fired one of the site's named events.
	VisitorOnlyConverted VisitorOnly = "converted"
	// VisitorOnlyWentOn keeps the identities with more than one page in range (Journeys' "went past their first page").
	VisitorOnlyWentOn VisitorOnly = "went_on"
	// VisitorOnlyOnePage keeps the identities with one page or none.
	VisitorOnlyOnePage VisitorOnly = "one_page"
)

// VisitorOnlyValues is the closed allowlist of `only=` values, in the page's tab order.
var VisitorOnlyValues = []string{string(VisitorOnlyConverted), string(VisitorOnlyWentOn), string(VisitorOnlyOnePage)}

// visitorOnlyHaving is a tab's predicate over the scoped aggregate's columns. "" keeps every identity.
func visitorOnlyHaving(only VisitorOnly) string {
	switch only {
	case VisitorOnlyConverted:
		return "named_events > 0"
	case VisitorOnlyWentOn:
		return "pageviews > 1"
	case VisitorOnlyOnePage:
		return "pageviews <= 1"
	default:
		return ""
	}
}

// VisitorScopedSortColumns is the scoped list's sort allowlist: the roster's keys plus own_events (the page's Events
// column). Values are the only text interpolated into ORDER BY.
var VisitorScopedSortColumns = map[string]string{
	"last_seen":  "last_seen",
	"first_seen": "first_seen",
	"pageviews":  "pageviews",
	"visits":     "visits",
	"events":     "events",
	"own_events": "own_events",
}

// visitorScopedCTEs is the scoped statements' shared head. scopeWhere is appended to the scoped rows' WHERE: the
// dimension filter's session scope (`AND session_id IN (...)`, VisitorFilterSessionScopeCH) and the event conditions'
// fragments (EventConditionsCH), or "" for none. Named parameters: {site_id:UUID}, {tz:String},
// {start:DateTime64(6)}, {end:DateTime64(6)}, {named:Array(String)}, and the scope's own. m is where the four measures
// come from (chevents.Source), so a page's time is the trail's own.
//
// agg is one row per identity (vkey, vmonth): first and last event, pages, every event, the site's own events, the
// named events, visits, and the seconds of its visits (the sum of chVisitorPageTimeExpr, NULL when no page has a time).
func visitorScopedCTEs(m chevents.Mode, scopeWhere string) string {
	return visitorAggCTEs(m, chevents.Between("{start:DateTime64(6)}", "{end:DateTime64(6)}"), scopeWhere)
}

// visitorAggCTEs is visitorScopedCTEs over any time predicate: timeOver(col) is the instants read, over the named
// column (chevents.Source's own scope takes it too): one inclusive range for a scoped statement, or the plan's raw
// ranges (visitorRawRangesOver) for the raw part of the unscoped strip.
func visitorAggCTEs(m chevents.Mode, timeOver func(col string) string, scopeWhere string) string {
	scope := chevents.Scope{Sites: "site_id = {site_id:UUID}", Time: timeOver}
	return `
	WITH scoped AS (
		SELECT id, session_id, visitor_id, timestamp, event_name,
			duration, visible_duration, engaged_duration
		FROM ` + chevents.Source(m, "", scope) + `
		WHERE ` + visitorLiveScopeCH() + `
			AND ` + timeOver("timestamp") + scopeWhere + `
	),
	keyed AS (
		SELECT session_id, coalesce(min(visitor_id), session_id) AS vkey,
			formatDateTime(min(timestamp), '%Y-%m', {tz:String}) AS vmonth
		FROM scoped GROUP BY session_id
	),
	ordered AS (
		SELECT s.*, k.vkey AS vkey, k.vmonth AS vmonth,
			lagInFrame(toNullable(s.timestamp)) OVER w AS prev_ts,
			leadInFrame(toNullable(s.timestamp)) OVER wp AS next_ts
		FROM scoped AS s INNER JOIN keyed AS k ON k.session_id = s.session_id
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
	agg AS (
		SELECT vkey, vmonth, min(timestamp) AS first_seen, max(timestamp) AS last_seen,
			toInt64(countIf(event_name = 'pageview')) AS pageviews,
			toInt64(countIf(event_name != 'pageview')) AS events,
			toInt64(countIf(` + OwnEventCH() + `)) AS own_events,
			toInt64(countIf(event_name IN {named:Array(String)})) AS named_events,
			toInt64(uniqExact(session_id, visit_no)) AS visits,
			sum(page_time) AS seconds
		FROM marked
		GROUP BY vkey, vmonth
	)`
}

// visitorScopedPicked is agg narrowed by the quick tab.
func visitorScopedPicked(only VisitorOnly) string {
	if h := visitorOnlyHaving(only); h != "" {
		return "(SELECT * FROM agg WHERE " + h + ")"
	}
	return "agg"
}

// VisitorScopedPageCHSQL is one page of the scoped list: ORDER BY the allowlisted column, then vkey, then vmonth (the
// roster's own tie-breaks), LIMIT {limit_n:UInt64} OFFSET {offset_n:UInt64}. sortCol and order come from
// VisitorScopedSortColumns and the handler's asc/desc allowlist, never from request text.
func VisitorScopedPageCHSQL(m chevents.Mode, scopeWhere string, only VisitorOnly, sortCol, order string) string {
	return visitorScopedCTEs(m, scopeWhere) + `
	SELECT vkey, vmonth, first_seen, last_seen, visits, pageviews, events, own_events
	FROM ` + visitorScopedPicked(only) + `
	ORDER BY ` + sortCol + ` ` + order + `, vkey ASC, vmonth ASC
	LIMIT {limit_n:UInt64} OFFSET {offset_n:UInt64}
	SETTINGS do_not_merge_across_partitions_select_final = 1`
}

// VisitorScopedTotalCHSQL is the scoped list's total: its identities, counted once.
func VisitorScopedTotalCHSQL(m chevents.Mode, scopeWhere string, only VisitorOnly) string {
	return visitorScopedCTEs(m, scopeWhere) + `
	SELECT toUInt64(count()) FROM ` + visitorScopedPicked(only) + `
	SETTINGS do_not_merge_across_partitions_select_final = 1`
}

// VisitorScopedSummaryCHSQL is the strip over a scoped range: identities, pages, visits, the seconds of every visit
// (NULL when none was measured) and the identities that fired a named event. The quick tab never narrows the strip.
func VisitorScopedSummaryCHSQL(m chevents.Mode, scopeWhere string) string {
	return visitorScopedCTEs(m, scopeWhere) + `
	SELECT toUInt64(count()) AS visitors, toUInt64(sum(pageviews)) AS pageviews, toUInt64(sum(visits)) AS visits,
		sumOrNull(seconds) AS seconds, toUInt64(countIf(named_events > 0)) AS converted
	FROM agg
	SETTINGS do_not_merge_across_partitions_select_final = 1`
}

// VisitorStateSummaryCHSQL is the strip over an UNSCOPED plan with n raw ranges, beside the exact visitor total
// (VisitorStateArms.Total): pages, visits and the seconds of every visit from the served days' ds_visit rows plus the
// raw part's own aggregate, and Converted: the visitor keys that fired a named event, as one exact merged set of the
// served days' ds_goal sets for the named names (one set per day and event name, keyed coalesce(min(visitor_id),
// session_id) as the roster keys a session) and the raw part's own keys. The ds_goal read is pinned to the same
// (day, generation) pairs as ds_visit (statePinnedUnion). Named parameters: the plan's ({site_id}, {days},
// {generations}, {from<i>}/{to<i>}), {tz}, {named:Array(String)}.
func VisitorStateSummaryCHSQL(m chevents.Mode, n int, closedVisits, closedGoals string) string {
	return visitorAggCTEs(m, func(col string) string { return visitorRawRangesOver(col, n) }, "") + `,
	closed AS (SELECT pageviews, duration FROM ` + closedVisits + `)
	SELECT
		toUInt64((SELECT sum(pageviews) FROM closed) + (SELECT sum(pageviews) FROM agg)) AS pageviews,
		toUInt64((SELECT count() FROM closed) + (SELECT sum(visits) FROM agg)) AS visits,
		(SELECT sumOrNull(duration) FROM closed) AS closed_seconds,
		(SELECT sumOrNull(seconds) FROM agg) AS raw_seconds,
		(SELECT toUInt64(uniqExactMerge(st)) FROM (
			SELECT visitors AS st FROM ` + closedGoals + `
			UNION ALL
			SELECT uniqExactState(vkey) AS st FROM agg WHERE named_events > 0
		)) AS converted
	SETTINGS do_not_merge_across_partitions_select_final = 1`
}

// VisitorFilterSessionScopeCH is the dimension filter's session scope as a fragment for visitorScopedCTEs' scopeWhere:
// the sessions with at least one visible row in range that fits sessionScope (chfilter.CompileMatch's bare
// predicate, its "?" placeholders already rebound to named parameters). "" when the predicate is empty or "1".
func VisitorFilterSessionScopeCH(sessionScope string) string {
	s := strings.TrimSpace(sessionScope)
	if s == "" || s == "1" {
		return ""
	}
	return `
			AND session_id IN (
				SELECT session_id FROM pulse.events FINAL
				WHERE ` + visitorLiveScopeCH() + `
					AND timestamp >= {start:DateTime64(6)} AND timestamp <= {end:DateTime64(6)}
					AND (` + s + `)
				GROUP BY session_id
			)`
}

// VisitorDayRow is one step of one identity's day, as VisitorDaysByKeysCHSQL returns it.
type VisitorDayRow struct {
	Key, SessionID string
	VisitNo        int
	// Step is the step in the trail's own row shape (timestamp, name, path, properties, dwell, scroll depth).
	Step VisitEventCHRow
	// OwnEvents is the identity's count of the site's own events over ALL its steps in range (before the cap).
	OwnEvents int
}

// VisitorDaysByKeysCHSQL is each listed identity's day for the page's marks: every step of the sessions whose key is
// in {keys:Array(String)} (`session_id IN keys OR visitor_id IN keys`, as every keyed visitors statement matches),
// numbered into visits, in the trail's own order, at most {per_key:UInt32} steps an identity (LIMIT BY, after the
// order), with the identity's own-event count over every step (a window over the rows before the cap). Columns:
// vkey, session_id, visit_no, timestamp, event_name, path, properties, dwell (chRowDwellExpr, the trail's), scroll
// depth, own_n. Named parameters: {site_id:UUID}, {start}/{end}, {keys}, {per_key}.
func VisitorDaysByKeysCHSQL(m chevents.Mode) string {
	return `
	WITH scoped AS (
		SELECT id, session_id, visitor_id, timestamp, event_name, path, properties,
			duration, visible_duration, engaged_duration, scroll_depth
		FROM ` + chevents.Source(m, "", visitEventsScope) + `
		WHERE ` + visitorLiveScopeCH() + `
			AND timestamp >= {start:DateTime64(6)} AND timestamp <= {end:DateTime64(6)}
			AND (session_id IN {keys:Array(String)} OR visitor_id IN {keys:Array(String)})
	),
	keyed AS (
		SELECT session_id, coalesce(min(visitor_id), session_id) AS vkey
		FROM scoped GROUP BY session_id
	),
	ordered AS (
		SELECT s.*, k.vkey AS vkey, lagInFrame(toNullable(s.timestamp)) OVER w AS prev_ts
		FROM scoped AS s INNER JOIN keyed AS k ON k.session_id = s.session_id
		WHERE k.vkey IN {keys:Array(String)}
		WINDOW w AS (PARTITION BY s.session_id ORDER BY s.timestamp, toString(s.id)
			ROWS BETWEEN UNBOUNDED PRECEDING AND UNBOUNDED FOLLOWING)
	),
	marked AS (
		SELECT *, sum(if(` + chVisitBoundaryPredicate() + `, 1, 0))
				OVER (PARTITION BY session_id ORDER BY timestamp, toString(id)
					ROWS BETWEEN UNBOUNDED PRECEDING AND CURRENT ROW) AS visit_no,
			countIf(` + OwnEventCH() + `) OVER (PARTITION BY vkey) AS own_n
		FROM ordered
	)
	SELECT vkey, session_id, visit_no, timestamp, event_name, path, properties, ` + chRowDwellExpr() + ` AS dwell,
		scroll_depth, own_n
	FROM marked
	ORDER BY vkey ASC, timestamp ASC, session_id ASC, (event_name != 'pageview') ASC, event_name ASC, toString(id) ASC
	LIMIT {per_key:UInt32} BY vkey
	SETTINGS do_not_merge_across_partitions_select_final = 1`
}

// VisitCampaignsCHSQL is one identity's visits' campaign tags: per (session_id, visit_no), the first pageview's
// utm_source, utm_medium and utm_campaign by (timestamp, id), an empty tag read as none. Visits are numbered as the
// visits read numbers them (chVisitBoundaryPredicate over the session's rows in range, ordered (timestamp, id)), so a
// row's visit key `{session_id}:{visit_no}` is the visits list's own. The identity is matched as every keyed visitors
// statement matches it: `session_id = key OR visitor_id = key`, then coalesce(min(visitor_id), session_id) = key per
// session. Only visits whose first pageview carried a tag are returned. Named parameters: {site_id:UUID},
// {start:DateTime64(6)}, {end:DateTime64(6)}, {key:String}.
func VisitCampaignsCHSQL() string {
	return `
	WITH scoped AS (
		SELECT id, session_id, visitor_id, timestamp, event_name, utm_source, utm_medium, utm_campaign
		FROM pulse.events FINAL
		WHERE ` + visitorLiveScopeCH() + `
			AND timestamp >= {start:DateTime64(6)} AND timestamp <= {end:DateTime64(6)}
			AND (session_id = {key:String} OR visitor_id = {key:String})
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
	),
	firsts AS (
		SELECT session_id, visit_no,
			argMinIf(tuple(nullIf(CAST(utm_source, 'Nullable(String)'), ''), nullIf(CAST(utm_medium, 'Nullable(String)'), ''),
					nullIf(CAST(utm_campaign, 'Nullable(String)'), '')),
				tuple(timestamp, toString(id)), event_name = 'pageview') AS ft
		FROM marked
		GROUP BY session_id, visit_no
	)
	SELECT session_id, visit_no, tupleElement(ft, 1) AS c_source, tupleElement(ft, 2) AS c_medium, tupleElement(ft, 3) AS c_campaign
	FROM firsts
	WHERE tupleElement(ft, 1) IS NOT NULL OR tupleElement(ft, 2) IS NOT NULL OR tupleElement(ft, 3) IS NOT NULL
	ORDER BY session_id, visit_no
	SETTINGS do_not_merge_across_partitions_select_final = 1`
}
