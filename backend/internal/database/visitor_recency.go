package database

import (
	"context"
	"fmt"
	"time"

	"github.com/lib/pq"
)

// * PULSE-182 Lane V (round 3) — the exact recency walk behind ListVisitors' two most-used sorts:
// * `last_seen desc` (the page's DEFAULT, and the ONLY sort the presence field ever asks for,
// * pageSize 100) and `first_seen asc`.
// *
// * THE FLOOR IT AVOIDS: a full-range aggregate groups EVERY (vkey, vmonth) in the requested range
// * before ORDER BY/LIMIT can even run — millions of groups on a file host, because the group
// * cardinality IS the row cardinality there.
// *
// * THE WALK exploits a fact an index cannot express: `last_seen` is a MAX over time, and a MAX is
// * DECIDABLE the first time you see it if you walk the range in reverse-chronological segments —
// * the newest segment any given visitor appears in is, by construction, the one holding the
// * global maximum, because no segment processed afterwards (older) can hold a later timestamp.
// * (`first_seen` is the mirror: a MIN, decided by the first sighting walking FORWARD in time.) So
// * the walk stops the moment it has collected enough DISTINCT, never-before-seen visitors to fill
// * the requested page, and only those keys' whole-range rows are aggregated.
// *
// * Per-day state walks served days and raw ranges as segments (visitors_state.go's
// * visitorStateSegments). The Postgres path, since the visit_rollup day segments were retired with
// * their table (09/10-10-2026), walks ONE segment — the whole range, raw — which is the same walk
// * with nothing to skip: correct, and as dear as the range is wide. Production reads state.
// *
// * `last_seen asc` and `first_seen desc` do NOT get this treatment — each would require knowing a
// * visitor's TRUE extremum before deciding whether to stop, which only a full scan can answer — so
// * ListVisitors runs the full-range aggregate for those two orderings and for every count-based
// * sort (`visits`, `pageviews`, `events`) on both engines.

// recencyCandidate is one (vkey, extremum) pair surfaced by a single segment of the walk.
// `extremum` is that segment's own MAX(last event) (last_seen walk) or MIN(first event)
// (first_seen walk) — enough to order candidates WITHIN and ACROSS segments; the visitor's real
// whole-range first_seen/last_seen/pageviews/events/visits are fetched afterwards, by key, only for
// the handful of candidates that make the final page.
type recencyCandidate struct {
	vkey     string
	extremum time.Time
}

// recencySegment is one newest-or-oldest-ordered slice of the request the walk visits in turn.
// `fetch` returns up to `limit` (vkey, extremum) pairs already in this segment's own correct
// order; a result shorter than `limit` means the segment is EXHAUSTED (every candidate it has was
// returned), which is how the walk knows to move on rather than re-querying the same segment with
// a larger limit forever.
type recencySegment struct {
	fetch func(ctx context.Context, limit int) ([]recencyCandidate, error)
}

// rawRangeSegment fetches [start, end]'s (vkey, extremum) pairs directly from raw events — the
// lightest shape that answers it (no visit-numbering machinery): MIN/MAX(timestamp) per session,
// re-grouped to vkey. `desc` true = last_seen walk (MAX DESC); false = first_seen walk (MIN ASC).
// Both order ties `vkey ASC`, matching every other reader on this surface. Its ClickHouse twin is
// database.VisitorLiveRecencyCHSQL, per-day state's raw segment.
func (c *Client) rawRangeSegment(siteID string, start, end time.Time, desc bool) recencySegment {
	extremumExpr, dir := "MIN(sess_first)", "ASC"
	if desc {
		extremumExpr, dir = "MAX(sess_last)", "DESC"
	}
	query := fmt.Sprintf(`
		WITH scoped AS (
			SELECT e.session_id, e.visitor_id, e.timestamp
			FROM events e
			WHERE e.site_id = $1 AND e.excluded = false AND e.cerberus_verdict_id IS NULL`+HeldSessionsExcludedPG("e.")+`
				AND e.timestamp >= $2 AND e.timestamp <= $3
		),
		session_keys AS (
			SELECT session_id, COALESCE(MIN(visitor_id), session_id) AS vkey,
				MIN(timestamp) AS sess_first, MAX(timestamp) AS sess_last
			FROM scoped GROUP BY session_id
		)
		SELECT vkey, %s AS extremum
		FROM session_keys
		GROUP BY vkey
		ORDER BY extremum %s, vkey ASC
		LIMIT $4`, extremumExpr, dir)

	return recencySegment{fetch: func(ctx context.Context, limit int) ([]recencyCandidate, error) {
		rows, err := c.getDB().QueryContext(ctx, query, siteID, start, end, limit)
		if err != nil {
			return nil, fmt.Errorf("raw range %s..%s: %w", start, end, err)
		}
		defer rows.Close()
		return scanRecencyCandidates(rows)
	}}
}

