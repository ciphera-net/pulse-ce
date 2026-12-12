package database

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/lib/pq"
)

// * The Visitors surface — per-visitor reads for the authenticated dashboard.
// * Design: an internal note (§4 wire contract,
// * §5 query plan, §9a the approved UI).
// *
// * THREE RULES THIS FILE OBEYS, each of which the estate has already paid for once:
// *
// *  1. The dedup key is `COALESCE(MIN(visitor_id), session_id)` computed PER SESSION,
// *     never row-level `COALESCE(visitor_id, session_id)`. The two disagree on exactly
// *     one cohort — a session straddling the 26-08-2026 rollout instant, whose early
// *     rows have no visitor_id — where the row-level form splits one person into two
// *     visitors. dimension_rates.go, stats.go and stats_extra.go all use the session
// *     form; a second definition of "who is one visitor" would eventually disagree
// *     with the headline count on the same dashboard (the F16 lesson).
// *
// *  2. Visits come from the VisitNumberExpr kit in dimension_rates.go, composed as
// *     literals rather than re-spelled. That kit IS the definition of a visit
// *     (gaps <= 1800s, bounded by session), and it carries a hard-won subtlety in
// *     VisitSignalExpr that a hand-written copy would lose.
// *
// *  3. Every query carries `excluded = false AND cerberus_verdict_id IS NULL`.
// *     TestEveryEventReadCarriesTheConvictionFilter enforces this by regex over every
// *     SQL literal in the package, so a query that forgets it fails the build rather
// *     than quietly showing a site's owner the bots Cerberus convicted.
// *
// * WHAT IS NOT HERE, deliberately: no export path, no admin path, no public-share
// * path, no Public Read API path. Event.VisitorID keeps its `json:"-"` and these
// * dedicated wire types are the only way a visitor key reaches a client — an
// * authenticated site member's own dashboard, gated on sites.visitor_views_enabled.

// VisitorIdentityEpoch is the instant visitor_id started being written (migration 163's
// rollout, 26-08-2026 11:17:46 UTC). Rows before it have visitor_id NULL forever — the IP
// the hash needs was never stored, so a backfill is impossible, not pending.
//
// It is the floor of every range this surface will answer for. Asking for December 2025
// would not return an empty page; it would return per-DAY identities wearing per-MONTH
// labels, because the COALESCE fallback lands on session_id. That is a wrong answer that
// looks like a right one, so the range is clamped instead.
var VisitorIdentityEpoch = time.Date(2026, 8, 26, 11, 17, 46, 0, time.UTC)

// EngagedDurationEpoch is the instant visit duration started measuring ENGAGED time: the
// tracker v1.2.0 CDN rollout, 04-09-2026 08:59:47 UTC (migration 177; the backend had
// shipped at 08:47:06). Every row before it has engaged_duration NULL forever — the old
// script never measured it — so its time is bounded at READ time from wall-clock and
// visible time: an upper-bound estimate, not a measurement. The CDN instant, not the
// backend one, is the boundary, because nothing could send the new field before the new
// script was served. Record: an internal note
var EngagedDurationEpoch = time.Date(2026, 9, 4, 8, 59, 47, 0, time.UTC)

// VisitorRangeFloor is the earliest instant this site can be asked about:
// max(the identity epoch, now - the site's retention).
//
// The retention arm is dormant today (every site's retention reaches back past the epoch)
// and is built anyway, because the day it stops being dormant is the day a partially
// purged month would otherwise render as a complete journey with a hole in it.
// DataRetentionMonths == 0 means keep forever, so it contributes no floor.
func VisitorRangeFloor(site *Site, now time.Time) time.Time {
	floor := VisitorIdentityEpoch
	if site != nil && site.DataRetentionMonths > 0 {
		retention := now.AddDate(0, -site.DataRetentionMonths, 0)
		if retention.After(floor) {
			return retention
		}
	}
	return floor
}

// ProfileDayEndInstant is the instant a profile ends: the next midnight after its last visit,
// in the SITE's timezone. visitor_id is NULL on every row, so a profile's key is a session id,
// which rotates at the site's local midnight: a profile covers up to one site day.
//
// 🔴 THE SERVER OWNS THIS INSTANT, as it owned the month's end before it. The detail page once
// derived a reset date from a `YYYY-MM` string with `new Date(y, m, 1)`, the BROWSER's
// midnight, so one visitor's identity appeared to reset on different dates for different
// colleagues, and an identity that had already reset was still captioned in the present tense.
//
// The day end is computed on the CIVIL date (time.Date normalises the wall clock), never as
// +24h, so a 23- or 25-hour DST day still ends at midnight. A timezone the runtime cannot load
// falls back to UTC, the same substitution the rest of the read path makes and the value
// `sites.timezone` itself defaults to; never the reader's zone, which was the whole defect.
func ProfileDayEndInstant(lastSeen time.Time, timezone string) time.Time {
	loc := loadSiteLocationOrUTC(timezone)
	l := lastSeen.In(loc)
	return time.Date(l.Year(), l.Month(), l.Day()+1, 0, 0, 0, 0, loc)
}

// VisitorSortColumns is the CLOSED allowlist of `sort=` values, mapped to the SQL each
// one orders by. An unknown value is a 400 at the handler, never a silent fall-back to
// last_seen — a caller who asked for a sort that does not exist got the wrong answer,
// and the house rule is that failures are visible.
//
// The map's VALUES are the only thing ever interpolated into the ORDER BY. A caller's
// string is a key lookup and reaches the query builder as nothing at all.
var VisitorSortColumns = map[string]string{
	"last_seen":  "last_seen",
	"first_seen": "first_seen",
	"pageviews":  "pageviews",
	"visits":     "visits",
	"events":     "events",
}

// VisitorListRow is one row of the roster (§4.1). Every dimension is a pointer: NULL
// means "not collected for this site, or absent on the rows we can see", and the client
// renders an em dash. None of them is ever coalesced to a zero or an empty string —
// D7's rule is that the surface never shows more than the site's own settings collected.
type VisitorListRow struct {
	VisitorKey string    `json:"visitor_key"`
	Month      string    `json:"month"`
	FirstSeen  time.Time `json:"first_seen"`
	LastSeen   time.Time `json:"last_seen"`
	Visits     int       `json:"visits"`
	Pageviews  int       `json:"pageviews"`
	Events     int       `json:"events"`

	Country          *string `json:"country"`
	Region           *string `json:"region"`
	City             *string `json:"city"`
	DeviceType       *string `json:"device_type"`
	Browser          *string `json:"browser"`
	OS               *string `json:"os"`
	Language         *string `json:"language"`
	ScreenResolution *string `json:"screen_resolution"`
	Referrer         *string `json:"referrer"`
	EntryPath        *string `json:"entry_path"`

	ActiveNow bool `json:"active_now"`

	// OwnEvents is the identity's count of the site's own events in range (IsSiteOwnEvent): the Visitors page's
	// Events column (R110). Set by the scoped read and by include=day; absent otherwise, so the roster's wire is
	// unchanged.
	OwnEvents *int `json:"own_events,omitempty"`
	// Day is the identity's day for the page's marks (include=day): its visits in order, each its steps in the trail's
	// shape, at most VisitorDayStepCap steps.
	Day []VisitorDayVisit `json:"day,omitempty"`
}

