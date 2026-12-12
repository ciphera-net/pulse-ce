package database

import (
	"context"
	"errors"
	"fmt"
	"github.com/ciphera/pulse-backend/internal/analytics/chevents"
	"strings"
	"sync"
	"time"
)

// ─── Visitor explorer: the ClickHouse seam (PULSE-306, inventory B4; per-day state since PUL-17) ─
//
// Under CHVisitorsSurface the roster, its total, the profile, the visit list and the attributes
// are answered by per-day state (visitors_state.go: ds_visit for served closed days, the raw
// statements below over N ranges for the rest), the visit trail by VisitEventsCHSQL and the live
// dots by VisitorActiveKeysCHSQL. This package cannot import the ClickHouse client (chdash imports
// database), so the arms are installed at boot (SetVisitorCHArms, SetVisitorStateArms).
//
// History: this seam first routed only the LIVE part of a range (today and a floor-clamped partial
// first day) beside visit_rollup / visitor_month_presence for the closed days; those tables, the
// two-range live arms and the legacy path that combined them were retired on 09/10-10-2026
// (an internal note §9).
//
// Text order: the statements order or take MIN over vkey / visitor_id. Postgres compares text
// under the database collation (en_US.utf8), ClickHouse compares bytes. Every session_id and
// visitor_id the tracker mints is 32 lowercase hex characters (measured 05-10-2026: 100 % of a
// day's rows), and for equal-length [0-9a-f] strings en_US.utf8 order is byte order.

// CHVisitorsSurface is the CH_READ_<SURFACE> name the visitor routes register — CH_READ_VISITORS.
const CHVisitorsSurface = "visitors"

// VisitorLiveRange is one live instant range, bounds inclusive. From after To is the unused slot.
type VisitorLiveRange struct{ From, To time.Time }

// VisitorRecencyCandidate is one key and its extremum (MAX of its sessions' last event, or MIN of
// their first) within one walk segment.
type VisitorRecencyCandidate struct {
	Key      string
	Extremum time.Time
}

// VisitorCHArms is the ClickHouse side of the seam's two reads that are not per-day state.
type VisitorCHArms struct {
	// ActiveKeys answers ActiveVisitorKeys (VisitorActiveKeysCHSQL): the identities of the given
	// sessions among their visible events since `since`.
	ActiveKeys func(ctx context.Context, siteID string, sessionIDs []string, since time.Time) ([]string, error)
	// VisitEvents answers ListVisitEvents (the visit's trail, VisitEventsCHSQL): one page of the
	// visit's steps in trail order, plus the visit's total step count.
	VisitEvents func(ctx context.Context, siteID, key, sessionID string, visitNo int, start, end time.Time, limit, offset int) ([]VisitEventCHRow, int, error)
}

var (
	visitorCHArmsMu sync.RWMutex
	visitorCHArms   *VisitorCHArms
)

// SetVisitorCHArms installs the ClickHouse arms (cmd/server at boot). nil uninstalls.
func SetVisitorCHArms(a *VisitorCHArms) {
	visitorCHArmsMu.Lock()
	visitorCHArms = a
	visitorCHArmsMu.Unlock()
}

func currentVisitorCHArms() *VisitorCHArms {
	visitorCHArmsMu.RLock()
	defer visitorCHArmsMu.RUnlock()
	return visitorCHArms
}

var errVisitorCHUnconfigured = errors.New("visitors: no ClickHouse arm installed")

// visitorLiveScopeCH is the shared WHERE of every statement here: the mirror's visibility pair under
// FINAL plus every Postgres statement's own `excluded = false AND cerberus_verdict_id IS NULL`.
//
// Plus the held-session anti-join (HeldSessionsExcludedCH). VisitRollupDaySelectCH (and through it
// day-state's ds_visit) composes it too.
func visitorLiveScopeCH() string {
	return `site_id = {site_id:UUID} AND _deleted = 0
		AND excluded = false` + MarkedRowsExcludedCH("") + HeldSessionsExcludedCH("", HoldsScopeSite)
}

