package database

import (
	"context"
	"database/sql"
	"fmt"
	"time"
)

// EventsRetentionCutoff is the instant before which a site's raw events are purged, for a site
// keeping `months` months of data: the retention worker deletes everything older. The rollup writer
// refuses to recompute any day that starts before the later of this and what has already been
// purged (RollupsFrozenBefore), because those events are gone or going and a recompute from them
// would overwrite the preserved aggregates with zeros. One definition for both, so they can never
// disagree on the boundary. months <= 0 means the site keeps everything: zero time.
//
// months*365*24/12 hours (multiplied first, so it never truncates) is the purge's original
// arithmetic, kept exactly: changing it would move the boundary of data already purged.
func EventsRetentionCutoff(months int, now time.Time) time.Time {
	if months <= 0 {
		return time.Time{}
	}
	hours := months * 365 * 24 / 12
	return now.Add(-(time.Duration(hours) * time.Hour))
}

// RecordEventsPurgedBefore records that the retention worker is about to delete siteID's raw events
// older than cutoff (migration 217). It runs BEFORE the delete, so a purge that dies half-way has
// already recorded the boundary of what it may have removed, and it never moves the watermark
// backwards: raising a site's retention later does not bring purged events back.
func (c *Client) RecordEventsPurgedBefore(ctx context.Context, siteID string, cutoff time.Time) error {
	if _, err := c.getDB().ExecContext(ctx, `
		INSERT INTO site_retention_state (site_id, events_purged_before) VALUES ($1, $2)
		ON CONFLICT (site_id) DO UPDATE SET
			events_purged_before = GREATEST(site_retention_state.events_purged_before, EXCLUDED.events_purged_before)
		 WHERE site_retention_state.events_purged_before < EXCLUDED.events_purged_before`,
		siteID, cutoff); err != nil {
		return fmt.Errorf("record events purged before: %w", err)
	}
	return nil
}

// RollupsFrozenBefore is the instant before which siteID's days must not be recomputed from raw
// events: the later of the purge's recorded watermark (what has been deleted, migration 217) and the
// cutoff its current retention gives now (what the next purge will delete). A day starting before it
// is frozen (aggregator.ErrRollupDayFrozen). Zero time means nothing is frozen: no retention and no
// recorded purge. It reads through q so the writer can ask inside its own transaction. The retention
// is the purge's own, the team's plan's (Site.DataRetentionMonths), read in the same statement.
func RollupsFrozenBefore(ctx context.Context, q interface {
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}, siteID string, now time.Time) (time.Time, error) {
	var planID, heldPlanID sql.NullString
	var purged sql.NullTime
	if err := q.QueryRowContext(ctx, `
		SELECT `+siteRetentionPlansSQL+`, r.events_purged_before
		  FROM sites LEFT JOIN site_retention_state r ON r.site_id = sites.id
		 WHERE sites.id = $1`, siteID).Scan(&planID, &heldPlanID, &purged); err != nil {
		return time.Time{}, fmt.Errorf("rollups frozen before: %w", err)
	}
	frozen := EventsRetentionCutoff(siteRetentionMonths(planID, heldPlanID), now)
	if purged.Valid && purged.Time.After(frozen) {
		frozen = purged.Time
	}
	return frozen, nil
}
