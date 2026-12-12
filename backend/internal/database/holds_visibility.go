package database

import (
	"sync/atomic"

	"github.com/ciphera/pulse-backend/internal/metrics"
)

// ─── Analytics visibility by the held set (Phase 3 read switch) ─────────────────────────────────
//
// Design: an internal note §1.3, §6, §6.1. A
// convicted session is hidden WHOLE: every analytics read, on both engines, drops every row of a
// session that has a hold (cerberus_session_holds in Postgres, pulse.conviction_holds in
// ClickHouse), not only the rows a writer marked. Before the switch a held session's unmarked rows —
// in production all of them pageviews that arrived after the conviction's last marked row — stayed
// visible until a re-fire adopted them.
//
// The per-row `cerberus_verdict_id IS NULL` stood in every statement beside the anti-join until Phase 4
// §4A.15. Under invariant H (a hold exists ⇔ the session has a marked row) it removed nothing the
// anti-join had not already removed. After the ingest cut a conviction marks no row (the hold is the
// conviction) and, from §4A.15, a release unmarks none, so on ClickHouse the column half is gone: it
// renders only under CERBERUS_HOLDS_VISIBILITY=off (MarkedRowsExcludedCH), which the cut refuses. The
// Postgres leaves keep it: they are the oracles of the equivalence harness and staging's only engine,
// where no hold is written.
//
// One fragment per engine, and every visibility read composes it — never a hand-written copy:
//
//   - ClickHouse: (site_id, session_id) NOT IN (SELECT site_id, session_id FROM
//     pulse.conviction_holds FINAL WHERE _deleted = 0 AND site_id <scope>). The holds table is
//     ordered by (site_id, session_id), so the scope reads only the queried sites' granules; the set
//     is built once per statement. events.session_id is a non-Nullable String and the holds key is
//     NOT NULL, so NOT IN has no NULL to turn into "unknown".
//   - Postgres: NOT EXISTS (SELECT 1 FROM cerberus_session_holds held WHERE held.site_id = …
//     AND held.session_id = …), an anti-join on the table's primary key. The Postgres leaves carry
//     it so the equivalence harness compares like with like (they are the ClickHouse statements'
//     oracles, and the nightly drift check's live count).
//
// TestEveryVisibilityReadExcludesHeldSessions (holds_visibility_guard_test.go) enumerates the
// statements instead of trusting this list: a SQL literal that carries `cerberus_verdict_id IS NULL`
// must compose the fragment in the same Go statement, once per occurrence, or say in the SQL why not
// (`holds-visibility-exempt: <reason>` — detectors, writers, attribution readers).
//
// 🔑 CERBERUS_HOLDS_VISIBILITY is the rollback lever, not a staging step. Unset (the default) and
// "on" hide held sessions; "off" renders every statement byte for byte as it was before the switch
// (TestHoldsVisibilityOffRendersThePreSwitchStatements). It is process-wide and applied by NewClient
// from config, so the server, pulse-daystate and every cmd/ tool that builds a Client honour the same
// variable. Because the day-state build SQL depends on it, daystate.DefHash moves with it: a flip in
// either direction makes every built day ineligible until pulse-daystate has rebuilt it under the
// same mode (raw builds serve meanwhile), so per-day state can never serve the other mode's numbers.
// Set it on the server, pulse-daystate AND the drift CronJob together; any one left behind is a
// DefHash mismatch (every multi-day read raw) or a drift report, never a silently wrong number.

// holdsVisibilityOff is inverted so the zero value is the default (on): a test that builds a
// config.Config literal and calls NewClient gets the production default, not the rollback state.
var holdsVisibilityOff atomic.Bool

func init() { metrics.HoldsVisibilityOn.Set(1) }

// SetHoldsVisibility sets the process-wide mode. NewClient applies config's
// CERBERUS_HOLDS_VISIBILITY; tests set it directly and restore it (never from a parallel test).
func SetHoldsVisibility(on bool) {
	holdsVisibilityOff.Store(!on)
	if on {
		metrics.HoldsVisibilityOn.Set(1)
	} else {
		metrics.HoldsVisibilityOn.Set(0)
	}
}