// VisitorProfile is the detail header (§4.2).
type VisitorProfile struct {
	VisitorKey string `json:"visitor_key"`
	Month      string `json:"month"`
	// MonthResetsAt is when this identity ends, as an INSTANT rather than as a date string.
	// The client formats it in the site's zone (site_timezone, alongside it on the wire) and
	// compares it to now to decide tense. A profile covers up to one day, so it is the next
	// local midnight after LastSeen (ProfileDayEndInstant). Null only when the server could
	// not compute it, in which case the page says nothing about the reset rather than
	// guessing at one. The key name is historical: no identity lasts a month any more, and
	// the key goes a release after the frontend stops reading it.
	MonthResetsAt *time.Time `json:"month_resets_at"`
	FirstSeen     time.Time  `json:"first_seen"`
	LastSeen      time.Time  `json:"last_seen"`
	Visits        int        `json:"visits"`
	Pageviews     int        `json:"pageviews"`
	Events        int        `json:"events"`
	// AvgVisitSeconds averages only the visits whose duration was MEASURED
	// (VisitSignalExpr). A visitor whose every visit was a single unbeaconed pageview
	// has no measured duration at all, and that is null — never a fabricated 0, which
	// would read as "they left instantly".
	AvgVisitSeconds *float64 `json:"avg_visit_seconds"`

	Country          *string `json:"country"`
	Region           *string `json:"region"`
	City             *string `json:"city"`
	DeviceType       *string `json:"device_type"`
	Browser          *string `json:"browser"`
	OS               *string `json:"os"`
	Language         *string `json:"language"`
	ScreenResolution *string `json:"screen_resolution"`
	// Timezone is the visitor's SELF-REPORTED IANA zone (an event signal, like the
	// screen size). It backs the detail page's "16:29 where they are" clock. Null when
	// the site does not collect audience data or the client did not report one.
	Timezone *string `json:"timezone"`

	Referrer  *string `json:"referrer"`
	EntryPath *string `json:"entry_path"`

	ActiveNow bool `json:"active_now"`
}

// VisitRow is one visit of one visitor (§4.3).
type VisitRow struct {
	// VisitKey is `{session_id}:{visit_no}`. It is opaque to the client and is
	// re-verified against the visitor on the way back in — a caller cannot read another
	// visitor's trail by editing the session half, because the events query filters on
	// the visitor key as well.
	VisitKey        string    `json:"visit_key"`
	StartedAt       time.Time `json:"started_at"`
	EndedAt         time.Time `json:"ended_at"`
	DurationSeconds *float64  `json:"duration_seconds"`
	Pageviews       int       `json:"pageviews"`
	Events          int       `json:"events"`
	EntryPath       *string   `json:"entry_path"`
	ExitPath        *string   `json:"exit_path"`
	Referrer        *string   `json:"referrer"`
	// Campaign is the visit's campaign tags (its first pageview's), asked for with include=campaign by the Visitors
	// page in beta; absent otherwise, and absent for a visit without tags.
	Campaign *VisitCampaign `json:"campaign,omitempty"`
}

// VisitEvent is one step of the trail (§4.4).
type VisitEvent struct {
	Timestamp time.Time `json:"timestamp"`
	// Type is "pageview" or "custom" — derived from event_name, which is the only
	// type discriminator events has (there is no `type` column).
	Type      string `json:"type"`
	EventName string `json:"event_name"`
	// Path is nullable for the same reason every dimension on this surface is:
	// a site that has switched collect_page_paths off must get an em dash here,
	// not a "/" that asserts a page. The column itself is NOT NULL — the null
	// is applied on the way out, by applyTrailSettings.
	Path *string `json:"path"`
	// Properties is D6: the site owner's own custom-event payload, in full.
	// Values are rendered as text; see decodeProperties for why this does not use
	// JSONBMap.
	Properties map[string]string `json:"properties,omitempty"`
	// Duration is the STORED dwell for this pageview, never recomputed from the gap
	// to the next event. Null where the beacon never arrived.
	Duration    *float64 `json:"duration"`
	ScrollDepth *int     `json:"scroll_depth"`
}

// visitorScopeCTEs() is the shared head of every Postgres query here: the site's visible rows in
// range, the per-session visitor key, and the visit numbering. $1 site_id, $2/$3 the INCLUSIVE
// instant range, $4 site timezone.
//
// 🔑 SINCE THE POSTGRES ROLLUPS WERE RETIRED (09/10-10-2026) THIS IS THE WHOLE POSTGRES ANSWER, NOT
// A LIVE HALF. visit_rollup, visitor_month_presence and visitor_presence_days used to answer the
// closed site-local days and this chain only today and a floor-clamped partial first day
// (PULSE-182 Lane V). Every production read is now served from ClickHouse per-day state
// (visitors_state.go, routed under CHVisitorsSurface); this chain answers what the ClickHouse
// engine does not serve — a surface whose CH_READ_VISITORS is off (staging runs no ClickHouse at
// all), an ineligible site, a direct untagged call — and it is the equivalence tests' oracle
// (an internal note §9). On a large site a 30-day range here is
// the whole range's events; that cost is why production does not read it.
//
// `vmonth` is derived per SESSION, not per row. A session is bounded by the site's local day
// (session_id rotates at local midnight), so all of its rows share one calendar month and
// MIN(timestamp) picks it unambiguously. Grouping the aggregate by (vkey, vmonth) is what makes a
// range spanning a month boundary show a returning reader once per month — the identity genuinely
// reset, and pretending otherwise would be the one thing this surface must not do.
//
// The visit KEY is per session too: COALESCE(MIN(visitor_id), session_id) over the session's rows.
// Per-day state keys a CLOSED day's visits per VISIT instead (the visits rollup writer's own rule,
// kept by ds_visit: database.VisitRollupDaySelectCH), so for a session whose visits carry different
// visitor ids the two engines name the visits differently — the one shape on which this chain and
// the state path disagree by design (TestVisitorStateKeysAClosedDayPerVisit pins both sides).
func visitorScopeCTEs() string {
	return `
	scoped AS (
		SELECT e.id, e.session_id, e.visitor_id, e.timestamp, e.event_name, e.duration,
			e.visible_duration, e.engaged_duration,
			e.path, e.referrer, e.country, e.region, e.city, e.device_type,
			e.browser, e.os, e.language, e.screen_resolution, e.timezone
		FROM events e
		WHERE e.site_id = $1 AND e.excluded = false AND e.cerberus_verdict_id IS NULL` + HeldSessionsExcludedPG("e.") + `
			AND e.timestamp >= $2 AND e.timestamp <= $3
	),
	session_keys AS (
		SELECT session_id,
			COALESCE(MIN(visitor_id), session_id) AS vkey,
			to_char(MIN(timestamp) AT TIME ZONE $4, 'YYYY-MM') AS vmonth
		FROM scoped
		GROUP BY session_id
	),
	ordered_events AS (
		SELECT s.*, k.vkey, k.vmonth,
			LAG(s.timestamp) OVER (PARTITION BY s.session_id ORDER BY s.timestamp, s.id) AS prev_ts,
			` + visitorNextPageviewPG + `
		FROM scoped s
		JOIN session_keys k USING (session_id)
	),
	` + VisitMarksCTE
}