// VisitorRawRangesCH is the raw-range predicate over n inclusive instant ranges, bound as
// {from0:DateTime64(6)}/{to0:DateTime64(6)} … {from<n-1>}/{to<n-1>}. Zero ranges is the constant
// false (`0`), which ClickHouse's key analysis turns into an empty read. Every statement over the
// raw part of a per-day-state request (visitors_state.go: the open day, a floor-clamped first day,
// and any closed day state cannot serve) composes it: one spelling of "inside the raw part".
func VisitorRawRangesCH(n int) string { return visitorRawRangesOver("timestamp", n) }

// visitorRawRangesOver is VisitorRawRangesCH over the named time column (event_ts on the
// engagement side of chevents.Source).
func visitorRawRangesOver(col string, n int) string {
	if n <= 0 {
		return "0"
	}
	parts := make([]string, n)
	for i := range parts {
		parts[i] = fmt.Sprintf("(%[1]s >= {from%[2]d:DateTime64(6)} AND %[1]s <= {to%[2]d:DateTime64(6)})", col, i)
	}
	return "(" + strings.Join(parts, "\n\t\t\t  OR ") + ")"
}

// VisitorRawSessionKeysCHSQL is one row per session over n raw ranges: the identity
// COALESCE(MIN(visitor_id), session_id) and the site-local month of the session's first event in
// range — countDistinctVisitorsPG's per-session shape, without the DISTINCT or a SETTINGS clause,
// so it composes as a subquery. Named parameters: {site_id:UUID}, {tz:String}, the n ranges.
func VisitorRawSessionKeysCHSQL(n int) string {
	return `
		SELECT coalesce(min(visitor_id), session_id) AS vkey,
			formatDateTime(min(timestamp), '%Y-%m', {tz:String}) AS vmonth
		FROM pulse.events FINAL
		WHERE ` + visitorLiveScopeCH() + `
			AND ` + VisitorRawRangesCH(n) + `
		GROUP BY session_id`
}

// VisitorLiveRecencyCHSQL is rawRangeSegment's query on ClickHouse for one range (per-day state's
// raw walk segment). desc: the
// last_seen walk (MAX of each session's last event, newest first); otherwise the first_seen walk
// (MIN of each session's first event, oldest first). Ties vkey ASC. The LIMIT parameter is
// limit_n, never limit: the native protocol's parser rejects a parameter named `limit` after the
// LIMIT keyword (event_properties.go has the measurement).
func VisitorLiveRecencyCHSQL(desc bool) string {
	extremum, dir := "min(sess_first)", "ASC"
	if desc {
		extremum, dir = "max(sess_last)", "DESC"
	}
	return `
	SELECT vkey, ` + extremum + ` AS extremum FROM (
		SELECT coalesce(min(visitor_id), session_id) AS vkey,
			min(timestamp) AS sess_first, max(timestamp) AS sess_last
		FROM pulse.events FINAL
		WHERE ` + visitorLiveScopeCH() + `
			AND timestamp >= {from:DateTime64(6)} AND timestamp <= {to:DateTime64(6)}
		GROUP BY session_id
	)
	GROUP BY vkey
	ORDER BY extremum ` + dir + `, vkey ASC
	LIMIT {limit_n:UInt64}
	SETTINGS do_not_merge_across_partitions_select_final = 1`
}

// VisitorActiveKeysCHSQL is ActiveVisitorKeys on ClickHouse: per session in the given set, its
// identity COALESCE(MIN(visitor_id), session_id) over its visible events since `since`, distinct.
//
// 🔴 ON POSTGRES THIS IS `session_id = ANY(<every active session>)` OVER THE EVENTS TABLE, ON EVERY
// VISITORS PAGE LOAD. On a site with thousands of concurrently active sessions it took 6.0-7.3 s of
// a 6.7-8.7 s request (traces, 06-10-2026); on the mirror the scan is the site's last 30 minutes by
// its primary key.
func VisitorActiveKeysCHSQL() string {
	return `
	SELECT DISTINCT vkey FROM (
		SELECT coalesce(min(visitor_id), session_id) AS vkey
		FROM pulse.events FINAL
		WHERE ` + visitorLiveScopeCH() + `
			AND timestamp >= {since:DateTime64(6)}
			AND session_id IN {sessions:Array(String)}
		GROUP BY session_id
	)
	SETTINGS do_not_merge_across_partitions_select_final = 1`
}

