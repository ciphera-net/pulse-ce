package database

import (
	"context"
	"database/sql"
	"fmt"
	"time"
)

// * EventPropertyStat is one (event, property, value) triple and the traffic behind it:
// * how many times a custom event fired carrying that property value, and how many
// * people fired it.
// *
// * 🔴 AGGREGATES ONLY. This exists so the member export (GET /sites/:id/export, PULSE-132)
// * can ship custom-event properties without ever touching a raw database.Event, whose
// * SessionID is serialised (events.go) — no export may carry a session key.
type EventPropertyStat struct {
	EventName string
	Property  string
	// Value is nil when the property's JSON value is null: an event that sent
	// {"plan": null} set the property to nothing, which is not the string "".
	Value    *string
	Count    int
	Visitors int
}

// * GetEventPropertyStats ranks every custom event's property values over a range: the
// * aggregate the dashboard reads one (event, property) at a time through
// * GetEventPropertyValues, here for every pair at once.
// *
// * Same population and same people as GetGoalCounts, so the export's events and event
// * properties tables agree: every non-pageview event, the conviction filter, the dashboard
// * filters UNSTRIPPED (an event_name filter narrows the events it reads), and visitors
// * deduplicated on the session-grouped vkey (163) — COALESCE per session, never per row,
// * for the reason GetGoalCounts gives.
// *
// * Only JSON objects are expanded. properties defaults to '{}' and ingest writes objects,
// * but jsonb_each_text raises on any other shape, and one malformed row must not fail a
// * whole export. A property whose value is JSON null scans as a nil Value; nested values
// * come back as their JSON text, as jsonb_each_text renders them.
func (c *Client) GetEventPropertyStats(ctx context.Context, siteID string, startDate, endDate time.Time, limit int, filters []DimensionFilter) ([]*EventPropertyStat, error) {
	ctx, cancel := withTimeout(ctx, SlowQueryTimeout)
	defer cancel()
	filterClause, filterArgs := BuildFilterClause(filters, 5)
	// * The lateral's columns are named prop_key/prop_value so no filter column
	// * (path, referrer, country, … — BuildFilterClause writes them unqualified) can
	// * ever resolve to them instead of to events.
	query := fmt.Sprintf(`
		WITH per_session AS (
			SELECT e.event_name, p.prop_key, p.prop_value, e.session_id,
				COALESCE(MIN(e.visitor_id), e.session_id) AS vkey,
				COUNT(*) AS cnt
			FROM events e
			CROSS JOIN LATERAL jsonb_each_text(e.properties) AS p(prop_key, prop_value)
			WHERE e.site_id = $1 AND e.excluded = false AND e.cerberus_verdict_id IS NULL`+HeldSessionsExcludedPG("e.")+` AND e.event_name != 'pageview'
				AND e.timestamp >= $2 AND e.timestamp <= $3
				AND jsonb_typeof(e.properties) = 'object'%s
			GROUP BY e.event_name, p.prop_key, p.prop_value, e.session_id
		)
		SELECT event_name, prop_key, prop_value, SUM(cnt)::int AS count, COUNT(DISTINCT vkey)::int AS visitors
		FROM per_session
		GROUP BY event_name, prop_key, prop_value
		-- A total, byte-ordered sort on every tie-break column (COLLATE "C"): GetEventPropertyKeys'
		-- own comment (stats.go) names the exact failure this avoids — ties broken by Postgres's
		-- default collation can disagree with ClickHouse's byte-ordered String comparison
		-- (EventPropertyStatsCH, chdash/event_properties.go), which measured the identical class of
		-- swapped-tied-row mismatch in production for the sibling statement.
		ORDER BY count DESC, visitors DESC, event_name COLLATE "C", prop_key COLLATE "C", prop_value COLLATE "C" NULLS LAST
		LIMIT $4
	`, filterClause)
	args := append([]interface{}{siteID, startDate, endDate, limit}, filterArgs...)
	rows, err := c.getDB().QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("get event property stats: %w", err)
	}
	defer rows.Close()

	stats := []*EventPropertyStat{}
	for rows.Next() {
		var s EventPropertyStat
		var value sql.NullString
		if err := rows.Scan(&s.EventName, &s.Property, &value, &s.Count, &s.Visitors); err != nil {
			return nil, fmt.Errorf("get event property stats: scan: %w", err)
		}
		if value.Valid {
			v := value.String
			s.Value = &v
		}
		stats = append(stats, &s)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("get event property stats: %w", err)
	}
	return stats, nil
}