// visitorNextPageviewPG is next_ts as the Visitors statements take it on Postgres: the session's next PAGEVIEW, never
// the next event (PageTimeExpr's own definition; VisitorVisitDurationExpr explains the bug the next event caused,
// ask 32, 03-12-2026). chVisitorPageviewWindow is the ClickHouse twin. prev_ts stays over every row: a custom event
// still bridges a pause between pages, so the visit numbering is unchanged.
const visitorNextPageviewPG = `LEAD(s.timestamp) OVER (PARTITION BY s.session_id, (s.event_name = 'pageview') ORDER BY s.timestamp, s.id) AS next_ts`

// visitorScopeCTEsForKey() is visitorScopeCTEs() with ONE extra predicate pushed into `scoped`'s
// WHERE: `AND (e.session_id = $5 OR e.visitor_id = $5)`. GetVisitorProfile and ListVisitorVisits
// both already know the ONE vkey they are answering for — without this, they would reconstruct
// every visit of the WHOLE SITE in range before filtering down to one person. Every row of a
// session whose rows all carry one visitor id (or none) carries session_id = vkey or visitor_id =
// vkey, so for those sessions this is a complete pre-filter. ⚠️ For a session whose rows carry
// DIFFERENT visitor ids (or some none) it is not: the session's vkey is its MIN(visitor_id), but
// only the rows stamped with that id match, so the key's profile, visits and attributes count
// those rows only, while the roster's total counts the whole session. Per-day
// state's raw part uses the same scope (VisitorRawVisitsByKeysCHSQL), so the engines agree; the
// shape is 0.14 % of production sessions (TestVisitorStateKeysAClosedDayPerVisit, and §9 of the
// plan doc).
func visitorScopeCTEsForKey() string {
	return `
	scoped AS (
		SELECT e.id, e.session_id, e.visitor_id, e.timestamp, e.event_name, e.duration,
			e.visible_duration, e.engaged_duration,
			e.path, e.referrer, e.country, e.region, e.city, e.device_type,
			e.browser, e.os, e.language, e.screen_resolution, e.timezone
		FROM events e
		WHERE e.site_id = $1 AND e.excluded = false AND e.cerberus_verdict_id IS NULL` + HeldSessionsExcludedPG("e.") + `
			AND e.timestamp >= $2 AND e.timestamp <= $3
			AND (e.session_id = $5 OR e.visitor_id = $5)
	),
	session_keys AS (
		SELECT session_id,
			COALESCE(MIN(visitor_id), session_id) AS vkey,
			to_char(MIN(timestamp) AT TIME ZONE $4, 'YYYY-MM') AS vmonth
		FROM scoped
		GROUP BY session_id
	),
	ordered_events AS (
		SELECT s.*, k.vkey, k.vmonth,
			LAG(s.timestamp) OVER (PARTITION BY s.session_id ORDER BY s.timestamp, s.id) AS prev_ts,
			` + visitorNextPageviewPG + `
		FROM scoped s
		JOIN session_keys k USING (session_id)
	),
	` + VisitMarksCTE
}

// VisitorListParams carries one page request.
type VisitorListParams struct {
	SiteID   string
	Timezone string
	Start    time.Time
	End      time.Time
	// Sort is a KEY of VisitorSortColumns (or, for a scoped request, of VisitorScopedSortColumns), already validated
	// by the handler.
	Sort     string
	Order    string
	Page     int
	PageSize int

	// Filters, Only and Named are the Visitors page's scope (visitors_scoped.go): the dashboard's filter, a quick tab
	// and the site's named events (which the Converted tab counts). A request with a filter, a tab or sort=own_events
	// is answered by the scoped read (Scoped).
	Filters PageFilters
	Only    VisitorOnly
	Named   []string
}

// ListVisitors returns one page of the roster plus the pre-LIMIT total.
//
// Under CHVisitorsSurface (CH_READ_VISITORS, tagged by the handler when the ClickHouse engine can
// serve the site) the whole read — total and page — is answered by ClickHouse from per-day state
// (listVisitorsState, visitors_state.go); a ClickHouse failure is the classified error routeRead
// returns, never a Postgres read (PUL-16). Otherwise it is answered by Postgres alone
// (listVisitorsPG).
//
// The total is SORT-INDEPENDENT: the number of distinct (vkey, vmonth) identities in range,
// computed once, the same way, whichever column orders the page. `last_seen desc` (the page's
// default, and the ONLY sort the presence field ever requests) and `first_seen asc` list each KEY
// once, by the extremum walk (visitor_recency.go); every other sort lists each (vkey, vmonth)
// identity, ordered by the column, then vkey, then vmonth.
func (c *Client) ListVisitors(ctx context.Context, p VisitorListParams) ([]VisitorListRow, int, error) {
	ctx, cancel := withTimeout(ctx, MediumQueryTimeout)
	defer cancel()

	// The Visitors page's scope (a filter, a quick tab, a sort by the site's own events) has no per-day-state answer:
	// one raw statement over the range answers it (visitors_scoped.go). Everything else is the roster as it was.
	if p.Scoped() {
		return c.listVisitorsScoped(ctx, p)
	}

	sortCol, ok := VisitorSortColumns[p.Sort]
	if !ok {
		// Unreachable from the handler, which validates first. Kept as a hard stop so a
		// future caller cannot reach the query builder with an unvalidated string.
		return nil, 0, fmt.Errorf("list visitors: unknown sort %q", p.Sort)
	}
	order := "DESC"
	if strings.EqualFold(p.Order, "asc") {
		order = "ASC"
	}

	type rosterPage struct {
		rows  []VisitorListRow
		total int
	}
	got, err := routeRead(ctx,
		func(ctx context.Context) (rosterPage, error) {
			rows, total, err := c.listVisitorsPG(ctx, p, sortCol, order)
			return rosterPage{rows, total}, err
		},
		func(ctx context.Context) (rosterPage, error) {
			rows, total, err := c.listVisitorsState(ctx, p, sortCol, order)
			return rosterPage{rows, total}, err
		})
	if err != nil {
		return nil, 0, err
	}
	return got.rows, got.total, nil
}

