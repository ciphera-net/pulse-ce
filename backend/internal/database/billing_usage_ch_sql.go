package database

import "time"

// OrgPageviewUsageClickHouseSQL is the billing_usage surface's exact-count ClickHouse statement
// (PULSE-236 Track H). It lives here, not in internal/analytics/chdash, following the same split
// chdash's own package doc comment states for the dashboard build: "this package owns NO SQL ...
// of its own" for business-specific SQL (surface predicates belong beside the Postgres leaf they
// mirror); chdash's own package owns only generic, predicate-free plumbing (its
// estimateRowCountQuery is the one exception, and that is exactly the distinction: no `excluded`,
// no `cerberus_verdict_id`, no `event_name` — a pure capacity bound, not a business answer).
//
// Every clause here is the SAME clause GetOrgPageviewUsage's own Postgres query uses
// (internal/database/billing.go), in the same order, over the SAME half-open window
// (`timestamp >= start AND timestamp < end` — never `<=`, which the dashboard's single-pass
// statement uses for a different reason: an inclusive end chosen per-request from a resolved
// calendar day, not a caller-supplied exclusive boundary like a billing period):
//
//   - `FINAL`: dedupe the ReplacingMergeTree to each (site_id, timestamp, id)'s latest CDC
//     version — a Cerberus verdict or an `excluded` flip after page-rule reprocessing must be
//     seen on its newest state, never an earlier physical version still sitting in an unmerged
//     part.
//   - `_deleted = 0`: drop a tombstoned row (an erasure, a retention purge, a quarantine move) —
//     defensive alongside FINAL, same as the dashboard statement's identical clause (see
//     chread_equivalence_harness_test.go's own "deleted_equals_zero" subtest: FINAL's own
//     is_deleted engine parameter already elides it, this is belt-and-suspenders, not redundant
//     to remove).
//   - `excluded = false`: a customer's own page-rule exclusions (test traffic, staging paths) are
//     hidden from every dashboard and must never be billed — GetOrgPageviewUsage's own doc
//     comment states the customer-facing consequence directly.
//   - `cerberus_verdict_id IS NULL`: a convicted event must never be billed, and a RELEASED
//     conviction (ClearConviction) must come back onto this count the moment it comes back onto
//     every other read path — there is no separate "billing already charged for this" ledger.
//   - No `event_name` filter (since 07-11-2026, ruling D20): every event counts, pageviews, custom events,
//     outbound links, downloads, 404s and the interactions add-on's events alike. Time on page and scroll depth
//     travel in the engagement beacon, which updates an existing row and never adds one, so they never count. (The
//     "Pageview" in this function's name and its callers' is from before that ruling.)
//   - `site_id IN {site_ids:Array(UUID)}`: the org's current site roster, read live from Postgres
//     by the caller (ListAllSiteIDsByOrganizationID) — INCLUDING a soft-deleted site still inside
//     its grace window, matching the Postgres leaf's own `site_id = ANY(...)` filter exactly
//     (both now call the same ListAllSiteIDsByOrganizationID — that function's own doc comment
//     has the full reasoning). An empty siteIDs slice is handled by the CALLER
//     (chdash.Client.GetOrgPageviewUsageCH) before this statement is ever built: ClickHouse's own
//     `IN ()` on an empty Array(UUID) parameter is valid SQL and correctly answers 0, but the
//     caller short-circuits anyway to avoid sending a round trip for an org with no sites.
//
// No filter/chfilter involvement: billing usage has no filter concept on either engine — the
// Postgres leaf's own signature (orgID, start, end) takes none, so there is nothing for
// chfilter.Compile to compile here.
func OrgPageviewUsageClickHouseSQL() string {
	return `
	SELECT count() FROM pulse.events FINAL` + orgBilledEventsWhereCH()
}

// orgBilledEventsWhereCH is the WHERE of every count of a team's billed events: the usage meter's one window above,
// and the month-by-month history below. One text, so an operator's history can never count different events from
// the meter that billed them. Rendered per call: the held-session clauses follow CERBERUS_HOLDS_VISIBILITY.
func orgBilledEventsWhereCH() string {
	return `
	WHERE site_id IN {site_ids:Array(UUID)}
	  AND _deleted = 0
	  AND excluded = false
	 ` + MarkedRowsExcludedCH("") + HeldSessionsExcludedCH("", HoldsScopeSiteIDs) + `
	  AND timestamp >= {start:DateTime64(6)}
	  AND timestamp < {end:DateTime64(6)}
`
}

// OrgEventsByMonthClickHouseSQL is a team's billed events per calendar month (UTC) over [start, end): Warden's events
// history (GET /internal/admin/orgs/:id/usage/history, 28-11-2026). The usage meter's own clauses
// (orgBilledEventsWhereCH), grouped by the month's first day. A month with no events has no row; the caller zero-fills.
// The month is UTC because every unanchored team's billing window is the UTC calendar month (billing.UsageWindow), so
// the current month's figure is the meter's own wherever the team is not paying from a payment date.
func OrgEventsByMonthClickHouseSQL() string {
	return `
	SELECT toStartOfMonth(timestamp, 'UTC') AS month_start, count() AS n FROM pulse.events FINAL` + orgBilledEventsWhereCH() + `	GROUP BY month_start
	ORDER BY month_start
`
}

// SiteEventsClickHouseSQL is each listed site's billed events over [start, end): Warden's Sites page (GET
// /internal/admin/sites, 30-11-2026), over the current UTC calendar month. The usage meter's own clauses
// (orgBilledEventsWhereCH), grouped by site instead of summed, so the sites of one team add up to the meter's count of
// that team for the same window. A site with no billed event in the window has no row; the caller reads that as 0.
// 🔴 The id's alias is `site`, never `site_id`: ClickHouse applies a SELECT alias in WHERE too, and `toString(site_id)
// AS site_id` would turn the meter's `site_id IN {site_ids:Array(UUID)}` into a String compared with UUIDs, which
// matches nothing and raises no error (SiteActiveHoursClickHouseSQL, measured 12-11-2026).
func SiteEventsClickHouseSQL() string {
	return `
	SELECT toString(site_id) AS site, count() AS n FROM pulse.events FINAL` + orgBilledEventsWhereCH() + `	GROUP BY site_id
`
}

// OrgMonthEvents is one calendar month of a team's billed events: the month's first day (00:00 UTC) and the count.
type OrgMonthEvents struct {
	Month  time.Time
	Events int64
}
