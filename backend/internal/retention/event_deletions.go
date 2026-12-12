package retention

import (
	"context"
	"fmt"
	"log/slog"
	"time"

	"github.com/ciphera/pulse-backend/internal/alerts"
	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/eventstore"
	"github.com/ciphera/pulse-backend/internal/metrics"
	"github.com/ciphera/pulse-backend/internal/sitereset"
)

// EventDeletionWorker finishes the whole-site deletions of stored events recorded in event_deletions
// (migration 240) once ClickHouse is the system of record (Phase 4 step 6,
// an internal note §4A.11). One worker covers every way a site
// disappears — a hard delete, the soft-delete purge, an organisation or account delete — because the
// record is written by a trigger on `sites` in the deleting transaction, cascades included. The orphan
// sweep is the backstop for what no record describes (sites deleted before the trigger existed).
//
// Before the cut it does nothing: Postgres `events` is the system of record, the foreign-key cascade
// deletes a site's events there and pulse-cdc carries the deletes. The records then wait, and the first
// pass after the cut finishes them.
//
// It also advances site resets (reason 'site_reset', migration 241; internal/sitereset): the phase a
// crash left unfinished, and the second phase once its grace has passed. Those are never written before
// the cut.
type EventDeletionWorker struct {
	db       *database.Client
	alerter  *alerts.Alerter
	interval time.Duration
	// sweepEvery is how many passes run between two orphan sweeps (the sweep lists every site with
	// stored rows; the passes only read Postgres when nothing is pending).
	sweepEvery int
	batch      int
	lockWait   time.Duration
	// statsEvery is how often the pulse_event_deletions_* gauges are refreshed. They run on their own
	// ticker, not at the end of a pass: a pass can sit on one site's events lock for minutes
	// (lockWait, per site), and the gauges must not freeze exactly while a job is stuck.
	statsEvery time.Duration
	// onlySites, when set (tests only), limits a pass and a sweep to these sites: CI's databases are
	// shared by every test, whose site cleanups all leave records, and whose ClickHouse fixtures are
	// not all backed by a sites row.
	onlySites map[string]bool
}

// NewEventDeletionWorker builds the worker: a pass a minute, an orphan sweep a day.
func NewEventDeletionWorker(db *database.Client, alerter *alerts.Alerter) *EventDeletionWorker {
	return &EventDeletionWorker{db: db, alerter: alerter, interval: time.Minute, sweepEvery: 24 * 60, batch: 20, lockWait: siteEventsLockWait, statsEvery: 30 * time.Second}
}

