package database

import (
	"context"
	"fmt"
	"time"
)

// The read behind one row of the operator's upcoming-lifecycle-emails view that the lifecycle feed's facts do not carry
// (internal/jobs/lifecycle_upcoming.go; ListLifecycleTimerFacts carries the rest). Read-only.

// OpenDownEpisode is one monitor's open outage that reached DOWN, on an enabled monitor of a live site: the outage the
// monitor-still-down reminder follows (GetOpenUptimeIncident's definition, for every monitor at once). The view needs
// when it started and which workspace it belongs to, and nothing else: no monitor id, no site, no domain.
type OpenDownEpisode struct {
	OrganizationID string
	StartedAt      time.Time
}

// ListOpenDownEpisodes returns every open DOWN episode in the estate, oldest first. A degraded-only episode is left
// out (its down email never went, so there is no reminder to follow), as are a disabled monitor's and a deleted
// site's. The partial unique index on open episodes allows one per monitor, so the result is as long as the number of
// monitors that are down now: a handful.
func (c *Client) ListOpenDownEpisodes(ctx context.Context) ([]OpenDownEpisode, error) {
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()

	rows, err := c.getDB().QueryContext(ctx, `
		SELECT s.organization_id, i.started_at
		  FROM uptime_incidents i
		  JOIN uptime_monitors m ON m.id = i.monitor_id
		  JOIN sites s ON s.id = m.site_id
		 WHERE i.ended_at IS NULL
		   AND i.status = 'down'
		   AND m.enabled
		   AND s.deleted_at IS NULL
		   AND s.organization_id IS NOT NULL
		 ORDER BY i.started_at, s.organization_id`)
	if err != nil {
		return nil, fmt.Errorf("list open down episodes: %w", err)
	}
	defer rows.Close()

	var out []OpenDownEpisode
	for rows.Next() {
		var e OpenDownEpisode
		if err := rows.Scan(&e.OrganizationID, &e.StartedAt); err != nil {
			return nil, fmt.Errorf("list open down episodes: scan: %w", err)
		}
		out = append(out, e)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("list open down episodes: rows: %w", err)
	}
	return out, nil
}
