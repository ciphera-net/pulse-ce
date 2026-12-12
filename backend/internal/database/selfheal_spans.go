package database

import (
	"context"
	"fmt"
	"sort"
	"time"
)

// ConvictionChangedSpan is one (site, session) whose conviction state changed in the self-heal's
// lookback: the session's first and last stored row, and the latest decision that touched it.
type ConvictionChangedSpan struct {
	SiteID      string
	First, Last time.Time
	DecidedAt   time.Time
}

// ConvictionChangedSpans is the page_daily aggregator's self-heal derivation (internal/aggregator
// selfheal.go): every (site, session) with a cerberus_decisions row decided at or after since, and
// the timestamps of that session's rows, so the site-days those rows fall on are recomputed.
//
// 🔑 Cut gate 9c (Phase 4 design §4A.14). Before the ingest cut it is one Postgres statement, the
// decisions joined to `events`. After it Postgres `events` holds no row written since, so a session
// convicted after the cut would join nothing and its days would never be recomputed (page_daily would
// keep counting it). The sessions still come from cerberus_decisions (Postgres; the conviction ledger
// is written the same way after the cut), and their spans from ClickHouse through the cut's
// ConvictionSpans (chdash.SessionSpans: every row of the session whatever its verdict, tombstones
// excluded) — never from Postgres `events`. With no spans source installed after the cut it is an
// error. A session with no stored row is dropped, as the join drops it.
//
// 🔴 After the cut the changed sessions also come from the bot filter (Cerberus v2), which writes
// pulse.conviction_holds directly and records nothing in cerberus_decisions: every hold, release and
// manual hold it wrote at or after since (ConvictionSpans.HoldChangesSince), decided at the write's
// time. Without them a visit the bot filter held, or gave back, after the aggregator's last rewrite of
// its day stayed in (or out of) page_daily and the saved funnels' days for good: measured 26-11-2026
// after the 30-day re-judge, 201 site-days still counted 1,342 held page views, every one of them a
// held session (an internal note, Log 26-11). After the cut only sites
// that still have a `sites` row are returned: the holds table has no foreign key.
func (c *Client) ConvictionChangedSpans(ctx context.Context, since time.Time) ([]ConvictionChangedSpan, error) {
	if PostgresEventsRetired() {
		return c.convictionChangedSpansAfterCut(ctx, since)
	}
	const query = `
		-- cerberus-visibility-exempt: THE SELF-HEAL READ. It exists to find the rows a verdict
		-- just marked, so a cerberus_verdict_id IS NULL filter would hide exactly the events it
		-- is looking for and the drift it exists to repair would be invisible to it. It counts
		-- nothing: it derives WHICH site-days to recompute, and aggregateSite — which does carry
		-- the filter — decides what those days contain. Deliberately NOT filtered on the action
		-- column, for the same reason selfheal.go's own package comment gives: an allowlist
		-- would silently exclude any action added later.
		WITH changed AS (
			SELECT site_id, session_id, MAX(decided_at) AS decided_at
			FROM cerberus_decisions
			WHERE decided_at >= $1
			GROUP BY site_id, session_id
		)
		SELECT c.site_id, MIN(e.timestamp), MAX(e.timestamp), c.decided_at
		FROM changed c
		JOIN events e ON e.site_id = c.site_id AND e.session_id = c.session_id
		GROUP BY c.site_id, c.session_id, c.decided_at
	`
	rows, err := c.getDB().QueryContext(ctx, query, since)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var spans []ConvictionChangedSpan
	for rows.Next() {
		var s ConvictionChangedSpan
		if err := rows.Scan(&s.SiteID, &s.First, &s.Last, &s.DecidedAt); err != nil {
			return nil, err
		}
		spans = append(spans, s)
	}
	return spans, rows.Err()
}

func (c *Client) convictionChangedSpansAfterCut(ctx context.Context, since time.Time) ([]ConvictionChangedSpan, error) {
	source := currentConvictionSpans()
	if source == nil {
		return nil, fmt.Errorf("conviction-changed spans: no ClickHouse spans source installed: %w", ErrPostgresEventsRetired)
	}
	// * One entry per (site, session), decided at the newest change from either source.
	bySite := map[string]map[string]time.Time{}
	note := func(site, session string, at time.Time) {
		sessions := bySite[site]
		if sessions == nil {
			sessions = map[string]time.Time{}
			bySite[site] = sessions
		}
		if prev, ok := sessions[session]; !ok || at.After(prev) {
			sessions[session] = at
		}
	}
	rows, err := c.getDB().QueryContext(ctx, `
		SELECT site_id::text, session_id, MAX(decided_at)
		  FROM cerberus_decisions
		 WHERE decided_at >= $1
		 GROUP BY site_id, session_id`, since)
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var site, session string
		var decidedAt time.Time
		if err := rows.Scan(&site, &session, &decidedAt); err != nil {
			rows.Close()
			return nil, err
		}
		note(site, session, decidedAt)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return nil, err
	}
	rows.Close()
	holds, err := source.HoldChangesSince(ctx, since)
	if err != nil {
		return nil, fmt.Errorf("conviction-changed spans: the bot filter's hold changes: %w", err)
	}
	for _, h := range holds {
		note(h.SiteID, h.SessionID, h.ChangedAt)
	}
	sites := make([]string, 0, len(bySite))
	for s := range bySite {
		sites = append(sites, s)
	}
	sort.Strings(sites)
	// 🔴 Only the sites that still have a `sites` row (soft-deleted ones included). pulse.conviction_holds
	// has no foreign key and keeps a deleted site's holds (the event-deletion worker erases its events and
	// engagement, not its holds), while both consumers write Postgres rows keyed by the site. One span of a
	// deleted site failed the rollup writer's batched rollup_state upsert on rollup_state_site_id_fkey, so
	// no site's days were marked dirty for as long as that hold stayed in the lookback (measured in CI on
	// 26-11-2026, on holds left by tests whose sites row was gone).
	if len(sites) > 0 {
		known, err := c.existingSiteIDs(ctx, sites)
		if err != nil {
			return nil, fmt.Errorf("conviction-changed spans: which sites exist: %w", err)
		}
		kept := sites[:0]
		for _, s := range sites {
			if known[s] {
				kept = append(kept, s)
			}
		}
		sites = kept
	}
	var out []ConvictionChangedSpan
	for _, site := range sites {
		ids := make([]string, 0, len(bySite[site]))
		for session := range bySite[site] {
			ids = append(ids, session)
		}
		sort.Strings(ids)
		spans, err := readSessionSpans(ctx, site, ids)
		if err != nil {
			return nil, fmt.Errorf("conviction-changed spans: %w", err)
		}
		for _, session := range ids {
			sp, ok := spans[session]
			if !ok || sp.Rows == 0 {
				continue
			}
			out = append(out, ConvictionChangedSpan{SiteID: site, First: sp.First, Last: sp.Last, DecidedAt: bySite[site][session]})
		}
	}
	return out, nil
}
