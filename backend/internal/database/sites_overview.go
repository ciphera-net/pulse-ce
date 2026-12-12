package database

import (
	"context"
	"fmt"
	"time"

	"github.com/lib/pq"
)

// * Batched reads for the fleet overview endpoint (GET /sites/overview).
// * One query per source table, keyed by site ID — never one query per site.

// * GetDailyVisitorsBatch returns visitors per site-local date for every requested site within
// * [from, to] (inclusive, YYYY-MM-DD strings), counted from raw events in each site's CURRENT
// * timezone: distinct COALESCE(MIN(visitor_id), session_id) over the day's pageview sessions,
// * with excluded rows, convicted rows and every row of a held session left out — the same per-day
// * count the ClickHouse arm makes for a day it reads raw (chdash.SiteListVisitors). It is the site
// * list's Postgres leaf (CH_READ_SITE_LIST serves the list from ClickHouse); it read the
// * dashboard_daily rollup until the dashboard rollups were retired (PUL-17 Phase 2), and
// * daily_stats before that (D2). Sites or days without a pageview are simply absent from the maps:
// * an absent day is a genuine zero (the caller zero-fills), while a failed query stays an error —
// * the two must never be conflated.
func (c *Client) GetDailyVisitorsBatch(ctx context.Context, siteIDs []string, from, to string) (map[string]map[string]int, error) {
	ctx, cancel := withTimeout(ctx, MediumQueryTimeout)
	defer cancel()
	result := make(map[string]map[string]int, len(siteIDs))
	if len(siteIDs) == 0 {
		return result, nil
	}
	fromDay, err := time.Parse("2006-01-02", from)
	if err != nil {
		return nil, fmt.Errorf("get daily visitors batch: from: %w", err)
	}
	toDay, err := time.Parse("2006-01-02", to)
	if err != nil {
		return nil, fmt.Errorf("get daily visitors batch: to: %w", err)
	}
	tzs, err := c.GetSiteTimezones(ctx, siteIDs)
	if err != nil {
		return nil, fmt.Errorf("get daily visitors batch: %w", err)
	}
	// * Each site's [from 00:00, to+1 00:00) in its own timezone, resolved here (an empty or
	// * unknown zone is UTC, as everywhere else) so the statement never parses a zone name.
	ids := make([]string, 0, len(tzs))
	zones := make([]string, 0, len(tzs))
	starts := make([]string, 0, len(tzs))
	ends := make([]string, 0, len(tzs))
	for _, id := range siteIDs {
		tz, ok := tzs[id]
		if !ok {
			continue
		}
		loc, lerr := time.LoadLocation(tz)
		if lerr != nil || tz == "" {
			loc = time.UTC
		}
		start := time.Date(fromDay.Year(), fromDay.Month(), fromDay.Day(), 0, 0, 0, 0, loc)
		end := time.Date(toDay.Year(), toDay.Month(), toDay.Day(), 0, 0, 0, 0, loc).AddDate(0, 0, 1)
		ids = append(ids, id)
		zones = append(zones, loc.String())
		starts = append(starts, start.UTC().Format(time.RFC3339Nano))
		ends = append(ends, end.UTC().Format(time.RFC3339Nano))
	}
	if len(ids) == 0 {
		return result, nil
	}
	rows, err := c.getDB().QueryContext(ctx, dailyVisitorsBatchSQL(), pq.Array(ids), pq.Array(zones), pq.Array(starts), pq.Array(ends))
	if err != nil {
		return nil, fmt.Errorf("get daily visitors batch: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var siteID string
		var date time.Time
		var visitors int
		if err := rows.Scan(&siteID, &date, &visitors); err != nil {
			return nil, fmt.Errorf("scan daily visitors: %w", err)
		}
		if result[siteID] == nil {
			result[siteID] = make(map[string]int)
		}
		result[siteID][date.Format("2006-01-02")] = visitors
	}
	return result, rows.Err()
}

// dailyVisitorsBatchSQL is GetDailyVisitorsBatch's statement: $1 site ids, $2 their zone names,
// $3/$4 each site's [start, end) as UTC instants. A held session is hidden whole, as on every
// other visibility read (holds_visibility.go) and in the ClickHouse arm (chdash.SiteListRawSQL):
// the per-row mark alone leaves the unmarked pageviews of a convicted session counted. Rendered
// per call, never frozen in a package var: CERBERUS_HOLDS_VISIBILITY is applied after init.
func dailyVisitorsBatchSQL() string {
	return `
		WITH x AS (
			SELECT unnest($1::uuid[]) AS site_id, unnest($2::text[]) AS tz,
				unnest($3::text[])::timestamptz AS t0, unnest($4::text[])::timestamptz AS t1
		),
		sessions AS (
			SELECT e.site_id, (e.timestamp AT TIME ZONE x.tz)::date AS day,
				COALESCE(MIN(e.visitor_id), e.session_id) AS vkey
			FROM x
			JOIN events e ON e.site_id = x.site_id AND e.timestamp >= x.t0 AND e.timestamp < x.t1
			WHERE e.excluded = false AND e.cerberus_verdict_id IS NULL` + HeldSessionsExcludedPG("e.") + ` AND e.event_name = 'pageview'
			GROUP BY e.site_id, day, e.session_id
		)
		SELECT site_id::text, day, COUNT(DISTINCT vkey)
		FROM sessions
		GROUP BY site_id, day`
}

// * GetUptimeStatusBatch returns last_status for each site's canonical enabled
// * monitor. "Canonical" matches the product convention everywhere else:
// * monitors[0] of ListUptimeMonitorsBySiteID, i.e. name ASC. Sites with no
// * enabled monitor are absent from the map — absence is a state, not "up".
func (c *Client) GetUptimeStatusBatch(ctx context.Context, siteIDs []string) (map[string]string, error) {
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()
	query := `
		SELECT DISTINCT ON (site_id) site_id, last_status
		FROM uptime_monitors
		WHERE site_id = ANY($1) AND enabled = true
		ORDER BY site_id, name ASC`
	rows, err := c.getDB().QueryContext(ctx, query, pq.Array(siteIDs))
	if err != nil {
		return nil, fmt.Errorf("get uptime status batch: %w", err)
	}
	defer rows.Close()
	result := make(map[string]string, len(siteIDs))
	for rows.Next() {
		var siteID, status string
		if err := rows.Scan(&siteID, &status); err != nil {
			return nil, fmt.Errorf("scan uptime status: %w", err)
		}
		result[siteID] = status
	}
	return result, rows.Err()
}