// VisitorRawAggCHSQL is listVisitorsPG's count-sorted aggregate on ClickHouse over n raw ranges,
// without a SETTINGS clause (it composes as the `live` CTE of the per-day-state count-sorted page):
// one row per (vkey, vmonth), columns vkey, vmonth, f (first event), l (last event), pv, ev and vis
// (visits) — named so they never shadow an aggregate's own argument in an outer SELECT. Visits are
// distinct (session, visit_no) with the visit numbering of VisitNumberExpr
// (chVisitBoundaryPredicate over the session's rows ordered (timestamp, id), as
// VisitorRawVisitsByKeysCHSQL numbers them); the identity is COALESCE(MIN(visitor_id), session_id)
// per session and the month that of the session's first event in range, site-local, as
// visitorScopeCTEs derive them.
func VisitorRawAggCHSQL(n int) string {
	return `
	WITH scoped AS (
		SELECT id, session_id, visitor_id, timestamp, event_name
		FROM pulse.events FINAL
		WHERE ` + visitorLiveScopeCH() + `
			AND ` + VisitorRawRangesCH(n) + `
	),
	keyed AS (
		SELECT session_id, coalesce(min(visitor_id), session_id) AS vkey,
			formatDateTime(min(timestamp), '%Y-%m', {tz:String}) AS vmonth
		FROM scoped GROUP BY session_id
	),
	ordered AS (
		SELECT s.*, k.vkey AS vkey, k.vmonth AS vmonth,
			lagInFrame(toNullable(s.timestamp)) OVER w AS prev_ts
		FROM scoped AS s INNER JOIN keyed AS k ON k.session_id = s.session_id
		WINDOW w AS (PARTITION BY s.session_id ORDER BY s.timestamp, toString(s.id)
			ROWS BETWEEN UNBOUNDED PRECEDING AND UNBOUNDED FOLLOWING)
	),
	marked AS (
		SELECT *, sum(if(` + chVisitBoundaryPredicate() + `, 1, 0))
				OVER (PARTITION BY session_id ORDER BY timestamp, toString(id)
					ROWS BETWEEN UNBOUNDED PRECEDING AND CURRENT ROW) AS visit_no
		FROM ordered
	)
	SELECT vkey, vmonth, min(timestamp) AS f, max(timestamp) AS l,
		toInt64(countIf(event_name = 'pageview')) AS pv, toInt64(countIf(event_name != 'pageview')) AS ev,
		toInt64(uniqExact(session_id, visit_no)) AS vis
	FROM marked
	GROUP BY vkey, vmonth`
}

// VisitorLiveVisit is one visit for a keyed read (part 2 of PULSE-306): what the Postgres keyed
// statements derive per (vkey, session, visit) from visitorScopeCTEsForKey(s) /
// visitorAttributesQuery, and what per-day state stores per visit (ds_visit). EntryPath/Referrer are the visit's first pageview by
// (timestamp, id) — nil when the visit has no pageview; the dimension fields are its last event's
// by (timestamp DESC, id DESC).
type VisitorLiveVisit struct {
	Key, Month, SessionID string
	VisitNo               int
	StartedAt, EndedAt    time.Time
	Pageviews, Events     int
	EntryPath, Referrer   *string
	// ExitPath is the visit's last pageview by (timestamp DESC, id DESC); nil without a pageview.
	ExitPath *string
	// Duration is VisitorVisitDurationExpr (SUM of PageTimeExpr over the visit's PAGEVIEWS, next_ts over the
	// session's pageviews; NULL when no page carries a time) and HasDurationSignal VisitorVisitSignalExpr.
	Duration              *float64
	HasDurationSignal     bool
	Country, Region, City *string
	DeviceType, Browser   *string
	OS, Language          *string
	ScreenResolution      *string
	Timezone              *string
}

// chVisitorPageviewWindow is the window every Visitors statement takes next_ts over: the session's PAGEVIEWS, in the
// visit order. PageTimeExpr defines a page's time from one pageview to the next (the last page counting its own
// measurement), and the dashboard's composers already take next_ts so (today_single_pass_ch_sql.go and
// daystate/build_sql.go partition by session and is_pv). Over EVERY row, a custom event fired while a page was read (a
// click, an outbound link, add to cart) cut that page at the event and added its own gap to the visit: a visit whose
// pages hold 14 s and 116 s read 30 s, its first-to-last span (ask 32, 03-12-2026,
// an internal note). prev_ts stays over every row on purpose: a custom event
// still bridges a pause between pages (chVisitBoundaryPredicate), so no visit splits or merges.
const chVisitorPageviewWindow = `wp AS (PARTITION BY s.session_id, (s.event_name = 'pageview') ORDER BY s.timestamp, toString(s.id)
			ROWS BETWEEN UNBOUNDED PRECEDING AND UNBOUNDED FOLLOWING)`

