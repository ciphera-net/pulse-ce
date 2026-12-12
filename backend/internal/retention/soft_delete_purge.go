package retention

import (
	"context"
	"fmt"
	"log/slog"
	"time"

	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/distributed"
)

// * SoftDeletePurger permanently removes sites whose 7-day grace period has expired.
type SoftDeletePurger struct {
	db       *database.Client
	interval time.Duration
	lock     *distributed.Lock
}

// * NewSoftDeletePurger creates a purger that runs on the given interval.
func NewSoftDeletePurger(db *database.Client, interval time.Duration) *SoftDeletePurger {
	return &SoftDeletePurger{db: db, interval: interval, lock: nil}
}

// * NewSoftDeletePurgerWithLock creates a purger with distributed locking for horizontal scaling.
func NewSoftDeletePurgerWithLock(db *database.Client, interval time.Duration, lock *distributed.Lock) *SoftDeletePurger {
	return &SoftDeletePurger{db: db, interval: interval, lock: lock}
}

// RunOnce runs one pass, as Start does at boot and on every tick (distributed lock included).
func (p *SoftDeletePurger) RunOnce(ctx context.Context) { p.runWithLock(ctx) }

// * Start runs the purge loop.
func (p *SoftDeletePurger) Start(ctx context.Context) {
	ticker := time.NewTicker(p.interval)
	defer ticker.Stop()

	p.runWithLock(ctx)

	for {
		select {
		case <-ctx.Done():
			slog.Info("soft-delete purger stopped")
			return
		case <-ticker.C:
			p.runWithLock(ctx)
		}
	}
}

// * runWithLock runs the purge with distributed locking if configured.
func (p *SoftDeletePurger) runWithLock(ctx context.Context) {
	if p.lock == nil {
		p.purge(ctx)
		return
	}

	lockName := "retention:soft-delete-purge"
	ttl := 30 * time.Minute

	owner, err := p.lock.Acquire(ctx, lockName, ttl)
	if err != nil {
		slog.Error("failed to acquire soft-delete purge lock", "error", err)
		return
	}
	if owner == "" {
		slog.Info("another instance is running soft-delete purge, skipping this cycle")
		return
	}

	p.purge(ctx)

	if err := p.lock.Release(ctx, lockName, owner); err != nil {
		slog.Error("failed to release soft-delete purge lock", "error", err)
	}
}

func (p *SoftDeletePurger) purge(ctx context.Context) {
	sites, err := p.db.ListExpiredSoftDeletedSites(ctx)
	if err != nil {
		slog.Error("soft-delete purger: failed to list expired sites", "error", err)
		return
	}

	if len(sites) == 0 {
		return
	}

	slog.Info("soft-delete purger: purging expired sites", "count", len(sites))

	for _, site := range sites {
		if err := p.purgeSite(ctx, site); err != nil {
			slog.Error("soft-delete purger: failed to purge site", "siteID", site.ID, "error", err)
		}
	}
}

// * purgeSite deletes events and site record in a transaction to prevent orphaned records.
// * If the process crashes between DeleteEventsBySiteID and DeleteSite without a transaction,
// * the site record would remain with zero events and never be retried.
//
// * 🔑 AFTER THE INGEST CUT ONLY THE SITE ROW (Phase 4 §4A.15). The site's events are in ClickHouse:
// * deleting the site row records their deletion (migration 240's trigger writes event_deletions in
// * this transaction; retention.EventDeletionWorker finishes it on pulse.events). Its rows from before
// * the cut go with the site row by the foreign key's cascade until Postgres `events` is dropped; this
// * statement no longer names the table, and the count is ClickHouse's (the event_deletions record).
func (p *SoftDeletePurger) purgeSite(ctx context.Context, site *database.Site) error {
	tx, err := p.db.GetDB().BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin transaction: %w", err)
	}
	defer tx.Rollback()

	cut := database.PostgresEventsRetired()
	var deleted int64
	if !cut {
		// * Delete events first (bulk delete, may take time for large sites)
		result, err := tx.ExecContext(ctx, "DELETE FROM events WHERE site_id = $1", site.ID)
		if err != nil {
			return fmt.Errorf("delete events: %w", err)
		}
		deleted, _ = result.RowsAffected()
	}

	// * Delete the site record
	if _, err := tx.ExecContext(ctx, "DELETE FROM sites WHERE id = $1", site.ID); err != nil {
		return fmt.Errorf("delete site: %w", err)
	}

	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit: %w", err)
	}

	if cut {
		slog.Info("soft-delete purger: purged site; its events are deleted from ClickHouse through event_deletions", "siteID", site.ID)
		return nil
	}
	slog.Info("soft-delete purger: purged site", "siteID", site.ID, "eventsDeleted", deleted)
	return nil
}
