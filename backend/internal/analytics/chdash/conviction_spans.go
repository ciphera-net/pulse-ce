package chdash

import (
	"context"
	"fmt"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2"

	"github.com/ciphera/pulse-backend/internal/database"
)

// convictionSpansRecent is the first, cheap read of SessionSpans: a conviction almost always names
// sessions from the last hours (the delayed queue ~70 s after ingest, the sweeps' windows), and a
// session's rows lie inside one site-local day. Measured on production 11-10-2026 (the busiest site,
// 20 sessions): 91 ms / 1.68 M rows read bounded to 4 days, 1.6 s / 7.3 M rows unbounded. Sessions not
// found in it are read again without the bound.
const convictionSpansRecent = 3 * 24 * time.Hour

// SessionSpans implements database.ConvictionSpans: the first and last timestamp and the number of
// rows of each session of siteID in pulse.events, every row whatever its verdict or page rule (the
// rows a conviction covers), a row deleted (a CDC tombstone) excluded. No FINAL: a row's key and
// session never change between its versions, so each event is grouped once by (timestamp, id) and its
// newest version tells whether it was deleted. As the dashboard identity, under its profile.
func (c *Client) SessionSpans(ctx context.Context, siteID string, sessionIDs []string) (map[string]database.SessionSpan, error) {
	out := make(map[string]database.SessionSpan, len(sessionIDs))
	if len(sessionIDs) == 0 {
		return out, nil
	}
	if err := c.sessionSpans(ctx, siteID, sessionIDs, time.Now().Add(-convictionSpansRecent), out); err != nil {
		return nil, err
	}
	var rest []string
	for _, s := range sessionIDs {
		if _, ok := out[s]; !ok {
			rest = append(rest, s)
		}
	}
	if len(rest) > 0 {
		if err := c.sessionSpans(ctx, siteID, rest, time.Time{}, out); err != nil {
			return nil, err
		}
	}
	return out, nil
}

func (c *Client) sessionSpans(ctx context.Context, siteID string, sessionIDs []string, since time.Time, out map[string]database.SessionSpan) error {
	driverCtx, cancel := clampedExecutionCtx(ctx)
	defer cancel()
	settingsCtx := withQuerySettings(driverCtx, c.maxQueryMemoryBytes, c.maxQueryThreads)
	query := `
		-- cerberus-visibility-exempt: CONVICTION. A conviction covers every row of the session, whatever its verdict.
		-- holds-visibility-exempt: CONVICTION. The same: the session may already be held.
		SELECT session, min(ts), max(ts), count()
		FROM (SELECT session_id AS session, timestamp AS ts, argMax(_deleted, _version) AS del
		        FROM pulse.events
		       WHERE site_id = {site_id:UUID} AND session_id IN {sessions:Array(String)}
		         AND timestamp >= {since:DateTime64(6, 'UTC')}
		       GROUP BY session_id, timestamp, id)
		WHERE del = 0
		GROUP BY session`
	if secs := chMaxExecutionTimeSeconds(ctx); secs > 0 {
		query = appendMaxExecutionTime(query, secs)
	}
	rows, err := c.db.QueryContext(settingsCtx, query,
		clickhouse.Named("site_id", siteID),
		clickhouse.Named("sessions", sessionIDs),
		clickhouse.Named("since", since.UTC()))
	if err != nil {
		return fmt.Errorf("chdash: session spans: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var s string
		var first, last time.Time
		var n uint64
		if err := rows.Scan(&s, &first, &last, &n); err != nil {
			return fmt.Errorf("chdash: scan session span: %w", err)
		}
		out[s] = database.SessionSpan{First: first.UTC(), Last: last.UTC(), Rows: int64(n)}
	}
	return rows.Err()
}

// HoldChangesSince implements database.ConvictionSpans: every (site, session) whose pulse.conviction_holds
// row the bot filter wrote at or after since, with the time of its newest such write. The bot filter's
// settle loop is the table's only writer that versions its rows by its clock (Unix nanoseconds), and
// every hold, release (a tombstone) and manual hold goes through it, so `_version >= since` in
// nanoseconds is exactly "written since". The previous filter's rows came through the holds mirror at
// Postgres WAL positions, far below any nanosecond clock, so they are never read here: their changes
// reach the self-heal through cerberus_decisions.
//
// No FINAL, on purpose: FINAL leaves out a key whose newest row is a tombstone, and a release is a
// change the self-heal must see (the visit is counted again). The table is small (about 7,200 rows on
// 26-11-2026) and ordered by (site_id, session_id), so the read is a short scan.
func (c *Client) HoldChangesSince(ctx context.Context, since time.Time) ([]database.HoldChange, error) {
	driverCtx, cancel := clampedExecutionCtx(ctx)
	defer cancel()
	settingsCtx := withQuerySettings(driverCtx, c.maxQueryMemoryBytes, c.maxQueryThreads)
	query := `
		SELECT toString(site_id), session_id, max(_version)
		FROM pulse.conviction_holds
		WHERE _version >= {since:UInt64}
		GROUP BY site_id, session_id`
	if secs := chMaxExecutionTimeSeconds(ctx); secs > 0 {
		query = appendMaxExecutionTime(query, secs)
	}
	floor := since.UTC().UnixNano()
	if floor < 0 {
		floor = 0
	}
	rows, err := c.db.QueryContext(settingsCtx, query, clickhouse.Named("since", uint64(floor)))
	if err != nil {
		return nil, fmt.Errorf("chdash: hold changes: %w", err)
	}
	defer rows.Close()
	var out []database.HoldChange
	for rows.Next() {
		var site, session string
		var version uint64
		if err := rows.Scan(&site, &session, &version); err != nil {
			return nil, fmt.Errorf("chdash: scan hold change: %w", err)
		}
		out = append(out, database.HoldChange{SiteID: site, SessionID: session, ChangedAt: time.Unix(0, int64(version)).UTC()})
	}
	return out, rows.Err()
}
