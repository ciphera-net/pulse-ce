package database

import (
	"context"
	"database/sql"
	"fmt"
	"time"
)

// * UTMStat is one value of a single UTM parameter and the traffic behind it.
type UTMStat struct {
	Value     string
	Pageviews int
	// Visitors is the number of DISTINCT visitors behind this row (the same
	// COALESCE(visitor_id, session_id) key every dimension query counts).
	Visitors    int
	BounceRate  *float64
	AvgDuration *float64
	// Sources is which instruments the row adds (RowSources, imported.go): its public
	// `instrument`. Never serialised — the dashboard's JSON is unchanged (design §3.5a, M4-d).
	Sources RowSources `json:"-"`
}

// * utmColumns maps the public dimension name to its events column. A closed
// * map, never string interpolation of the caller's input: the column name is
// * spliced into SQL, so only these three identifiers can ever reach it.
var utmColumns = map[string]string{
	"utm_source":   "utm_source",
	"utm_medium":   "utm_medium",
	"utm_campaign": "utm_campaign",
}

// * GetUTMDimensionStats ranks one UTM parameter's values (the public API's
// * /breakdown for utm_source, utm_medium and utm_campaign).
// *
// * Same population as GetCampaigns — the dashboard's campaign table — so the
// * two agree: every event carrying the tag counts (not only pageviews),
// * attributed to the visit whose span contains it, with rates taken from that
// * visit. Untagged traffic is EXCLUDED rather than bucketed as "Unknown":
// * otherwise the direct and organic majority would sit above every real
// * campaign in a list meant to rank campaigns. The only difference from
// * GetCampaigns is the grouping: one column instead of all five, and the
// * population is keyed on that column being set.
func (c *Client) GetUTMDimensionStats(ctx context.Context, siteID string, startDate, endDate time.Time, limit int, filters []DimensionFilter, dimension string) ([]*UTMStat, error) {
	col, ok := utmColumns[dimension]
	if !ok {
		return nil, fmt.Errorf("get utm dimension stats: %q is not a utm dimension", dimension)
	}

	ctx, cancel := withTimeout(ctx, MediumQueryTimeout)
	defer cancel()
	span, err := c.importedSpan(ctx, siteID, startDate, endDate, filters, dimension)
	if err != nil {
		return nil, fmt.Errorf("get utm dimension stats: %w", err)
	}
	filterClause, filterArgs := BuildFilterClause(filters, 5)
	var query string
	var args []interface{}
	query, args = utmDimensionLiveBreakdown(col, filterClause).query(span, importedUTMDimension(col),
		append([]interface{}{siteID, startDate, endDate, limit}, filterArgs...))
	rows, err := c.getDB().QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("get utm dimension stats: %w", err)
	}
	defer rows.Close()

	var out []*UTMStat
	for rows.Next() {
		var s UTMStat
		var bounce, dur sql.NullFloat64
		if err := rows.Scan(append([]any{&s.Value, &s.Visitors, &s.Pageviews, &bounce, &dur}, sourcesDest(span, &s.Sources)...)...); err != nil {
			return nil, fmt.Errorf("get utm dimension stats: %w", err)
		}
		s.BounceRate = nullFloatPtr(bounce)
		s.AvgDuration = nullFloatPtr(dur)
		out = append(out, &s)
	}
	return out, rows.Err()
}

// utmDimensionLiveBreakdown is GetUTMDimensionStats' own raw-events breakdown, split out so the
// rollup dispatch branch above and the raw path below share one call site shape.
func utmDimensionLiveBreakdown(col, filterClause string) breakdown {
	return breakdown{
		native: fmt.Sprintf(`
		WITH ordered_events AS (
			SELECT id, session_id, timestamp, duration, visible_duration, engaged_duration,
				LAG(timestamp) OVER (PARTITION BY session_id ORDER BY timestamp, id) as prev_ts,
				LEAD(timestamp) OVER (PARTITION BY session_id ORDER BY timestamp, id) as next_ts
			FROM events
			WHERE site_id = $1 AND excluded = false AND cerberus_verdict_id IS NULL`+HeldSessionsExcludedPG("events.")+` AND event_name = 'pageview' AND timestamp >= $2 AND timestamp <= $3%[1]s
		),
		%[2]s,
		%[3]s,
		visit_spans AS (
			SELECT session_id, visit_no, MIN(timestamp) as t0, MAX(timestamp) as t1
			FROM visit_marks
			GROUP BY session_id, visit_no
		),
		slice AS (
			SELECT
				e.%[4]s as value,
				e.session_id,
				vs.visit_no,
				COALESCE(MIN(e.visitor_id), e.session_id) as vkey,
				COUNT(*) as slice_pageviews
			FROM events e
			LEFT JOIN visit_spans vs
				ON vs.session_id = e.session_id AND e.timestamp BETWEEN vs.t0 AND vs.t1
			WHERE e.site_id = $1 AND e.excluded = false AND e.cerberus_verdict_id IS NULL`+HeldSessionsExcludedPG("e.")+` AND e.timestamp >= $2
			  AND e.timestamp <= $3
			  AND e.%[4]s IS NOT NULL AND e.%[4]s != ''%[1]s
			GROUP BY 1, e.session_id, vs.visit_no
		)
		SELECT sl.value,
			COUNT(DISTINCT sl.vkey) as visitors,
			SUM(sl.slice_pageviews)::bigint as pageviews,
			(COUNT(*) FILTER (WHERE s.event_count = 1))::float / NULLIF(COUNT(s.session_id), 0) * 100 as bounce_rate,
			AVG(s.duration) FILTER (WHERE s.has_duration_signal) as avg_duration
		FROM slice sl
		LEFT JOIN visits s ON s.session_id = sl.session_id AND s.visit_no = sl.visit_no
		GROUP BY 1`, filterClause, VisitMarksCTE, VisitPropsCTE, col),
		keys:     []string{"value"},
		counts:   []string{"visitors", "pageviews"},
		measured: []string{"bounce_rate", "avg_duration"},
		// PULSE-236: was `1 ASC` (ordinal reference to `value`, default collation) -- see
		// rollup_utm.go's identical fix for why the positional form cannot carry COLLATE.
		orderBy: `visitors DESC, pageviews DESC, value COLLATE "C"`,
		limit:   `LIMIT $4`,
	}
}
