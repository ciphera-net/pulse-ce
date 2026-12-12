// Package sitereset is a site data reset ("reset analytics") once ClickHouse is the system of record
// for events (INGEST_TARGET=clickhouse): Phase 4 cut gate 2, an internal note
// §4A.13. Until the cut, and for a reset without the analytics module, it is database.ResetSiteData
// exactly as before: one Postgres transaction, pulse-cdc carrying the deletes. ONE path per call, chosen
// by eventstore.Resolve() (declared but not installed is a refusal).
//
// After the cut the reset's Postgres transaction deletes nothing from `events` (nothing writes there
// any more). It writes a record instead (event_deletions, reason 'site_reset', migration 241) carrying
// the reset's bound, versionThrough: pulse.events rows of the site with _version <= it go, and an event
// accepted after the reset (a later batch flush, a higher version) stays. Then, holding the site's
// events lock across the transaction and the first phase:
//
//	Phase 1, before the request answers:
//	  1. the state fence: the highest per-day state generation the site holds;
//	  2. the per-day state POINTERS (ds_meta, both tiers): from here every reader of the site takes
//	     the raw path over pulse.events, which still holds the pre-reset rows, so it shows the same
//	     numbers the state did;
//	  3. pulse.events through versionThrough (a lightweight DELETE that returns once applied);
//	  4. pulse.page_daily of the site (the Pages trend, the decay watcher);
//	  5. the site's convicted-session holds, in Postgres and in ClickHouse (they hid rows step 3 just
//	     removed; the bot filter's holds exist only in ClickHouse, and the counts read holds, not events);
//	  6. events_done_at and the fence on the record.
//	Phase 2, at least StateGrace later (the deletion worker, or the next phase-1 holder):
//	  7. wait while the ingest spool holds a batch at or below the bound (a ClickHouse outage);
//	  8. pulse.events through versionThrough AGAIN: a batch in flight during step 3, or replayed from
//	     the spool since, carries a version at or below the bound and landed after the mask; and the
//	     site's ClickHouse holds again: the end-of-visit loop may have held a visit it read before step 3;
//	  9. pulse.event_engagement rows of the events steps 3 and 8 deleted, when that table exists
//	     (Phase 4 step 4, pulse-backend#1141): unreachable since step 3 (readers join engagement onto
//	     events), erased now that every event accepted before the reset has landed;
//	 10. the per-day state DATA rows at or below the fence that no pointer names (every pre-reset
//	     generation): a reader that pinned a generation before step 2 has finished with it by now;
//	 11. completed_at.
//
// Every step is idempotent and the record says which phase is done, so a crash anywhere is finished by
// the next holder of the lock: the deletion worker (retention.EventDeletionWorker, a pass a minute) or a
// page-rule rewrite window, which finishes a pending phase 1 before it reads (a rewrite that read a
// pre-reset row and re-inserted it with a version above the bound would let it escape the reset).
//
// WHAT A READER SEES. Before step 2: the pre-reset site. Between 2 and 3: the raw path over the
// pre-reset rows, the same numbers. From step 3 on: the reset site, on every surface that reads
// pulse.events or the per-day state. The per-day state builder holds the same lock in shared mode for
// every build (database.WithSiteEventsLockShared), so no build of the site is in flight during phase 1
// and none can write pre-reset state after step 2. Two limits, both recorded in §4A.13: the mask of
// step 3 is applied part by part (a mutation), so a raw read that runs DURING step 3 can count rows of
// parts not yet masked; and a dashboard response cached before the reset is served until its TTL (60 s
// open ranges, 5 minutes closed), as for every other change.
package sitereset

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"time"

	"github.com/ciphera/pulse-backend/internal/analytics/daystate"
	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/eventstore"
)

// LockWait bounds how long a reset request waits for the site's events lock (a rewrite window holds it
// ~2 s, a retention or whole-site delete a few seconds, a per-day state build of one chunk seconds). The
// server's WriteTimeout is 30 s and phase 1 takes seconds after it; past the bound the reset answers
// busy with nothing changed (database.ErrSiteEventsBusy). A var for the busy-path test.
var LockWait = 10 * time.Second

// ResumeLockWait bounds a background holder's wait (the deletion worker).
const ResumeLockWait = 5 * time.Minute

// StateGrace is how long phase 2 waits after phase 1. It must exceed the longest a reader holds a pin
// on a per-day state generation (every merge is bounded by the dashboard timeout, 30 s — the
// superseded-generation collector's own bound, daystatebuilder/gc.go) and the longest an ingest batch
// can be in flight before it is acknowledged or spooled (internal/ingestch: a 10 s attempt, then a 5 s
// spool write).
const StateGrace = 2 * time.Minute

