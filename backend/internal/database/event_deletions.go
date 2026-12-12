package database

import (
	"context"
	"fmt"
	"time"
)

// EventDeletion is one recorded whole-site deletion of stored events (migration 240): written by the
// trigger on `sites` in the deleting transaction, or by the orphan sweep, BEFORE anything is deleted
// from ClickHouse. Phase 4 step 6, an internal note §4A.11.
type EventDeletion struct {
	ID         int64
	SiteID     string
	Reason     string
	RecordedAt time.Time
	Attempts   int
}

// Event deletion reasons (event_deletions.reason).
const (
	EventDeletionSiteDeleted = "site_deleted"
	EventDeletionOrphan      = "orphan"
	// EventDeletionSiteReset is a site data reset (migration 241): the site's events up to an instant,
	// not the whole site. internal/sitereset runs it; the deletion worker hands it there.
	EventDeletionSiteReset = "site_reset"
)

// PendingEventDeletions returns up to limit unfinished deletions, oldest first.
func (c *Client) PendingEventDeletions(ctx context.Context, limit int) ([]EventDeletion, error) {
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()
	rows, err := c.getDB().QueryContext(ctx, `
		SELECT id, site_id, reason, recorded_at, attempts
		  FROM event_deletions
		 WHERE completed_at IS NULL
		 ORDER BY id
		 LIMIT $1`, limit)
	if err != nil {
		return nil, fmt.Errorf("pending event deletions: %w", err)
	}
	defer rows.Close()
	var out []EventDeletion
	for rows.Next() {
		var d EventDeletion
		if err := rows.Scan(&d.ID, &d.SiteID, &d.Reason, &d.RecordedAt, &d.Attempts); err != nil {
			return nil, fmt.Errorf("pending event deletions: scan: %w", err)
		}
		out = append(out, d)
	}
	return out, rows.Err()
}

// SiteExists reports whether a sites row exists for siteID, soft-deleted or not. The deletion worker
// asks it before deleting anything: a record for a site that exists again (a restore from backup)
// must never take its events with it.
func (c *Client) SiteExists(ctx context.Context, siteID string) (bool, error) {
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()
	var ok bool
	if err := c.getDB().QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM sites WHERE id = $1)`, siteID).Scan(&ok); err != nil {
		return false, fmt.Errorf("site exists: %w", err)
	}
	return ok, nil
}

// RecordOrphanEventDeletion records a deletion for a site that has stored events but no sites row
// (the orphan sweep: sites deleted before migration 240's trigger existed, or by a path that bypassed
// it). It records nothing when the site exists — checked in the same statement — or when a deletion
// for it is already pending. Reports whether it recorded one.
func (c *Client) RecordOrphanEventDeletion(ctx context.Context, siteID string) (bool, error) {
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()
	res, err := c.getDB().ExecContext(ctx, `
		INSERT INTO event_deletions (site_id, reason)
		SELECT $1::uuid, 'orphan'
		 WHERE NOT EXISTS (SELECT 1 FROM sites WHERE id = $1::uuid)
		ON CONFLICT (site_id) WHERE completed_at IS NULL DO NOTHING`, siteID)
	if err != nil {
		return false, fmt.Errorf("record orphan event deletion: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return false, fmt.Errorf("record orphan event deletion: rows affected: %w", err)
	}
	return n == 1, nil
}

// CompleteEventDeletion marks a deletion done once the site has no stored row left.
func (c *Client) CompleteEventDeletion(ctx context.Context, id int64, deletedRows uint64) error {
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()
	if _, err := c.getDB().ExecContext(ctx, `
		UPDATE event_deletions
		   SET completed_at = now(), deleted_rows = $2, last_error = NULL
		 WHERE id = $1 AND completed_at IS NULL`, id, int64(deletedRows)); err != nil {
		return fmt.Errorf("complete event deletion %d: %w", id, err)
	}
	return nil
}

// FailEventDeletion records a failed attempt; the deletion stays pending and is retried.
func (c *Client) FailEventDeletion(ctx context.Context, id int64, cause error) error {
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()
	if _, err := c.getDB().ExecContext(ctx, `
		UPDATE event_deletions SET attempts = attempts + 1, last_error = $2
		 WHERE id = $1 AND completed_at IS NULL`, id, cause.Error()); err != nil {
		return fmt.Errorf("fail event deletion %d: %w", id, err)
	}
	return nil
}

// EventDeletionStat is the unfinished work for one reason: what the pulse_event_deletions_* gauges
// report.
type EventDeletionStat struct {
	Reason            string
	Open              int
	Failing           int
	MaxAttempts       int
	OldestOpenSeconds float64
}

// EventDeletionStats groups the unfinished deletions (completed_at IS NULL) by reason. Failing counts the
// rows whose latest attempt failed: last_error is set by a failed attempt and cleared by completion.
// The age is computed on the database clock, so a pod with a skewed clock cannot invent or hide a stuck
// job, and runs from recorded_at, the row's first request. The table is tiny (completed rows are never
// purged but number a handful a month), so one grouped scan every 30 s per pod is noise.
func (c *Client) EventDeletionStats(ctx context.Context) ([]EventDeletionStat, error) {
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()
	rows, err := c.getDB().QueryContext(ctx, `
		SELECT reason,
		       count(*),
		       count(*) FILTER (WHERE last_error IS NOT NULL),
		       COALESCE(max(attempts), 0),
		       COALESCE(EXTRACT(EPOCH FROM now() - min(recorded_at)), 0)::float8
		  FROM event_deletions
		 WHERE completed_at IS NULL
		 GROUP BY reason`)
	if err != nil {
		return nil, fmt.Errorf("event deletion stats: %w", err)
	}
	defer rows.Close()
	var out []EventDeletionStat
	for rows.Next() {
		var s EventDeletionStat
		if err := rows.Scan(&s.Reason, &s.Open, &s.Failing, &s.MaxAttempts, &s.OldestOpenSeconds); err != nil {
			return nil, fmt.Errorf("event deletion stats: scan: %w", err)
		}
		out = append(out, s)
	}
	return out, rows.Err()
}