// listVisitorsPG is ListVisitors on Postgres alone: the exact total, then the page — the two
// recency sorts by the extremum walk, every other sort by one aggregate statement.
func (c *Client) listVisitorsPG(ctx context.Context, p VisitorListParams, sortCol, order string) ([]VisitorListRow, int, error) {
	total, err := c.countDistinctVisitorsPG(ctx, p.SiteID, p.Start, p.End, p.Timezone)
	if err != nil {
		return nil, 0, fmt.Errorf("list visitors: total: %w", err)
	}

	// 🔑 `last_seen desc` and `first_seen asc` have a DECIDABLE extremum walking the range from
	// its newest (oldest) end — see visitor_recency.go's own header for the argument, and for why
	// the other two combinations of these same two columns, plus every count-based sort, stay on
	// the full-range aggregate below.
	if (p.Sort == "last_seen" && order == "DESC") || (p.Sort == "first_seen" && order == "ASC") {
		rows, err := c.listVisitorsRecencyPG(ctx, p, order == "DESC")
		if err != nil {
			return nil, 0, err
		}
		return rows, total, nil
	}

	offset := (p.Page - 1) * p.PageSize
	// sortCol and order come from the allowlist, never the request. vmonth closes the order: a key
	// active in two identity-months is two rows, and without it Postgres orders the pair by its
	// plan (per-day state orders them by month, chdash.visitorStatePageSQL).
	query := `WITH ` + visitorScopeCTEs() + `,
	agg AS (
		SELECT vkey, vmonth,
			MIN(timestamp) AS first_seen, MAX(timestamp) AS last_seen,
			COUNT(*) FILTER (WHERE event_name = 'pageview') AS pageviews,
			COUNT(*) FILTER (WHERE event_name <> 'pageview') AS events,
			COUNT(DISTINCT (session_id, visit_no)) AS visits
		FROM visit_marks
		GROUP BY vkey, vmonth
	)
	SELECT vkey, vmonth, first_seen, last_seen, visits, pageviews, events
	FROM agg
	ORDER BY ` + sortCol + ` ` + order + `, vkey ASC, vmonth ASC
	LIMIT $5 OFFSET $6`
	rows, err := scanVisitorListRows(c.getDB().QueryContext(ctx, query,
		p.SiteID, p.Start, p.End, p.Timezone, p.PageSize, offset))
	if err != nil {
		return nil, 0, err
	}
	return rows, total, nil
}

// countDistinctVisitorsPG is the roster's total on Postgres: the distinct (vkey, vmonth) identities
// active in [start, end] — per session, COALESCE(MIN(visitor_id), session_id) and the site-local
// month of the session's first event in range. The lightest statement that answers "which
// identities": none of visitorScopeCTEs()' visit-numbering machinery, which exists to number VISITS,
// which nothing here needs. Its ClickHouse twin is the raw part of chdash's state total
// (database.VisitorRawSessionKeysCHSQL).
func (c *Client) countDistinctVisitorsPG(ctx context.Context, siteID string, start, end time.Time, timezone string) (int, error) {
	q := `
		WITH scoped AS (
			SELECT e.session_id, e.visitor_id, e.timestamp
			FROM events e
			WHERE e.site_id = $1 AND e.excluded = false AND e.cerberus_verdict_id IS NULL` + HeldSessionsExcludedPG("e.") + `
				AND e.timestamp >= $2 AND e.timestamp <= $3
		),
		session_keys AS (
			SELECT COALESCE(MIN(visitor_id), session_id) AS vkey,
				to_char(MIN(timestamp) AT TIME ZONE $4, 'YYYY-MM') AS vmonth
			FROM scoped
			GROUP BY session_id
		)
		SELECT COUNT(*) FROM (SELECT DISTINCT vkey, vmonth FROM session_keys) k`
	var n int
	if err := c.getDB().QueryRowContext(ctx, q, siteID, start, end, timezone).Scan(&n); err != nil {
		return 0, fmt.Errorf("count distinct visitors: %w", err)
	}
	return n, nil
}

// scanVisitorListRows reads one page of ListVisitors' count-sorted statement.
func scanVisitorListRows(rows *sql.Rows, err error) ([]VisitorListRow, error) {
	if err != nil {
		return nil, fmt.Errorf("list visitors: %w", err)
	}
	defer rows.Close()
	out := []VisitorListRow{}
	for rows.Next() {
		var r VisitorListRow
		if err := rows.Scan(&r.VisitorKey, &r.Month, &r.FirstSeen, &r.LastSeen,
			&r.Visits, &r.Pageviews, &r.Events); err != nil {
			return nil, fmt.Errorf("list visitors: scan: %w", err)
		}
		out = append(out, r)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("list visitors: rows: %w", err)
	}
	return out, nil
}

// VisitorAttrs is the second step of §5's two-step list: dimensions for JUST the
// keys on the page. Fetching them in the aggregate would mean an ordered array_agg over
// every row in range; fetching them for fifty keys is a bounded 20 ms.
//
// Two different "when" rules, and they are not interchangeable:
//   - referrer + entry_path are FIRST TOUCH — the first pageview of the range. An "entry
//     path" that reported the latest page would not be an entry path, and the detail
//     page's Profile card labels this pair "first touch" on its face.
//   - everything else is LATEST OBSERVED — the row nearest last_seen. A visitor who
//     switched from phone to laptop is currently on a laptop.
type VisitorAttrs struct {
	Country          *string
	Region           *string
	City             *string
	DeviceType       *string
	Browser          *string
	OS               *string
	Language         *string
	ScreenResolution *string
	Timezone         *string
	Referrer         *string
	EntryPath        *string
}