// chVisitorPageTimeExpr is chPageTimeExpr on a pageview row and NULL on any other: only a page carries time, so a
// custom event adds nothing to its visit (its next_ts, over the custom events, is never read).
func chVisitorPageTimeExpr() string {
	return `if(event_name = 'pageview', ` + chPageTimeExpr() + `, NULL)`
}

// VisitorRawVisitsByKeysCHSQL returns one row per visit, over n raw ranges, of the sessions matching
// the key set (`session_id IN keys OR visitor_id IN keys`, as the Postgres keyed scope), with the visit
// numbering of VisitNumberExpr (chVisitBoundaryPredicate: a new visit at a session's first event
// and after any gap over 1800 s), rows ordered (timestamp, id) — toString(id), for the byte order
// Postgres gives a uuid — and the visit's duration from chPageTimeExpr, the dashboard engine's
// own PageTimeExpr twin on pageview rows only, with next_ts over the session's pageviews
// (chVisitorPageviewWindow). lag/lead read toNullable(timestamp) over the FULL frame (a frame ending at the current row makes leadInFrame NULL). ClickHouse re-runs a
// CTE at every reference, so `scoped` is read twice (its key-filtered rows). First touch, exit and
// latest are argMin/argMax over (timestamp, toString(id)) of a TUPLE, so a NULL referrer or
// dimension is returned as NULL instead of skipped; sum() of an all-NULL page_time is NULL, as
// Postgres's SUM.
//
// Phase 4 step 4: m is where the duration measures come from (chevents.Source over the site and the
// n raw ranges; callers pass chevents.Current()). Columns is the former text.
func VisitorRawVisitsByKeysCHSQL(m chevents.Mode, n int) string {
	scope := chevents.Scope{
		Sites: "site_id = {site_id:UUID}",
		Time:  func(col string) string { return visitorRawRangesOver(col, n) },
	}
	return `
	WITH scoped AS (
		SELECT id, session_id, visitor_id, timestamp, event_name, path, referrer,
			country, region, city, device_type, browser, os, language, screen_resolution, timezone,
			duration, visible_duration, engaged_duration
		FROM ` + chevents.Source(m, "", scope) + `
		WHERE ` + visitorLiveScopeCH() + `
			AND ` + VisitorRawRangesCH(n) + `
			AND (session_id IN {keys:Array(String)} OR visitor_id IN {keys:Array(String)})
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
	)
	SELECT vkey, vmonth, session_id, visit_no, started_at, ended_at, pageviews, events,
		tupleElement(ft, 1), tupleElement(ft, 2), tupleElement(lp, 1), visit_duration, has_signal,
		tupleElement(la, 1), tupleElement(la, 2), tupleElement(la, 3), tupleElement(la, 4), tupleElement(la, 5),
		tupleElement(la, 6), tupleElement(la, 7), tupleElement(la, 8), tupleElement(la, 9)
	FROM (
		SELECT vkey, vmonth, session_id, visit_no,
			min(timestamp) AS started_at, max(timestamp) AS ended_at,
			countIf(event_name = 'pageview') AS pageviews, countIf(event_name != 'pageview') AS events,
			argMinIf(tuple(path, referrer), tuple(timestamp, toString(id)), event_name = 'pageview') AS ft,
			argMaxIf(tuple(path), tuple(timestamp, toString(id)), event_name = 'pageview') AS lp,
			sum(page_time) AS visit_duration,
			countIf(page_time IS NOT NULL) > 0 AS has_signal,
			argMax(tuple(country, region, city, device_type, browser, os, language, screen_resolution, timezone),
				tuple(timestamp, toString(id))) AS la
		FROM marked
		GROUP BY vkey, vmonth, session_id, visit_no
	)
	SETTINGS do_not_merge_across_partitions_select_final = 1`
}