// versionSkew is added to the reset instant to form the bound. Versions are other pods' clocks (an
// ingest batch's flush instant, a rewrite's job start); a pod whose clock runs ahead of this one by up
// to the skew could otherwise stamp a row accepted BEFORE the reset above its bound, and that row would
// escape. The price is the other direction: a row flushed within a second after the reset goes with it.
// The same allowance the dirty markers make (eventstore's defaultMarkerSkew).
const versionSkew = time.Second

// now is the clock the bound comes from, and the clock phase 2's grace is stamped and read on (tests pin
// it).
var now = time.Now

// ErrPhaseOneIncomplete wraps a phase-1 failure after the reset's transaction committed: the record is
// pending, so the deletion worker finishes the reset; a retry by the person re-runs it at once.
var ErrPhaseOneIncomplete = errors.New("site reset recorded but not yet applied to ClickHouse")

// Tables is the per-day state registry the reset deletes from (internal/analytics/daystate).
func Tables() eventstore.StateTables {
	var t eventstore.StateTables
	for _, logical := range daystate.LogicalTables() {
		for _, tier := range []daystate.Tier{daystate.Settled, daystate.Settling} {
			name := daystate.TableName(logical, tier)
			if logical == "ds_meta" {
				t.Pointers = append(t.Pointers, name)
			} else {
				t.Data = append(t.Data, name)
			}
		}
	}
	return t
}

// held is the SiteLock of a caller that already holds the site's events lock: every statement below runs
// inside one hold, taken by ResetSiteData, Resume or a rewrite window.
func held(ctx context.Context, fn func(ctx context.Context) error) error { return fn(ctx) }

// ResetSiteData resets a site's data: database.ResetSiteData while Postgres is the system of record or
// the reset leaves analytics alone, the ClickHouse reset (this package's doc) once ClickHouse is.
// Returns database.ErrSiteEventsBusy when the lock stayed held past LockWait (nothing changed), and an
// error wrapping ErrPhaseOneIncomplete when the transaction committed but phase 1 did not finish.
func ResetSiteData(ctx context.Context, db *database.Client, siteID string, modules []database.ResetModule) (*database.CancelledDataImport, error) {
	if !slices.Contains(modules, database.ResetModuleAnalytics) {
		return db.ResetSiteData(ctx, siteID, modules)
	}
	// * ClickHouse declared the system of record with no store installed yet is a refusal, never the
	// * Postgres reset of a table frozen at the cut (eventstore.Resolve).
	store, err := eventstore.Resolve()
	if err != nil {
		return nil, err
	}
	if store == nil {
		return db.ResetSiteData(ctx, siteID, modules)
	}
	var cancelled *database.CancelledDataImport
	err = db.WithSiteEventsLock(ctx, siteID, LockWait, func(ctx context.Context) error {
		c, rec, err := db.ResetSiteDataOnClickHouse(ctx, siteID, modules, versionThrough())
		if err != nil {
			return err // rolled back: nothing changed anywhere
		}
		cancelled = c
		if err := phaseOne(ctx, db, store, rec); err != nil {
			return fmt.Errorf("%w: %w", ErrPhaseOneIncomplete, err)
		}
		return nil
	})
	return cancelled, err
}

func versionThrough() uint64 { return uint64(now().Add(versionSkew).UnixNano()) }

// afterStep is called after each step of phase 1 with its number (0: the transaction committed, no
// step run yet). The crash-resume test makes it fail at every step in turn; production never sets it.
var afterStep = func(int) error { return nil }

// phaseOne runs steps 1-6. The caller holds the site's events lock.
func phaseOne(ctx context.Context, db *database.Client, store *eventstore.Store, rec database.SiteResetRecord) error {
	if err := afterStep(0); err != nil {
		return err
	}
	tables := Tables()
	fence, err := store.SiteStateFence(ctx, rec.SiteID, tables, held)
	if err != nil {
		return err
	}
	if err := afterStep(1); err != nil {
		return err
	}
	if _, err := store.DeleteSiteStatePointers(ctx, rec.SiteID, tables, held); err != nil {
		return err
	}
	if err := afterStep(2); err != nil {
		return err
	}
	n, err := store.DeleteSiteEventsThrough(ctx, rec.SiteID, rec.VersionThrough, held)
	if err != nil {
		return err
	}
	if err := afterStep(3); err != nil {
		return err
	}
	if _, err := db.ResetPageDailyCH(ctx, rec.SiteID); err != nil {
		return err
	}
	if err := afterStep(4); err != nil {
		return err
	}
	if err := db.DeleteSiteHolds(ctx, rec.SiteID); err != nil {
		return err
	}
	holds, err := store.DeleteSiteHolds(ctx, rec.SiteID, held)
	if err != nil {
		return err
	}
	if err := afterStep(5); err != nil {
		return err
	}
	// Stamped on the clock phase 2 reads its grace from (now), not the database's: from the database,
	// the grace started however long phase 1 took after this clock was last read.
	if err := db.MarkSiteResetEventsDone(ctx, rec.ID, rec.VersionThrough, fence, now()); err != nil {
		return err
	}
	slog.Info("site reset: events reset on clickhouse", "siteID", rec.SiteID, "record", rec.ID,
		"versionThrough", rec.VersionThrough, "rowVersions", n, "holds", holds, "stateFence", fence)
	return nil
}

