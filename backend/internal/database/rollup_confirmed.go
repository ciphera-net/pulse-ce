package database

import (
	"context"
	"time"

	"github.com/lib/pq"
)

// ─── The shared "confirmed day" gate (PULSE-182 lane contract, integration) ────────────────────
//
// rollup_state(site_id, date, kind) is ONE table shared by every registered rollup kind (migration
// 207's own header comment). Every reader that serves a closed day from a rollup table — F's
// readFunnelStatsMerged (kind 'funnels') today; R's resolveRollupDispatch (kind 'dashboard') and
// V's visitRollupArms (kind 'visits') until the dashboard and visits rollups were retired
// (PUL-17 Phase 2, 10/11-10-2026) — must answer the SAME question about that day before trusting it: "has the writer ever finished a complete pass
// for this (site, date, kind)". This file is the ONE place that question is answered, so the
// readers cannot drift into different ideas of "confirmed" (F's own pre-integration
// funnelRollupConfirmedDates, replaced by this file, had already drifted once — see its own doc
// history below).

// Kind literal values written into rollup_state.kind — mirrors internal/aggregator's RollupKind
// consts (RollupKindFunnels) byte for byte. internal/database cannot import
// internal/aggregator (aggregator already imports database — a cycle), so these are this package's
// own copy of the same literals, not a shared type. Kept as untyped string constants rather than a
// named type so every existing call site that already passes a bare string keeps compiling.
const (
	rollupKindFunnels = "funnels"
)

// rollupConfirmedDays is the ONE shared gate every rollup reader calls. A closed day is safe to
// serve from that KIND's own rollup table(s) only if rollup_state carries a row for
// (site_id, date, kind) with a write that landed AT OR AFTER that day's own site-local end.
//
// 🔴 L5 (disk-saturation audit 04-10-2026 §3/§5/§6 D2) corrects this gate's own earlier framing:
// `computed_at IS NOT NULL` alone used to be enough, i.e. "has a writer EVER finished this day."
// That let the LAST write made BEFORE a day closed stand in for the day forever: at site-local
// midnight, the day the writer was mid-rewriting (the rollup writer's own today-throttle,
// rollup_writer.go, can hold a write for up to ~42 minutes on the busiest site) carried a
// computed_at from minutes — or, starved, HOURS (measured: 3h47m and 7h54m) — before close, and
// this gate called that confirmed. `loc` is the SITE's own timezone — the same *time.Location
// every caller already resolved for its own range — so the boundary below is computed the exact
// way localDayStart/siteLocation compute every other site-local day boundary in this codebase:
// never a bare `date + 24h`, which is wrong on a DST transition day (25 or 23 wall-clock hours).
//
// 🔑 A DIRTY day (dirty_since set) still counts as confirmed, deliberately — unchanged by L5,
// this is NOT merely "whatever the gate query happens to return," it is a decision every caller
// depends on: the writer has already computed a COMPLETE aggregate for that day, AT OR AFTER its
// close, at least once, and dirty_since only means it is some number of minutes stale after a
// retroactive edit (a conviction, a restore, a page-rule reprocess) — the dirty-tier due list
// (rollup_writer.go) will rewrite it on its own schedule, same as any other registered kind.
// Refusing a merely-dirty day here would push a WHOLE site's history onto the slow raw path the
// instant a single page-rule edit marks every historical day dirty at once (MarkRollupsDirtyForRange
// has no day cap, by design, because a page-rule edit legitimately changes how every historical
// day groups its paths) — correct in the narrowest possible sense ("never serve a day that is not
// the newest computable version of itself"), but a availability regression for zero correctness
// benefit: the stored aggregate IS a complete, correct answer for that day, just not necessarily
// including the last few minutes of a retroactive correction nobody asked this request to reflect
// instantly. So this checks ONLY "has a writer finished this day AT OR AFTER its own close" —
// never "is it the newest possible write."
//
// Returns the SET of dates (from the input) that ARE confirmed. Any input date absent from the
// result is NOT confirmed — no row at all (never written, or a backfill that has not reached it
// yet), a row whose only write(s) predate the day's own end (a day mid-rewrite, or starved — the
// exact window L5 exists to stop this gate from calling exact), or a row whose computed_at is
// still NULL (this codebase's writer never actually commits such a row — finishRollupWrite's
// compare-and-clear runs inside the SAME transaction as the write — but a reader checks rather
// than assumes, since "the writer currently has no code path that produces this" is a fact about
// today's writer, not a guarantee the schema enforces).
//
// An empty `dates` is a deliberate no-op: zero dates requested, zero confirmed, NO query sent —
// every caller's own "nothing to check" case (an entirely-today request, an empty site) stays a
// pure Go branch with no round trip.
//
// Query failure is returned to the caller, never swallowed here: per the lane contract, "a
// failure of the gate query itself must fall back to the raw path for the whole request (logged,
// not an error)" — logging and the fallback are each caller's own job (what "the whole request"
// means is each caller's: F's readFunnelStatsMerged treats every closed date as unconfirmed on
// error), this function
// only reports the failure so they can. A `dates` entry this function itself cannot parse against
// `loc` (never happens for a caller building "2006-01-02" dates, but checked rather than assumed) is returned as an error under the same fail-open contract.
func (c *Client) rollupConfirmedDays(ctx context.Context, siteID, kind string, dates []string, loc *time.Location) (map[string]bool, error) {
	return c.rollupConfirmedDaysSince(ctx, siteID, kind, dates, loc, time.Time{})
}