// visitorAttributesQuery() is VisitorAttributes on Postgres. It operates at the VISIT grain — one
// row per (vkey, visit), carrying that visit's own first pageview (entry_path/referrer) and its
// own most-recently-observed dimension row — because that is the grain per-day state stores
// (ds_visit), so both engines reduce the same rows the same way (reduceVisitorAttributes is the
// Go twin of `latest` / `first_touch` below).
//
// 🔑 "latest" is EXACT: the visit holding the globally most recent event is, by construction, the
// one with the largest ended_at (no other visit can contain a later event or its own ended_at
// would be larger).
//
// ⚠️ "first_touch" is a NAMED, NARROW approximation, not a silent one. Ordering visits by
// `started_at` (a visit's MIN over ALL its events, including non-pageview ones) is NOT always the
// same as ordering by "that visit's own first pageview": it disagrees only for a vkey whose very
// EARLIEST visit contains no pageview at all (a custom-events-only visit) while a LATER visit does.
// Pageview-less visits are excluded from the candidates (`WHERE entry_path IS NOT NULL`), so it
// never surfaces a blank first touch where a real one exists.
//
// Equal instants between two of one key's visits are broken by session_id then visit_no (byte
// order: COLLATE "C"), the rule reduceVisitorAttributes applies, so the answer never depends on
// the plan.
func visitorAttributesQuery() string {
	return `
	WITH scoped AS (
		SELECT e.id, e.session_id, e.visitor_id, e.timestamp, e.event_name,
			e.path, e.referrer, e.country, e.region, e.city, e.device_type,
			e.browser, e.os, e.language, e.screen_resolution, e.timezone
		FROM events e
		WHERE e.site_id = $1 AND e.excluded = false AND e.cerberus_verdict_id IS NULL` + HeldSessionsExcludedPG("e.") + `
			AND e.timestamp >= $2 AND e.timestamp <= $3
			AND (e.session_id = ANY($4::text[]) OR e.visitor_id = ANY($4::text[]))
	),
	session_keys AS (
		SELECT session_id, COALESCE(MIN(visitor_id), session_id) AS vkey
		FROM scoped GROUP BY session_id
	),
	ordered AS (
		SELECT s.*, k.vkey,
			LAG(s.timestamp) OVER (PARTITION BY s.session_id ORDER BY s.timestamp, s.id) AS prev_ts,
			LEAD(s.timestamp) OVER (PARTITION BY s.session_id ORDER BY s.timestamp, s.id) AS next_ts
		FROM scoped s JOIN session_keys k USING (session_id)
	),
	marks AS (
		SELECT *, ` + VisitNumberExpr + ` AS visit_no
		FROM ordered
	),
	per_visit AS (
		SELECT vkey, session_id, visit_no,
			MIN(timestamp) AS started_at, MAX(timestamp) AS ended_at
		FROM marks GROUP BY vkey, session_id, visit_no
	),
	visit_first_touch AS (
		SELECT DISTINCT ON (session_id, visit_no) session_id, visit_no, path AS entry_path, referrer
		FROM marks WHERE event_name = 'pageview'
		ORDER BY session_id, visit_no, timestamp ASC, id ASC
	),
	visit_latest AS (
		SELECT DISTINCT ON (session_id, visit_no) session_id, visit_no,
			country, region, city, device_type, browser, os, language, screen_resolution, timezone
		FROM marks ORDER BY session_id, visit_no, timestamp DESC, id DESC
	),
	visits AS (
		SELECT p.vkey, p.session_id, p.visit_no, p.started_at, p.ended_at, ft.entry_path, ft.referrer,
			la.country, la.region, la.city, la.device_type, la.browser, la.os,
			la.language, la.screen_resolution, la.timezone
		FROM per_visit p
		LEFT JOIN visit_first_touch ft USING (session_id, visit_no)
		LEFT JOIN visit_latest la USING (session_id, visit_no)
	),
	latest AS (
		SELECT DISTINCT ON (vkey) vkey, country, region, city, device_type,
			browser, os, language, screen_resolution, timezone
		FROM visits ORDER BY vkey, ended_at DESC, session_id COLLATE "C" DESC, visit_no DESC
	),
	first_touch AS (
		SELECT DISTINCT ON (vkey) vkey, entry_path, referrer
		FROM visits WHERE entry_path IS NOT NULL
		ORDER BY vkey, started_at ASC, session_id COLLATE "C" ASC, visit_no ASC
	)
	SELECT l.vkey, l.country, l.region, l.city, l.device_type, l.browser, l.os,
		l.language, l.screen_resolution, l.timezone, f.entry_path, f.referrer
	FROM latest l LEFT JOIN first_touch f USING (vkey)`
}

// VisitorAttributes fetches dimensions for a set of visitor keys: per-day state under
// CHVisitorsSurface (visitorAttributesState), Postgres otherwise (visitorAttributesQuery(), the page's
// key set pushed into its raw-events scan as `session_id = ANY(keys) OR visitor_id = ANY(keys)`
// rather than reconstructing the whole site's visits before filtering).
func (c *Client) VisitorAttributes(ctx context.Context, siteID, timezone string, start, end time.Time, keys []string) (map[string]VisitorAttrs, error) {
	out := map[string]VisitorAttrs{}
	if len(keys) == 0 {
		return out, nil
	}

	ctx, cancel := withTimeout(ctx, MediumQueryTimeout)
	defer cancel()

	return routeRead(ctx,
		func(ctx context.Context) (map[string]VisitorAttrs, error) {
			return c.visitorAttributesPG(ctx, siteID, start, end, keys)
		},
		func(ctx context.Context) (map[string]VisitorAttrs, error) {
			return c.visitorAttributesState(ctx, siteID, timezone, start, end, keys)
		})
}

// visitorAttributesPG is VisitorAttributes on Postgres alone (visitorAttributesQuery()).
func (c *Client) visitorAttributesPG(ctx context.Context, siteID string, start, end time.Time, keys []string) (map[string]VisitorAttrs, error) {
	out := map[string]VisitorAttrs{}
	rows, err := c.getDB().QueryContext(ctx, visitorAttributesQuery(), siteID, start, end, pq.Array(keys))
	if err != nil {
		return nil, fmt.Errorf("visitor attributes: %w", err)
	}
	defer rows.Close()

	for rows.Next() {
		var key string
		var a VisitorAttrs
		if err := rows.Scan(&key, &a.Country, &a.Region, &a.City, &a.DeviceType,
			&a.Browser, &a.OS, &a.Language, &a.ScreenResolution, &a.Timezone,
			&a.EntryPath, &a.Referrer); err != nil {
			return nil, fmt.Errorf("visitor attributes: scan: %w", err)
		}
		out[key] = a
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("visitor attributes: rows: %w", err)
	}
	return out, nil
}

// GetVisitorProfile returns the detail header for one key, or (nil, nil) when the key has
// no VISIBLE events in range — which the handler turns into a 404.
//
// "No visible events" deliberately conflates three cases: the key never existed, its
// events are outside the range, and every one of its sessions was convicted by Cerberus.
// A caller must not be able to tell those apart, or the 404/200 boundary becomes an
// oracle for "is this hash a real visitor on this site".
//
// Per-day state under CHVisitorsSurface (visitorProfileState), Postgres otherwise
// (getVisitorProfilePG, the key pushed into visitorScopeCTEsForKey() so a 30-day profile costs this
// one person's rows, not a full-site reconstruction).
func (c *Client) GetVisitorProfile(ctx context.Context, siteID, timezone, key string, start, end time.Time) (*VisitorProfile, error) {
	ctx, cancel := withTimeout(ctx, MediumQueryTimeout)
	defer cancel()

	return routeRead(ctx,
		func(ctx context.Context) (*VisitorProfile, error) {
			return c.getVisitorProfilePG(ctx, siteID, timezone, key, start, end)
		},
		func(ctx context.Context) (*VisitorProfile, error) {
			return c.visitorProfileState(ctx, siteID, timezone, key, start, end)
		})
}

