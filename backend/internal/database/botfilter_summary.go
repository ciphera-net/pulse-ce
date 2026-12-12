package database

import (
	"context"
	"fmt"
	"strings"
	"time"
)

// The Postgres half of the Settings page's "Kept out of your stats" (Cerberus v2, design
// an internal note §5): page views left out before they were stored. The other
// half, the held visits, is read from ClickHouse (chdash.Client.BotFilterHeld).
//
// Each read counts several windows in one pass: windows[i] is [starts[i], to), every start at or after the
// earliest, and the scan is bounded by the earliest start.

const botFilterSummaryTimeout = 10 * time.Second

// BotFilterTurnedAway counts the page views the bot filter's request rules turned away as they arrived on one
// site, per drop reason (site_ingest_drops, reasons bot_<rule>: counted, never stored), in each window. The counter
// keeps hourly UTC buckets for 90 days (INGEST_DROP_RETENTION_DAYS), so a window that starts on the hour is exact.
func (c *Client) BotFilterTurnedAway(ctx context.Context, siteID string, starts []time.Time, to time.Time) (map[string][]int64, error) {
	if len(starts) == 0 {
		return map[string][]int64{}, nil
	}
	ctx, cancel := context.WithTimeout(ctx, botFilterSummaryTimeout)
	defer cancel()
	cols, args := windowColumns("SUM(drops)", "bucket_hour", starts, []any{siteID, earliestStart(starts), to.UTC()})
	rows, err := c.getDB().QueryContext(ctx, `
		SELECT reason, `+cols+`
		FROM site_ingest_drops
		WHERE site_id = $1 AND reason LIKE 'bot\_%' AND bucket_hour >= $2 AND bucket_hour < $3
		GROUP BY reason`, args...)
	if err != nil {
		return nil, fmt.Errorf("bot filter turned away: %w", err)
	}
	defer rows.Close()
	out := map[string][]int64{}
	for rows.Next() {
		var reason string
		counts := make([]int64, len(starts))
		dest := []any{&reason}
		for i := range counts {
			dest = append(dest, &counts[i])
		}
		if err := rows.Scan(dest...); err != nil {
			return nil, fmt.Errorf("bot filter turned away: scan: %w", err)
		}
		out[reason] = counts
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("bot filter turned away: %w", err)
	}
	return out, nil
}

// BotFilterEarlierPageviews counts the page views the previous filter still keeps out of one site's numbers
// (quarantined_events not restored, by when they were quarantined: idx_quarantine_live), in each window. It
// quarantined them at arrival, or moved them after the visit before the ingest cut (12-10-2026); it stops adding
// any once the bot filter judges ingest, and the count ages out with the windows.
func (c *Client) BotFilterEarlierPageviews(ctx context.Context, siteID string, starts []time.Time, to time.Time) ([]int64, error) {
	counts := make([]int64, len(starts))
	if len(starts) == 0 {
		return counts, nil
	}
	ctx, cancel := context.WithTimeout(ctx, botFilterSummaryTimeout)
	defer cancel()
	cols, args := windowColumns("count(*)", "quarantined_at", starts, []any{siteID, earliestStart(starts), to.UTC()})
	dest := make([]any, len(counts))
	for i := range counts {
		dest[i] = &counts[i]
	}
	err := c.getDB().QueryRowContext(ctx, `
		SELECT `+cols+`
		FROM quarantined_events
		WHERE site_id = $1 AND restored_at IS NULL AND event_name = 'pageview'
		  AND quarantined_at >= $2 AND quarantined_at < $3`, args...).Scan(dest...)
	if err != nil {
		return nil, fmt.Errorf("bot filter earlier page views: %w", err)
	}
	return counts, nil
}

// windowColumns renders one aggregate per window, `agg FILTER (WHERE col >= $n)` with n after the given args, and
// returns the args with every start appended.
func windowColumns(agg, col string, starts []time.Time, args []any) (string, []any) {
	cols := make([]string, len(starts))
	for i, s := range starts {
		args = append(args, s.UTC())
		cols[i] = fmt.Sprintf("COALESCE(%s FILTER (WHERE %s >= $%d), 0)::bigint", agg, col, len(args))
	}
	return strings.Join(cols, ", "), args
}

func earliestStart(starts []time.Time) time.Time {
	first := starts[0]
	for _, s := range starts[1:] {
		if s.Before(first) {
			first = s
		}
	}
	return first.UTC()
}