// funnelRollupConfirmedDays is rollupConfirmedDays for ONE saved funnel: a closed day is served
// from funnel_daily for it only if the day's write also landed at or after the funnel's
// definition_changed_at (migration 239). rollup_state confirms a SITE-day for every funnel at once,
// so without this floor a funnel created after a day was written read that day as 0 (it has no
// row), and a funnel whose steps changed read the old steps' numbers, until the day happened to be
// rewritten. A day under the floor is not confirmed for this funnel and is computed live, on
// whichever engine the live scans use — never a stored day that predates the definition. The writer
// gets there: its definition tier (PUL-97, rollup_writer.go's source (c)) finds the days stamped
// before a definition and rewrites each for the changed funnels alone, stamping computed_at after the
// change; inside the 3-day window its ordinary passes do (writeFunnelsDay keeps a day dirty if its
// stamp would still be earlier, the one race where it could be).
func (c *Client) funnelRollupConfirmedDays(ctx context.Context, siteID string, funnel *Funnel, dates []string, loc *time.Location) (map[string]bool, error) {
	return c.rollupConfirmedDaysSince(ctx, siteID, rollupKindFunnels, dates, loc, funnel.DefinitionChangedAt)
}

// rollupConfirmedDaysSince is the shared gate with an optional floor: since non-zero also requires
// the write to have landed at or after since.
func (c *Client) rollupConfirmedDaysSince(ctx context.Context, siteID, kind string, dates []string, loc *time.Location, since time.Time) (map[string]bool, error) {
	out := make(map[string]bool, len(dates))
	if len(dates) == 0 {
		return out, nil
	}

	// Each date's site-local day END, as RFC3339Nano UTC text — NOT a []time.Time passed
	// through pq.Array: GenericArray's element serializer does not quote a bare time.Time, which
	// would emit an unquoted timestamp containing a space into the array literal and corrupt it.
	// markConvictionDirtyRollups (rollup_writer.go) hit this exact trap first; this mirrors its
	// fix — text in, cast in SQL — rather than reintroducing it.
	dayEnds := make([]string, len(dates))
	for i, d := range dates {
		day, err := time.ParseInLocation("2006-01-02", d, loc)
		if err != nil {
			return nil, err
		}
		dayEnds[i] = day.AddDate(0, 0, 1).UTC().Format(time.RFC3339Nano)
	}

	const q = `
		WITH incoming (date, day_end) AS (
			SELECT unnest($3::date[]), unnest($4::text[])::timestamptz
		)
		SELECT rs.date FROM rollup_state rs
		JOIN incoming i ON i.date = rs.date
		 WHERE rs.site_id = $1 AND rs.kind = $2 AND rs.computed_at >= i.day_end
		   AND ($5::timestamptz IS NULL OR rs.computed_at >= $5::timestamptz)`
	var floor any
	if !since.IsZero() {
		floor = since.UTC().Format(time.RFC3339Nano)
	}
	rows, err := c.getDB().QueryContext(ctx, q, siteID, kind, pq.Array(dates), pq.Array(dayEnds), floor)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	for rows.Next() {
		var d time.Time
		if err := rows.Scan(&d); err != nil {
			return nil, err
		}
		out[d.Format("2006-01-02")] = true
	}
	return out, rows.Err()
}