// getVisitorProfilePG is GetVisitorProfile on Postgres alone: one row per visit of the sessions
// matching the key, aggregated per vkey. A visitor_id-matched session can carry a different vkey
// (two visitor ids in one session); the key's own group is returned, else the smallest vkey's —
// reduceVisitorProfile's rule, so the answer never depends on the plan.
func (c *Client) getVisitorProfilePG(ctx context.Context, siteID, timezone, key string, start, end time.Time) (*VisitorProfile, error) {
	query := `WITH ` + visitorScopeCTEsForKey() + `,
	visits AS (
		SELECT vkey,
			MIN(timestamp) AS started_at, MAX(timestamp) AS ended_at,
			COUNT(*) FILTER (WHERE event_name = 'pageview') AS pageviews,
			COUNT(*) FILTER (WHERE event_name <> 'pageview') AS events,
			` + VisitorVisitDurationExpr + ` AS duration,
			` + VisitorVisitSignalExpr + ` AS has_duration_signal
		FROM visit_marks
		GROUP BY vkey, session_id, visit_no
	)
	SELECT vkey,
		to_char(MAX(ended_at) AT TIME ZONE $4, 'YYYY-MM') AS vmonth,
		MIN(started_at) AS first_seen,
		MAX(ended_at) AS last_seen,
		SUM(pageviews) AS pageviews,
		SUM(events) AS events,
		COUNT(*) AS visits,
		AVG(duration) FILTER (WHERE has_duration_signal) AS avg_visit_seconds
	FROM visits
	GROUP BY vkey
	ORDER BY (vkey = $5) DESC, vkey COLLATE "C" ASC
	LIMIT 1`

	var p VisitorProfile
	err := c.getDB().QueryRowContext(ctx, query, siteID, start, end, timezone, key).Scan(
		&p.VisitorKey, &p.Month, &p.FirstSeen, &p.LastSeen,
		&p.Pageviews, &p.Events, &p.Visits, &p.AvgVisitSeconds,
	)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, nil
		}
		return nil, fmt.Errorf("visitor profile: %w", err)
	}
	return &p, nil
}

// ListVisitorVisits returns one page of a visitor's visits: the most RECENT page,
// read oldest → newest (§4.3, round-6 decision B, 10-09-2026).
//
// 🔴 THE TWO ORDERS ARE DIFFERENT ON PURPOSE — do not "simplify" this to a single
// ORDER BY. The inner query orders DESC to choose WHICH visits the page holds, so
// page 1 is still the most recent 20 and "page 2" still means older. The outer
// query then reads that page forwards in time, so the rows run in the same
// direction as the other two devices on the same screen: the month ribbon
// (left→right, day 1→31) and the expanded trail (ORDER BY timestamp ASC). Before
// this, a reader went down the trail forwards and up the visits list backwards.
//
// Plain ASC was the other candidate and was rejected: it makes page 1 the OLDEST
// 20, so a visitor with many visits opens on ancient history — and because the
// month ribbon is derived from the visits the PAGE is holding (visitsByDay in
// app/sites/[id]/visitors/[key]/page.tsx, not a second request), the ribbon would
// then show the oldest 20's days while the header says "Active now".
//
// COUNT(*) OVER () is evaluated before LIMIT, so wrapping the page in an outer
// SELECT leaves the pre-LIMIT total intact.
//
// Per-day state under CHVisitorsSurface (listVisitorVisitsState, through pageVisitRows), Postgres
// otherwise (listVisitorVisitsPG). Equal started_at are ordered by visit key (byte order) on both.
func (c *Client) ListVisitorVisits(ctx context.Context, siteID, timezone, key string, start, end time.Time, page, pageSize int) ([]VisitRow, int, error) {
	ctx, cancel := withTimeout(ctx, MediumQueryTimeout)
	defer cancel()

	type visitsPage struct {
		rows  []VisitRow
		total int
	}
	got, err := routeRead(ctx,
		func(ctx context.Context) (visitsPage, error) {
			rows, total, err := c.listVisitorVisitsPG(ctx, siteID, timezone, key, start, end, page, pageSize)
			return visitsPage{rows, total}, err
		},
		func(ctx context.Context) (visitsPage, error) {
			rows, total, err := c.listVisitorVisitsState(ctx, siteID, timezone, key, start, end, page, pageSize)
			return visitsPage{rows, total}, err
		})
	if err != nil {
		return nil, 0, err
	}
	return got.rows, got.total, nil
}

// listVisitorVisitsPG is ListVisitorVisits on Postgres alone: every visit of the sessions matching
// the key (the statement does not filter by vkey, as the state path's raw part does not), newest
// first for the page, then oldest first within it, with the total.
func (c *Client) listVisitorVisitsPG(ctx context.Context, siteID, timezone, key string, start, end time.Time, page, pageSize int) ([]VisitRow, int, error) {
	offset := (page - 1) * pageSize
	query := `WITH ` + visitorScopeCTEsForKey() + `,
	spans AS (
		SELECT session_id, visit_no,
			MIN(timestamp) AS started_at,
			MAX(timestamp) AS ended_at,
			COUNT(*) FILTER (WHERE event_name = 'pageview') AS pageviews,
			COUNT(*) FILTER (WHERE event_name <> 'pageview') AS events,
			` + VisitorVisitDurationExpr + ` AS duration,
			` + VisitorVisitSignalExpr + ` AS has_duration_signal
		FROM visit_marks GROUP BY session_id, visit_no
	),
	entry AS (
		SELECT DISTINCT ON (session_id, visit_no) session_id, visit_no, path AS entry_path, referrer
		FROM visit_marks WHERE event_name = 'pageview'
		ORDER BY session_id, visit_no, timestamp ASC, id ASC
	),
	exitp AS (
		SELECT DISTINCT ON (session_id, visit_no) session_id, visit_no, path AS exit_path
		FROM visit_marks WHERE event_name = 'pageview'
		ORDER BY session_id, visit_no, timestamp DESC, id DESC
	),
	visits AS (
		SELECT sp.session_id || ':' || sp.visit_no AS visit_key,
			sp.started_at, sp.ended_at,
			CASE WHEN sp.has_duration_signal THEN sp.duration ELSE NULL END AS duration_seconds,
			sp.pageviews, sp.events, en.entry_path, ex.exit_path, en.referrer
		FROM spans sp
		LEFT JOIN entry en USING (session_id, visit_no)
		LEFT JOIN exitp ex USING (session_id, visit_no)
	)
	SELECT * FROM (
		SELECT visit_key, started_at, ended_at, duration_seconds,
			pageviews, events, entry_path, exit_path, referrer,
			COUNT(*) OVER () AS total
		FROM visits
		ORDER BY started_at DESC, visit_key COLLATE "C" ASC
		LIMIT $6 OFFSET $7
	) page
	ORDER BY page.started_at ASC, page.visit_key COLLATE "C" ASC`

	rows, err := c.getDB().QueryContext(ctx, query, siteID, start, end, timezone, key, pageSize, offset)
	if err != nil {
		return nil, 0, fmt.Errorf("visitor visits: %w", err)
	}
	defer rows.Close()

	out := []VisitRow{}
	total := 0
	for rows.Next() {
		var v VisitRow
		if err := rows.Scan(&v.VisitKey, &v.StartedAt, &v.EndedAt, &v.DurationSeconds,
			&v.Pageviews, &v.Events, &v.EntryPath, &v.ExitPath, &v.Referrer, &total); err != nil {
			return nil, 0, fmt.Errorf("visitor visits: scan: %w", err)
		}
		out = append(out, v)
	}
	if err := rows.Err(); err != nil {
		return nil, 0, fmt.Errorf("visitor visits: rows: %w", err)
	}
	return out, total, nil
}

