package database

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"
)

// The Postgres side of a site reset once ClickHouse is the system of record (Phase 4 cut gate 2,
// an internal note §4A.13; migration 241). The reset writes an
// event_deletions row with reason 'site_reset' in its own transaction, and internal/sitereset deletes
// against it in two phases, each recorded here, so a crash between any two steps is finished by the
// next holder of the site's events lock.

// SiteResetRecord is one pending site reset.
type SiteResetRecord struct {
	ID     int64
	SiteID string
	// VersionThrough is the reset's bound: pulse.events rows of the site with _version <= it go.
	VersionThrough uint64
	// EventsDoneAt is when the first phase finished (nil: not yet).
	EventsDoneAt *time.Time
	// StateGenerationThrough is the highest per-day state generation the site held when the first
	// phase ran (set with EventsDoneAt).
	StateGenerationThrough uint64
	Attempts               int
}

// ErrWholeSiteDeletionPending is a reset of a site that has a pending WHOLE-SITE deletion record. That
// only happens to a site that exists again after its row was deleted (a restore from backup), whose
// record the deletion worker refuses and alerts on. The reset refuses too, rather than quietly adding
// nothing: an operator decides about the record first.
var ErrWholeSiteDeletionPending = errors.New("a whole-site deletion of this site's events is pending; resolve it before resetting the site")

// recordSiteResetTx writes (or raises) the site's pending reset in the reset's own transaction. A reset
// already pending keeps one row: its bound rises to the later instant and both phases run again for it.
func recordSiteResetTx(ctx context.Context, tx *sql.Tx, siteID string, versionThrough uint64) (SiteResetRecord, error) {
	rec := SiteResetRecord{SiteID: siteID}
	var v int64
	err := tx.QueryRowContext(ctx, `
		INSERT INTO event_deletions (site_id, reason, version_through)
		VALUES ($1, 'site_reset', $2)
		ON CONFLICT (site_id) WHERE completed_at IS NULL DO UPDATE
		   SET version_through = GREATEST(event_deletions.version_through, EXCLUDED.version_through),
		       events_done_at = NULL, state_generation_through = NULL, last_error = NULL
		 WHERE event_deletions.reason = 'site_reset'
		RETURNING id, version_through, attempts`, siteID, int64(versionThrough)).Scan(&rec.ID, &v, &rec.Attempts)
	if errors.Is(err, sql.ErrNoRows) {
		return rec, ErrWholeSiteDeletionPending
	}
	if err != nil {
		return rec, fmt.Errorf("record site reset: %w", err)
	}
	rec.VersionThrough = uint64(v)
	return rec, nil
}

// PendingSiteReset returns the site's pending reset, or nil when there is none.
func (c *Client) PendingSiteReset(ctx context.Context, siteID string) (*SiteResetRecord, error) {
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()
	rec := SiteResetRecord{SiteID: siteID}
	var v int64
	var fence sql.NullInt64
	var done sql.NullTime
	err := c.getDB().QueryRowContext(ctx, `
		SELECT id, version_through, events_done_at, state_generation_through, attempts
		  FROM event_deletions
		 WHERE site_id = $1 AND completed_at IS NULL AND reason = 'site_reset'`, siteID).
		Scan(&rec.ID, &v, &done, &fence, &rec.Attempts)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("pending site reset: %w", err)
	}
	rec.VersionThrough = uint64(v)
	if done.Valid {
		t := done.Time
		rec.EventsDoneAt = &t
	}
	if fence.Valid {
		rec.StateGenerationThrough = uint64(fence.Int64)
	}
	return &rec, nil
}

// MarkSiteResetEventsDone records that the first phase finished, at doneAt, for exactly this bound. A
// reset that raised the bound meanwhile (recordSiteResetTx) is not marked: its own first phase still has
// to run. doneAt is the caller's clock, never the database's now(): the second phase's grace is read on
// the caller's clock (internal/sitereset), and a stamp from another clock would move the grace by
// however long the first phase took after the caller last read its own.
func (c *Client) MarkSiteResetEventsDone(ctx context.Context, id int64, versionThrough, stateGenerationThrough uint64, doneAt time.Time) error {
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()
	if _, err := c.getDB().ExecContext(ctx, `
		UPDATE event_deletions
		   SET events_done_at = $4, state_generation_through = $3, last_error = NULL
		 WHERE id = $1 AND completed_at IS NULL AND reason = 'site_reset' AND version_through = $2`,
		id, int64(versionThrough), int64(stateGenerationThrough), doneAt.UTC()); err != nil {
		return fmt.Errorf("mark site reset %d events done: %w", id, err)
	}
	return nil
}

// CompleteSiteReset closes a reset whose second phase finished, for exactly this bound and only after
// its first phase.
func (c *Client) CompleteSiteReset(ctx context.Context, id int64, versionThrough uint64, deletedRows uint64) error {
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()
	if _, err := c.getDB().ExecContext(ctx, `
		UPDATE event_deletions
		   SET completed_at = now(), deleted_rows = $3, last_error = NULL
		 WHERE id = $1 AND completed_at IS NULL AND reason = 'site_reset'
		   AND version_through = $2 AND events_done_at IS NOT NULL`,
		id, int64(versionThrough), int64(deletedRows)); err != nil {
		return fmt.Errorf("complete site reset %d: %w", id, err)
	}
	return nil
}

// SpoolHoldsBatchesThrough reports whether the ingest spool (migration 232) still holds a batch whose
// version is at or below v. Such a batch was accepted before a reset with that bound and may still be
// replayed into pulse.events after the reset's delete; a reset is not complete until none is left. The
// spool stores whole batches of mixed sites, so the check is not per site: in steady state the spool is
// empty, and during a ClickHouse outage every reset waits for the drain.
func (c *Client) SpoolHoldsBatchesThrough(ctx context.Context, v uint64) (bool, error) {
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()
	var held bool
	if err := c.getDB().QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM ingest_spool WHERE batch_version <= $1)`, int64(v)).Scan(&held); err != nil {
		return false, fmt.Errorf("spool holds batches through %d: %w", v, err)
	}
	return held, nil
}

// DeleteSiteHolds removes every convicted-session hold of the site in its own transaction: the step of
// a ClickHouse-mode reset that follows the events' deletion (the Postgres-mode reset runs the same
// deleteSiteHolds inside its transaction, beside the events it deletes). Gated like syncSessionHolds.
func (c *Client) DeleteSiteHolds(ctx context.Context, siteID string) error {
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()
	tx, err := c.getDB().BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("delete site holds: begin: %w", err)
	}
	defer tx.Rollback() //nolint:errcheck // * the rollback is the cleanup on every error path.
	if err := c.deleteSiteHolds(ctx, tx, siteID); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("delete site holds: commit: %w", err)
	}
	return nil
}