func scanRecencyCandidates(rows interface {
	Next() bool
	Scan(...any) error
	Err() error
}) ([]recencyCandidate, error) {
	var out []recencyCandidate
	for rows.Next() {
		var c recencyCandidate
		if err := rows.Scan(&c.vkey, &c.extremum); err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

// walkRecencySegments visits `segments` IN ORDER (each already the correct chronological
// direction for the walk) and returns the first `need` DISTINCT vkeys it finds, in final
// presentation order.
//
// 🔑 WHY CONCATENATING segment batches is already globally correctly ordered, with no final
// re-sort: every segment's own time range is either entirely newer or entirely older than the
// next segment's (the caller's disjoint-ranges invariant — visitorStateSegments' units are whole
// served days and raw ranges that never overlap one), so ANY candidate's extremum from an earlier
// segment in this walk is, by construction, more extreme (later for a last_seen-desc walk,
// earlier for a first_seen-asc walk) than ANY candidate from a later segment — the segments' own
// internally-sorted batches can simply be appended.
//
// A vkey already accepted from an earlier (more extreme) segment is skipped where a later
// segment surfaces it again — its extremum is already locked in and is, by the same argument,
// at least as extreme as whatever this later segment would have reported for it.
//
// Each segment is asked for `need` candidates first; if filtering out already-seen vkeys still
// leaves the accepted count short of `need` AND the segment itself was not exhausted (it
// returned exactly as many rows as asked, meaning more might exist), it is re-asked with a
// doubled limit — this is the ONLY case that re-queries a segment, and only for as many rounds
// as genuine cross-segment overlap actually demands.
func walkRecencySegments(ctx context.Context, segments []recencySegment, need int) ([]recencyCandidate, error) {
	accepted := make([]recencyCandidate, 0, need)
	seen := make(map[string]bool, need*2)

	for _, seg := range segments {
		if len(accepted) >= need {
			break
		}
		remaining := need - len(accepted)
		limit := remaining
		for {
			batch, err := seg.fetch(ctx, limit)
			if err != nil {
				return nil, err
			}
			for _, cand := range batch {
				if len(accepted) >= need {
					break
				}
				if seen[cand.vkey] {
					continue
				}
				seen[cand.vkey] = true
				accepted = append(accepted, cand)
			}
			exhausted := len(batch) < limit
			if len(accepted) >= need || exhausted {
				break
			}
			// The segment had at least `limit` rows but overlap with an earlier segment ate
			// into how many were NEW — ask for more from the SAME segment rather than moving
			// on, or a vkey seen in two segments could wrongly look like a thinner one than it is.
			limit *= 2
		}
	}
	return accepted, nil
}

// visitorScopeCTEsForKeys() is visitorScopeCTEsForKey() pluralised: the SAME scope/session/visit
// CTEs, restricted to a SET of vkeys (`= ANY($5::text[])`) rather than one. Parameter numbers
// are identical to visitorScopeCTEsForKey() — only the predicate's shape (ANY array vs. bare
// equality) and therefore the bind value's Go type change.
func visitorScopeCTEsForKeys() string {
	return `
	scoped AS (
		SELECT e.id, e.session_id, e.visitor_id, e.timestamp, e.event_name, e.duration,
			e.visible_duration, e.engaged_duration,
			e.path, e.referrer, e.country, e.region, e.city, e.device_type,
			e.browser, e.os, e.language, e.screen_resolution, e.timezone
		FROM events e
		WHERE e.site_id = $1 AND e.excluded = false AND e.cerberus_verdict_id IS NULL` + HeldSessionsExcludedPG("e.") + `
			AND e.timestamp >= $2 AND e.timestamp <= $3
			AND (e.session_id = ANY($5::text[]) OR e.visitor_id = ANY($5::text[]))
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

// aggregateVisitorsByKeysPG fetches the WHOLE-RANGE aggregate (first_seen, last_seen, visits,
// pageviews, events) for a bounded set of candidate vkeys — the walk's own job is only to DECIDE
// which vkeys make the page and in what order; this is what turns those vkeys into the rows
// ListVisitors returns, restricted to `session_id/visitor_id = ANY(candidates)` so it costs those
// candidates' own history, never the full requested range.
//
// One row per (vkey, vmonth) comes back and the map is keyed by vkey, so a key active in two
// identity-months keeps ONE row: the later month's, read last by the ORDER BY — visitorAggAcc.byKey's
// rule on the state path, so the two engines pick the same row.
func (c *Client) aggregateVisitorsByKeysPG(ctx context.Context, siteID string, start, end time.Time, timezone string, candidates []string) (map[string]VisitorListRow, error) {
	out := map[string]VisitorListRow{}
	if len(candidates) == 0 {
		return out, nil
	}

	query := `WITH ` + visitorScopeCTEsForKeys() + `
	SELECT vkey, vmonth,
		MIN(timestamp) AS first_seen, MAX(timestamp) AS last_seen,
		COUNT(DISTINCT (session_id, visit_no)) AS visits,
		COUNT(*) FILTER (WHERE event_name = 'pageview') AS pageviews,
		COUNT(*) FILTER (WHERE event_name <> 'pageview') AS events
	FROM visit_marks
	GROUP BY vkey, vmonth
	ORDER BY vkey, vmonth`

	rows, err := c.getDB().QueryContext(ctx, query, siteID, start, end, timezone, pq.Array(candidates))
	if err != nil {
		return nil, fmt.Errorf("aggregate visitors by keys: %w", err)
	}
	defer rows.Close()

	for rows.Next() {
		var r VisitorListRow
		if err := rows.Scan(&r.VisitorKey, &r.Month, &r.FirstSeen, &r.LastSeen,
			&r.Visits, &r.Pageviews, &r.Events); err != nil {
			return nil, fmt.Errorf("aggregate visitors by keys: scan: %w", err)
		}
		out[r.VisitorKey] = r
	}
	return out, rows.Err()
}

// listVisitorsRecencyPG is ListVisitors' `last_seen desc` / `first_seen asc` on Postgres: the walk
// over the one raw segment, then the page's keys' whole-range rows. It returns exactly one page of
// rows, in final order; the total comes from countDistinctVisitorsPG, not from here.
func (c *Client) listVisitorsRecencyPG(ctx context.Context, p VisitorListParams, desc bool) ([]VisitorListRow, error) {
	offset := (p.Page - 1) * p.PageSize
	need := offset + p.PageSize

	candidates, err := walkRecencySegments(ctx, []recencySegment{c.rawRangeSegment(p.SiteID, p.Start, p.End, desc)}, need)
	if err != nil {
		return nil, fmt.Errorf("list visitors (recency): walk: %w", err)
	}
	if offset >= len(candidates) {
		return []VisitorListRow{}, nil
	}
	page := candidates[offset:]

	keys := make([]string, len(page))
	for i, cand := range page {
		keys[i] = cand.vkey
	}
	byKey, err := c.aggregateVisitorsByKeysPG(ctx, p.SiteID, p.Start, p.End, p.Timezone, keys)
	if err != nil {
		return nil, fmt.Errorf("list visitors (recency): aggregate: %w", err)
	}

	out := make([]VisitorListRow, 0, len(page))
	for _, cand := range page {
		row, ok := byKey[cand.vkey]
		if !ok {
			// The walk saw this vkey a moment ago; the aggregate runs in the same request and
			// finds it unless a conviction landed between the two statements, in which case the
			// row is not in range any more and is dropped from this one page.
			continue
		}
		out = append(out, row)
	}
	return out, nil
}