// VisitStepOrder is the trail's TOTAL order, and every place that orders one
// visit's steps must be spelled with it.
//
// 🔴 `ORDER BY timestamp ASC` ALONE IS NOT A TOTAL ORDER, and production proves
// it: measured 11-09-2026, there are **81** (session, timestamp) pairs holding two
// events at the same microsecond, and every single one is the same shape — a
// site's own `404` event and the pageview it fired on, both stamped in the same
// tick. `Timestamp: now` is assigned per request at ingest, so two concurrent
// POSTs can land inside one microsecond and Postgres stores microseconds.
//
// Two consequences, both observed on the same afternoon:
//
//  1. THE ORDER FLIPS. The same two rows came back `pageview, 404` from this
//     query and `404, pageview` from a plain SELECT over them. Which one wins
//     decides whether the trail nests the event under its page or renders an
//     ORPHAN row above it — "why is this page shown twice" (§6.3) arriving by a
//     different route, and unreproducible when somebody goes to look.
//  2. LIMIT/OFFSET OVER A NON-TOTAL ORDER MAY LOSE A ROW. Postgres is free to
//     return tied rows in either order per execution, so a visit with a tie at a
//     page boundary can serve one step twice or skip it. The trail pages at 200.
//
// A pageview sorts FIRST at an equal instant, because it is the row the other
// events hang under; `event_name` then makes the order total and reproducible.
// This is a tie-break, not a re-ordering: no pair with distinct timestamps moves.
//
// 🔴 D3 (02-10-2026 PULSE-224 review, spec §5.3): `event_name` does NOT finish the
// order for two events of the SAME name at the same instant — two pageviews tied on
// timestamp still tie on `(event_name <> 'pageview')` and on `event_name` itself, so
// without a further tie-break they are ordered by timestamp alone, exactly the shape
// this file's own header warns is not a total order. `id` is the final tie-break:
// strictly increasing, so it never ties with itself, and it never changes the
// documented pageview-before-404 rule above (that rule already resolves every tie
// between two DIFFERENT event names before `id` is ever consulted).
//
// ⚠️ It deliberately does NOT try to fix causal INVERSION — two events from one
// gesture whose timestamps differ by milliseconds because the two fetches raced
// (measured: `outbound_click` → `outbound_link` 310 times and the reverse 141
// times, same site, same code). That is the trail's narrative order and it lives
// in the frontend's groupTrail, where it can be tested as a pure function.
const VisitStepOrder = `timestamp ASC, (event_name <> 'pageview') ASC, event_name COLLATE "C" ASC, id ASC`

// visitStepWindowOrder is the prev_ts/next_ts LAG/LEAD window's own order — DELIBERATELY NOT
// VisitStepOrder. Found while adding D3's `id` tie-break (PULSE-224 review, spec §5.3):
// VisitMarksCTE's VisitNumberExpr (shared, dimension_rates.go) carries its OWN embedded window,
// `ORDER BY session_id, timestamp, id` — the running boundary count it computes only agrees with
// VisitBoundaryPredicate's "prev_ts IS NULL" check when prev_ts was computed over that SAME
// physical order. Giving this window VisitStepOrder's extra pageview-before-other-event tie-break
// let the two windows disagree on a tied pair's processing order (a same-timestamp 404+pageview
// could sort pageview-first for display but 404-first for the running count), which can make the
// LATER-processed row of the pair read a non-NULL prev_ts and get silently counted as a NEW
// visit — reproduced as a 3-step visit reporting only 2 once `id` made the two windows' tie
// resolution genuinely independent instead of coincidentally aligned. `next_ts` is carried for
// shape only; nothing downstream reads it (RowDwellExpr needs no neighbour — see
// ListVisitEvents' own comment on PageTimeExpr), so dropping the display tie-break from this
// window costs nothing. VisitStepOrder alone, on the FINAL select, still fully determines what
// the person sees; this window only has to agree with VisitNumberExpr's own order.
const visitStepWindowOrder = `s.timestamp ASC, s.id ASC`

// ListVisitEvents returns the ordered trail of one visit (§4.4).
//
// 🔴 The visitor key is part of the WHERE clause, not just the session id. visit_key is
// documented as opaque, but "opaque" is a client-side courtesy and not an access control:
// a caller who edits the session half of the token must not thereby read a different
// visitor's trail. Filtering on both means the worst an edited token can do is return
// nothing.
func (c *Client) ListVisitEvents(ctx context.Context, siteID, key, sessionID string, visitNo int, start, end time.Time, limit, offset int) ([]VisitEvent, int, error) {
	ctx, cancel := withTimeout(ctx, MediumQueryTimeout)
	defer cancel()

	// Routed (PULSE-306, the visit trail): VisitEventsCHSQL under CH_READ_VISITORS, the same
	// surface as the roster, the profile and the visit list.
	type eventsPage struct {
		rows  []VisitEvent
		total int
	}
	got, err := routeRead(ctx,
		func(ctx context.Context) (eventsPage, error) {
			rows, total, err := c.listVisitEventsPG(ctx, siteID, key, sessionID, visitNo, start, end, limit, offset)
			return eventsPage{rows, total}, err
		},
		func(ctx context.Context) (eventsPage, error) {
			arms := currentVisitorCHArms()
			if arms == nil || arms.VisitEvents == nil {
				return eventsPage{}, errVisitorCHUnconfigured
			}
			chRows, total, err := arms.VisitEvents(ctx, siteID, key, sessionID, visitNo, start, end, limit, offset)
			if err != nil {
				return eventsPage{}, err
			}
			return eventsPage{visitEventsFromCH(chRows), total}, nil
		})
	if err != nil {
		return nil, 0, err
	}
	return got.rows, got.total, nil
}

// visitEventsFromCH maps ClickHouse trail rows to VisitEvent exactly as listVisitEventsPG's scan
// does: Type from event_name, Properties through decodeProperties (the same jsonb text), and an
// empty, non-nil slice for an empty page (the Postgres path returns []VisitEvent{}).
func visitEventsFromCH(rows []VisitEventCHRow) []VisitEvent {
	out := make([]VisitEvent, 0, len(rows))
	for _, r := range rows {
		path := r.Path
		e := VisitEvent{Timestamp: r.Timestamp, EventName: r.EventName, Path: &path, Duration: r.Duration, Type: "custom"}
		if r.EventName == "pageview" {
			e.Type = "pageview"
		}
		if r.Properties != nil {
			e.Properties = decodeProperties([]byte(*r.Properties))
		}
		if r.ScrollDepth != nil {
			sd := int(*r.ScrollDepth)
			e.ScrollDepth = &sd
		}
		out = append(out, e)
	}
	return out
}