// errWaiting is phase 2 not due yet (inside the grace, or the spool not drained): not a failure.
var errWaiting = errors.New("site reset: phase 2 not due yet")

// phaseTwo runs steps 7-11. The caller holds the site's events lock.
func phaseTwo(ctx context.Context, db *database.Client, store *eventstore.Store, rec database.SiteResetRecord) (uint64, error) {
	if rec.EventsDoneAt == nil || now().Before(rec.EventsDoneAt.Add(StateGrace)) {
		return 0, errWaiting
	}
	spooled, err := db.SpoolHoldsBatchesThrough(ctx, rec.VersionThrough)
	if err != nil {
		return 0, err
	}
	if spooled {
		return 0, errWaiting
	}
	late, err := store.DeleteSiteEventsThrough(ctx, rec.SiteID, rec.VersionThrough, held)
	if err != nil {
		return 0, err
	}
	lateHolds, err := store.DeleteSiteHolds(ctx, rec.SiteID, held)
	if err != nil {
		return 0, err
	}
	engagement, engagementPresent, err := store.DeleteSiteEngagementThrough(ctx, rec.SiteID, rec.VersionThrough, held)
	if err != nil {
		return 0, err
	}
	state, err := store.DeleteSiteStateThrough(ctx, rec.SiteID, rec.StateGenerationThrough, Tables(), held)
	if err != nil {
		return 0, err
	}
	total := late + engagement + state
	if err := db.CompleteSiteReset(ctx, rec.ID, rec.VersionThrough, total); err != nil {
		return 0, err
	}
	slog.Info("site reset: complete", "siteID", rec.SiteID, "record", rec.ID,
		"lateRowVersions", late, "lateHolds", lateHolds, "engagementRows", engagement, "engagementTable", engagementPresent, "stateRows", state)
	return total, nil
}

// Outcome is what Resume did.
type Outcome int

const (
	// Nothing: no reset of the site was pending.
	Nothing Outcome = iota
	// PhaseOneDone: phase 1 ran now (a crash had left it unfinished); phase 2 is due after the grace.
	PhaseOneDone
	// Waiting: phase 1 is done and phase 2 is not due yet (the grace, or the spool).
	Waiting
	// Completed: phase 2 ran and the record is closed.
	Completed
)

// Resume advances the site's pending reset, under the site's events lock: phase 1 if a crash left it
// unfinished, else phase 2 once it is due. The deletion worker calls it for every pending reset.
func Resume(ctx context.Context, db *database.Client, store *eventstore.Store, siteID string, wait time.Duration) (out Outcome, err error) {
	err = db.WithSiteEventsLock(ctx, siteID, wait, func(ctx context.Context) error {
		// Re-read inside the lock: a reset that raised the bound since the caller listed it, or the phase
		// another holder finished meanwhile, is what counts.
		rec, err := db.PendingSiteReset(ctx, siteID)
		if err != nil || rec == nil {
			return err
		}
		if rec.EventsDoneAt == nil {
			out = PhaseOneDone
			return phaseOne(ctx, db, store, *rec)
		}
		if _, err := phaseTwo(ctx, db, store, *rec); errors.Is(err, errWaiting) {
			out = Waiting
			return nil
		} else if err != nil {
			return err
		}
		out = Completed
		return nil
	})
	return out, err
}

// FinishPhaseOneLocked finishes a pending reset's phase 1 if a crash left it unfinished. A page-rule
// rewrite window calls it inside its own hold of the site's events lock, before it reads: a window that
// read a pre-reset row and re-inserted it would stamp it above the reset's bound (its job start), and
// the row would escape the reset for good. Phase 2 is left to the deletion worker.
func FinishPhaseOneLocked(ctx context.Context, db *database.Client, store *eventstore.Store, siteID string) error {
	rec, err := db.PendingSiteReset(ctx, siteID)
	if err != nil || rec == nil || rec.EventsDoneAt != nil {
		return err
	}
	return phaseOne(ctx, db, store, *rec)
}