// Start runs passes until ctx ends, the orphan sweep on the first pass and every sweepEvery after.
func (w *EventDeletionWorker) Start(ctx context.Context) {
	go w.publishStatsLoop(ctx)
	t := time.NewTicker(w.interval)
	defer t.Stop()
	for pass := 0; ; pass++ {
		if pass%w.sweepEvery == 0 {
			if n, err := w.SweepOrphans(ctx); err != nil {
				w.fail("event deletion: orphan sweep", err)
			} else if n > 0 {
				slog.Info("event deletion: orphan sweep recorded sites with stored events and no sites row", "sites", n)
			}
		}
		if _, err := w.RunOnce(ctx); err != nil {
			w.fail("event deletion: pass", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

// publishStatsLoop refreshes the queue gauges every statsEvery until ctx ends. A failed read leaves the
// gauges and the last-success stamp as they were, which is what PulseEventDeletionStatsStale watches.
func (w *EventDeletionWorker) publishStatsLoop(ctx context.Context) {
	t := time.NewTicker(w.statsEvery)
	defer t.Stop()
	for {
		if err := w.PublishStats(ctx); err != nil && ctx.Err() == nil {
			slog.Warn("event deletion: could not read the queue for its gauges", "error", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

// PublishStats sets the pulse_event_deletions_* gauges from Postgres. It does not go through w.fail: an
// unreadable queue is PulseEventDeletionStatsStale's to report, not a failed deletion (no counter, no
// email).
func (w *EventDeletionWorker) PublishStats(ctx context.Context) error {
	stats, err := w.db.EventDeletionStats(ctx)
	if err != nil {
		return err
	}
	groups := make([]metrics.EventDeletionGroup, 0, len(stats))
	for _, s := range stats {
		groups = append(groups, metrics.EventDeletionGroup{
			Reason: s.Reason, Open: s.Open, Failing: s.Failing, MaxAttempts: s.MaxAttempts, OldestOpenSeconds: s.OldestOpenSeconds,
		})
	}
	metrics.SetEventDeletions(groups, time.Now())
	return nil
}

// RunOnce finishes up to one batch of pending deletions and reports how many it completed. A failure
// of one site is recorded on its row (attempts, last_error), counted and alerted, and does not stop
// the others; the row stays pending and the next pass retries it.
func (w *EventDeletionWorker) RunOnce(ctx context.Context) (completed int, err error) {
	store, err := eventstore.Resolve()
	if err != nil {
		return 0, err // ClickHouse declared, no store installed yet: refused, the next pass retries.
	}
	if store == nil {
		return 0, nil // Postgres is the system of record: the cascade and pulse-cdc do this.
	}
	pending, err := w.db.PendingEventDeletions(ctx, w.batch)
	if err != nil {
		return 0, err
	}
	for _, d := range pending {
		if w.onlySites != nil && !w.onlySites[d.SiteID] {
			continue
		}
		if d.Reason == database.EventDeletionSiteReset {
			// A site reset (migration 241) deletes up to an instant from a site that goes on existing:
			// internal/sitereset owns its two phases, and this pass advances whichever is due.
			out, err := sitereset.Resume(ctx, w.db, store, d.SiteID, w.lockWait)
			if err != nil {
				w.fail(fmt.Sprintf("event deletion: site reset of %s (record %d)", d.SiteID, d.ID), err)
				if ferr := w.db.FailEventDeletion(ctx, d.ID, err); ferr != nil {
					slog.Error("event deletion: could not record the failure", "record", d.ID, "error", ferr)
				}
				continue
			}
			if out == sitereset.Completed {
				completed++
			}
			continue
		}
		if err := w.finish(ctx, store, d); err != nil {
			w.fail(fmt.Sprintf("event deletion: site %s (record %d, %s)", d.SiteID, d.ID, d.Reason), err)
			if ferr := w.db.FailEventDeletion(ctx, d.ID, err); ferr != nil {
				slog.Error("event deletion: could not record the failure", "record", d.ID, "error", ferr)
			}
			continue
		}
		completed++
	}
	return completed, nil
}

func (w *EventDeletionWorker) finish(ctx context.Context, store *eventstore.Store, d database.EventDeletion) error {
	// 🔴 Never delete the events of a site that exists. A record names a site whose row is gone (the
	// trigger, the sweep), but a restore from backup can bring the row back while the record stays.
	exists, err := w.db.SiteExists(ctx, d.SiteID)
	if err != nil {
		return err
	}
	if exists {
		return fmt.Errorf("site %s exists: refusing to delete its events (a restored site?) — complete or remove the record by hand once decided", d.SiteID)
	}
	n, err := store.DeleteSiteEvents(ctx, d.SiteID, func(ctx context.Context, fn func(ctx context.Context) error) error {
		return w.db.WithSiteEventsLock(ctx, d.SiteID, w.lockWait, fn)
	})
	if err != nil {
		return err
	}
	if err := w.db.CompleteEventDeletion(ctx, d.ID, n); err != nil {
		return err
	}
	slog.Info("event deletion: a deleted site's stored events are gone", "siteID", d.SiteID, "reason", d.Reason, "rowVersions", n)
	return nil
}

// SweepOrphans records a deletion for every site with stored rows in pulse.events and no sites row.
// It records; RunOnce deletes. Before the cut it does nothing (pulse-cdc's tombstones are the deletes).
func (w *EventDeletionWorker) SweepOrphans(ctx context.Context) (recorded int, err error) {
	store, err := eventstore.Resolve()
	if err != nil {
		return 0, err
	}
	if store == nil {
		return 0, nil
	}
	ids, err := store.SiteIDs(ctx)
	if err != nil {
		return 0, err
	}
	if len(ids) == 0 {
		return 0, nil
	}
	existing, err := w.db.GetSiteTimezones(ctx, ids)
	if err != nil {
		return 0, err
	}
	// The daystate orphan pass's guard (daystatebuilder.orphanSitesGuard): a Postgres that knows NONE
	// of the stored sites is a wrong database or an empty restore, never a reason to delete everything.
	if len(existing) == 0 {
		return 0, fmt.Errorf("orphan sweep: Postgres knows none of the %d sites with stored events; refusing", len(ids))
	}
	for _, id := range ids {
		if _, ok := existing[id]; ok || (w.onlySites != nil && !w.onlySites[id]) {
			continue
		}
		ok, err := w.db.RecordOrphanEventDeletion(ctx, id)
		if err != nil {
			return recorded, err
		}
		if ok {
			recorded++
		}
	}
	return recorded, nil
}

func (w *EventDeletionWorker) fail(what string, err error) {
	slog.Error(what, "error", err)
	metrics.RetentionPurgeFailures.WithLabelValues("event_deletion").Inc()
	if w.alerter != nil {
		w.alerter.Fire(alerts.Alert{
			Type:     alerts.RetentionPurgeFailed,
			Severity: alerts.Error,
			Title:    "Event deletion failed",
			Details:  fmt.Sprintf("%s: %v", what, err),
		})
	}
}