// HoldsVisibility reports whether analytics reads hide held sessions (the default).
func HoldsVisibility() bool { return !holdsVisibilityOff.Load() }

// Scopes for HeldSessionsExcludedCH: the holds side's site predicate, spelled with the statement's
// own site parameter so the set holds only the sites the statement reads.
const (
	HoldsScopeSite    = "= {site_id:UUID}"
	HoldsScopeSiteIDs = "IN {site_ids:Array(UUID)}"
	HoldsScopeRS      = "IN {rs:Array(UUID)}"
)

// HeldSessionsExcludedCH returns ` AND (<q>site_id, <q>session_id) NOT IN (…held set…)`, or "" when
// CERBERUS_HOLDS_VISIBILITY=off. q qualifies the outer row's columns ("" or "p."); scope is one of the
// HoldsScope* constants (or another `= {…:UUID}` / `IN {…:Array(UUID)}` predicate on the statement's
// own parameters). Compose it in the same Go statement as the literal it follows.
func HeldSessionsExcludedCH(q, scope string) string {
	if !HoldsVisibility() {
		return ""
	}
	return " AND (" + q + "site_id, " + q + "session_id) NOT IN (SELECT site_id, session_id FROM pulse.conviction_holds FINAL WHERE _deleted = 0 AND site_id " + scope + ")"
}

// MarkedRowsExcludedCH returns ` AND <q>cerberus_verdict_id IS NULL` under CERBERUS_HOLDS_VISIBILITY=off,
// and "" otherwise: on ClickHouse the held set is the only conviction record a read filters on (Phase 4
// §4A.15). The per-row mark stood beside the anti-join until then; under invariant H it removed nothing
// more, and after the ingest cut it stopped being true, because a conviction no longer marks rows —
// the hold is the conviction (conviction_cut.go) — so a mark left on a row from before the cut would
// keep a released session hidden for good. Off still renders the pre-switch statement byte for byte
// (the per-row filter alone), which is what the rollback lever means; off is refused under the cut.
// Compose it immediately before HeldSessionsExcludedCH with the same qualifier (the guard pairs them).
func MarkedRowsExcludedCH(q string) string {
	if HoldsVisibility() {
		return ""
	}
	return " AND " + q + "cerberus_verdict_id IS NULL"
}

// HeldSessionCH is the boolean "the row's session is held": `((<q>site_id, <q>session_id) IN (SELECT …
// FROM pulse.conviction_holds FINAL WHERE _deleted = 0 [AND site_id <scope>]))` (scope "" reads every
// site's holds). It is the Cerberus readers' conviction test on ClickHouse (Phase 4 §4A.15: detectors,
// the seed, the reconciliation's anchor, the console, the blocked-traffic numbers), in place of the
// per-row mark, which no conviction writes after the ingest cut. Unlike HeldSessionsExcludedCH it does
// not follow CERBERUS_HOLDS_VISIBILITY: that lever governs analytics visibility, and a detector that
// stopped seeing convictions would re-convict every session it already convicted.
func HeldSessionCH(q, scope string) string {
	where := "_deleted = 0"
	if scope != "" {
		where += " AND site_id " + scope
	}
	// The outer parentheses make it one operand: `NOT (a, b) IN (…)` parses as not(a, b) IN (…).
	return "((" + q + "site_id, " + q + "session_id) IN (SELECT site_id, session_id FROM pulse.conviction_holds FINAL WHERE " + where + "))"
}

// HeldSessionsExcludedPG returns ` AND NOT EXISTS (…held…)` for the row qualified by q ("e." or
// "events." — always qualified: inside the subquery an unqualified site_id would name the holds
// table's own column), or "" when CERBERUS_HOLDS_VISIBILITY=off.
func HeldSessionsExcludedPG(q string) string {
	if !HoldsVisibility() {
		return ""
	}
	return " AND NOT EXISTS (SELECT 1 FROM cerberus_session_holds held WHERE held.site_id = " + q + "site_id AND held.session_id = " + q + "session_id)"
}