// listVisitEventsPG is ListVisitEvents on Postgres alone.
func (c *Client) listVisitEventsPG(ctx context.Context, siteID, key, sessionID string, visitNo int, start, end time.Time, limit, offset int) ([]VisitEvent, int, error) {
	query := `
	WITH scoped AS (
		SELECT e.id, e.session_id, e.visitor_id, e.timestamp, e.event_name, e.path,
			e.properties, e.duration, e.visible_duration, e.engaged_duration, e.scroll_depth
		FROM events e
		WHERE e.site_id = $1 AND e.excluded = false AND e.cerberus_verdict_id IS NULL` + HeldSessionsExcludedPG("e.") + `
			AND e.session_id = $2
			AND e.timestamp >= $4 AND e.timestamp <= $5
	),
	session_keys AS (
		SELECT session_id, COALESCE(MIN(visitor_id), session_id) AS vkey
		FROM scoped GROUP BY session_id
	),
	ordered_events AS (
		SELECT s.*, k.vkey,
			LAG(s.timestamp) OVER (PARTITION BY s.session_id ORDER BY ` + visitStepWindowOrder + `) AS prev_ts,
			LEAD(s.timestamp) OVER (PARTITION BY s.session_id ORDER BY ` + visitStepWindowOrder + `) AS next_ts
		FROM scoped s JOIN session_keys k USING (session_id)
		WHERE k.vkey = $3
	),
	` + VisitMarksCTE + `
	-- 🔴 The dwell shown against each step is the ROW's own measured time
	-- (RowDwellExpr), never the raw duration column. That column is wall-clock since
	-- load: before 04-09-2026 this SELECT took it verbatim, so a page a sleeping laptop
	-- had open rendered as "4h 47m" in the trail while the dashboard reported six
	-- seconds for the same visit. One metric, one definition (F16).
	--
	-- RowDwellExpr and not PageTimeExpr, on purpose. PageTimeExpr ceilings a page at the
	-- gap to the NEXT one, and this CTE carries custom events as well as pageviews, so its
	-- next_ts is the next EVENT — a goal fired mid-read would cut the page short. A row's
	-- own beacon needs no neighbour.
	SELECT timestamp, event_name, path, properties, ` + RowDwellExpr + ` AS duration, scroll_depth,
		COUNT(*) OVER () AS total
	FROM visit_marks
	WHERE visit_no = $6
	ORDER BY ` + VisitStepOrder + `
	LIMIT $7 OFFSET $8`

	rows, err := c.getDB().QueryContext(ctx, query, siteID, sessionID, key, start, end, visitNo, limit, offset)
	if err != nil {
		return nil, 0, fmt.Errorf("visit events: %w", err)
	}
	defer rows.Close()

	out := []VisitEvent{}
	total := 0
	for rows.Next() {
		var e VisitEvent
		var props []byte
		if err := rows.Scan(&e.Timestamp, &e.EventName, &e.Path, &props, &e.Duration, &e.ScrollDepth, &total); err != nil {
			return nil, 0, fmt.Errorf("visit events: scan: %w", err)
		}
		e.Type = "custom"
		if e.EventName == "pageview" {
			e.Type = "pageview"
		}
		e.Properties = decodeProperties(props)
		out = append(out, e)
	}
	if err := rows.Err(); err != nil {
		return nil, 0, fmt.Errorf("visit events: rows: %w", err)
	}
	return out, total, nil
}

// ActiveVisitorKeys maps the currently-active SESSIONS (from the realtime tracker) onto
// visitor keys, so the roster can put a live dot on a row and the header can count
// "N on the site now" at visitor grain rather than session grain.
//
// It is one bounded query rather than per-row work, and the lookback here is deliberately
// wider than the tracker's five-minute window so a session whose last event landed just
// before the boundary still resolves to its visitor.
func (c *Client) ActiveVisitorKeys(ctx context.Context, siteID string, sessionIDs []string, now time.Time) (map[string]bool, error) {
	out := map[string]bool{}
	if len(sessionIDs) == 0 {
		return out, nil
	}

	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()

	since := now.Add(-30 * time.Minute)
	// 🔑 "Small" stopped being true on the busiest site: thousands of concurrently active sessions
	// made this a 6-7 s statement on every Visitors page load (06-10-2026 traces). Under the
	// visitors surface it reads the CDC mirror; any ClickHouse error serves this Postgres statement.
	keys, err := routeRead(ctx,
		func(ctx context.Context) ([]string, error) {
			rows, err := c.getDB().QueryContext(ctx, `
		SELECT DISTINCT COALESCE(MIN(visitor_id), session_id) AS vkey
		FROM events
		WHERE site_id = $1 AND excluded = false AND cerberus_verdict_id IS NULL`+HeldSessionsExcludedPG("events.")+`
			AND session_id = ANY($2::text[])
			AND timestamp >= $3
		GROUP BY session_id`, siteID, pq.Array(sessionIDs), since)
			if err != nil {
				return nil, err
			}
			defer rows.Close()
			var keys []string
			for rows.Next() {
				var key string
				if err := rows.Scan(&key); err != nil {
					return nil, fmt.Errorf("scan: %w", err)
				}
				keys = append(keys, key)
			}
			return keys, rows.Err()
		},
		func(ctx context.Context) ([]string, error) {
			arms := currentVisitorCHArms()
			if arms == nil || arms.ActiveKeys == nil {
				return nil, errVisitorCHUnconfigured
			}
			return arms.ActiveKeys(ctx, siteID, sessionIDs, since)
		})
	if err != nil {
		return nil, fmt.Errorf("active visitor keys: %w", err)
	}
	for _, k := range keys {
		out[k] = true
	}
	return out, nil
}

// decodeProperties renders a custom event's JSONB payload as text values.
//
// It deliberately does NOT use JSONBMap. JSONBMap is map[string]string, so its Scan
// FAILS on a payload containing a number, a boolean, or a nested object — and a failing
// Scan does not skip one chip, it 500s the whole timeline. Production has only string
// values today (measured 30-08-2026: 19 distinct keys across six sites, every value a
// string, max 3 keys and 297 bytes per row), but "today" is not a contract for data a
// customer's own site authors.
//
// So: decode to raw JSON per key, unquote strings, and render anything else as its
// compact JSON text. A malformed blob yields no properties rather than an error — the
// trail is still true, it just has nothing to say about that event's payload.
func decodeProperties(raw []byte) map[string]string {
	if len(raw) == 0 {
		return nil
	}
	var m map[string]json.RawMessage
	if err := json.Unmarshal(raw, &m); err != nil || len(m) == 0 {
		return nil
	}
	out := make(map[string]string, len(m))
	for k, v := range m {
		raw := strings.TrimSpace(string(v))
		// 🔴 JSON null is checked FIRST and rendered as the text "null", because
		// json.Unmarshal into a string SUCCEEDS on null and leaves the string empty —
		// so the obvious ordering silently turns `{"ref":null}` into an empty-string
		// value, which the client cannot tell from a genuinely empty property. That is
		// a sentinel standing in for absent, and the house rule is that absent says so.
		if raw == "null" {
			out[k] = "null"
			continue
		}
		var s string
		if err := json.Unmarshal(v, &s); err == nil {
			out[k] = s
			continue
		}
		out[k] = raw
	}
	return out
}
