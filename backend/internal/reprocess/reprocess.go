// Package reprocess is the single trigger for a page-rule reprocess pass, shared by the sites API
// handler (a manual rule or auto-group toggle change) and the path-cardinality job's newly learned
// parent (PULSE-128, design §3.3). It exists as its own package — rather than living in
// internal/pagerules alongside Reprocessor, or in internal/pathcardinality alongside the learning
// job — because it needs internal/aggregator to rebuild page_daily, and internal/aggregator
// already imports internal/database, which internal/pagerules is imported BY (Site.ParsedPageRules
// etc.): internal/pagerules importing internal/aggregator would be a cycle.
package reprocess

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sort"
	"time"

	"github.com/ciphera/pulse-backend/internal/aggregator"
	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/eventstore"
	"github.com/ciphera/pulse-backend/internal/journeys"
	"github.com/ciphera/pulse-backend/internal/pagerules"
	"github.com/ciphera/pulse-backend/internal/sitereset"
)

// Trigger reprocesses one site's events under the given rules and rebuilds page_daily and Journeys for the
// same window the reprocessor rewrote, under a per-site Postgres advisory lock (design §3.3): a
// manual rule edit and the path-cardinality job's newly learned parent can never run two passes
// over the same site's events at once. It is synchronous — a caller that wants this off the
// request path runs it in its own goroutine (see internal/api/sites.go's UpdateSiteHandler); the
// path-cardinality job calls it inline, already off its own hourly tick.
//
// firstEventAt is the site's own database.Site.FirstEventAt — the install-health timestamp
// already written per event-buffer flush, reused here rather than a new query. It matters only
// when retentionMonths <= 0 ("keep forever"): see the page_daily bound below.
//
// Returns (ran, err). ran is false exactly when another reprocess of this site was already in
// flight and this call skipped — the ordinary case (design §3.3's "no concurrent runs"), not a
// failure: whichever pass is already running will reflect the rules that were current when it
// started, and a caller that changed the rules again after that pass started will trigger its own
// pass once the lock frees. Callers that need to know whether THEIR rules/learned list was
// actually applied (internal/pathcardinality/learn.go's retry bookkeeping) must treat
// ran=false the same as an error: nothing of theirs ran, so nothing should be marked done.
//
// Journeys (the ClickHouse Journeys store) are rebuilt too, for the same window and under the
// same lock (PULSE-131): the forward journeys.FlowAggregator writes each site-local day once and
// never revisits it, so without this a rule or learned-parent change left the entry/exit paths and
// the transition Sankey on the OLD paths forever. journeys.RebuildRange replaces only days whose
// raw events still exist and that the forward aggregator has already written; see its bounds.
func Trigger(ctx context.Context, db *database.Client, siteID string, rules []pagerules.Rule, learned []pagerules.LearnedDynamicParent, autoGroup bool, retentionMonths int, firstEventAt *time.Time) (ran bool, err error) {
	release, acquired, err := db.TryPageRulesReprocessLock(ctx, siteID)
	if err != nil {
		return false, fmt.Errorf("reprocess trigger: lock: %w", err)
	}
	if !acquired {
		slog.Info("page rules reprocess already running for this site, skipping", "siteID", siteID)
		return false, nil
	}
	defer release()

	// * 🔴 ONE system of record per call (Phase 4 step 6, an internal note
	// * 09-10-2026-phase4-ingest-design.md §4A.11). Once ClickHouse is it (INGEST_TARGET=clickhouse,
	// * eventstore.Current non-nil) the rewrite acts on pulse.events and Postgres `events` is never
	// * touched; until then it is the other way round and pulse-cdc carries the UPDATEs. Declared
	// * but not installed yet (a boot-order fault) is a refusal, never the Postgres rewrite: ran=false,
	// * so the caller retries it (eventstore.Resolve).
	store, err := eventstore.Resolve()
	if err != nil {
		return false, fmt.Errorf("reprocess trigger: %w", err)
	}
	if store != nil {
		return true, rewriteOnClickHouse(ctx, db, store, siteID, rules, learned, autoGroup, retentionMonths)
	}

	reprocessor := pagerules.NewReprocessor(db.GetDB())
	reprocessor.Run(ctx, siteID, rules, autoGroup, learned, retentionMonths)

	// * The exact window the reprocessor just rewrote (see Reprocessor.Run's own cutoff), so
	// * page_daily is rebuilt for precisely what changed and nothing more.
	//
	// * retentionMonths <= 0 ("keep forever") makes pagerules.RetentionCutoff return the ZERO
	// * time.Time — correct as a single `timestamp >= $cutoff` predicate (what Reprocessor.Run
	// * just used), but RecomputeRange below walks [from, to] one CALENDAR DAY at a time, so
	// * handing it a year-1 "from" would loop for the better part of a million years instead of
	// * rebuilding anything. Bound it to the site's actual earliest event instead: nothing
	// * before that can have a page_daily row to rebuild in the first place.
	rebuildFrom := pagerules.RetentionCutoff(retentionMonths)
	fromIsMidDay := true // * a retention cutoff falls at an arbitrary instant; see journeys.RebuildRange.
	if retentionMonths <= 0 {
		if firstEventAt == nil || firstEventAt.IsZero() {
			// * No events yet (an install that has never sent one) — nothing for page_daily to
			// * rebuild. Not an error: the reprocessor above still ran over an empty window.
			return true, nil
		}
		rebuildFrom = *firstEventAt
		fromIsMidDay = false // * nothing precedes a site's first event: its day is complete.
	}
	agg := aggregator.NewAggregator(db, 0)
	rebuildTo := time.Now()
	if _, err := agg.RecomputeRange(ctx, siteID, rebuildFrom, rebuildTo); err != nil {
		return true, fmt.Errorf("reprocess trigger: rebuild page_daily: %w", err)
	}
	if _, err := journeys.RebuildRange(ctx, db, siteID, rebuildFrom, fromIsMidDay); err != nil {
		return true, fmt.Errorf("reprocess trigger: rebuild journeys: %w", err)
	}

	// * PULSE-182 fix-round decision 4: rollups are no longer threaded through aggregateSite (see
	// * internal/aggregator/aggregator.go, reverted to origin/main), so the RecomputeRange call
	// * above costs exactly what it cost before this feature existed — ONLY page_daily. The
	// * dashboard rollups for the same window are instead marked DIRTY, one cheap batched UPSERT,
	// * never rewritten inline here: the RollupWriter picks them up on its own schedule,
	// * prioritised ahead of an ordinary closed-day rewrite (rollup_writer.go). Best-effort: a
	// * failure here does not fail Trigger's primary page_daily/journeys guarantee, because losing
	// * a dirty mark costs staleness until the next conviction-driven pass or a manual backfill,
	// * not incorrect data.
	if err := aggregator.MarkRollupsDirtyForRange(ctx, db, siteID, rebuildFrom, rebuildTo); err != nil {
		slog.Error("reprocess trigger: failed to mark dashboard rollups dirty", "siteID", siteID, "error", err)
	}

	return true, nil
}

// siteEventsLockWait bounds how long one rewrite window waits for a deletion of the same site (a
// retention delete of the largest site is measured in §4A.11). Past it the reprocess fails and is
// retried like any other failure: a learned parent's on the next hourly pass, a manual edit's on the
// next edit.
const siteEventsLockWait = 5 * time.Minute

// rewriteOnClickHouse is Trigger's path once ClickHouse is the system of record: the rewrite reads and
// re-inserts pulse.events and dirty-marks the days it changed, and the per-day state builder rebuilds
// what it derives from them.
//
// 🔑 page_daily (the Pages trend, the decay watcher) and Journeys are rebuilt here for the site-local days
// the rewritten rows reach (rebuildChangedDays, R90, 10-12-2026): both read pulse.events since their
// surfaces moved onto ClickHouse, and neither writer revisits a closed day on its own, so until then a
// rule edit left every past day of both on the old paths. Only the changed days, never the window: a
// rewrite of a site with years of history changes a handful of days.
//
// 🔑 The rollups are the exception: the rollup writer keeps running after the cut (the funnels kind,
// pulse.funnel_daily, read by every saved-funnel view), computes from pulse.events, and its readers
// serve a confirmed day whether or not it is dirty. So before each window's rewritten rows are written,
// the days they reach are dirty-marked for every registered kind (aggregator.
// MarkRollupsDirtyForChangedRows through eventstore.BeforeChange): the writer recomputes them from the
// new paths. Marked before the write, so a failure stops the rewrite instead of losing the mark, and a
// retry marks again. Design §4A.14, "The funnels rollup kind after the cut".
//
// The window starts at the later of the retention cutoff and what retention has already recorded as
// purged (site_retention_state, migration 217): a rewrite never touches rows the purge owns.
func rewriteOnClickHouse(ctx context.Context, db *database.Client, store *eventstore.Store, siteID string, rules []pagerules.Rule, learned []pagerules.LearnedDynamicParent, autoGroup bool, retentionMonths int) error {
	from := pagerules.RetentionCutoff(retentionMonths)
	purged, err := database.RollupsFrozenBefore(ctx, db.GetDB(), siteID, time.Now())
	if err != nil {
		return fmt.Errorf("reprocess trigger: purge watermark: %w", err)
	}
	if purged.After(from) {
		from = purged
	}
	// Each window's hold first finishes a site reset a crash left half done (internal/sitereset): a
	// window that read a pre-reset row would re-insert it with this job's version, above the reset's
	// bound, and the row would outlive the reset. Inside the hold no reset can be running, so a pending
	// first phase is always an unfinished one.
	lock := func(ctx context.Context, fn func(ctx context.Context) error) error {
		return db.WithSiteEventsLock(ctx, siteID, siteEventsLockWait, func(ctx context.Context) error {
			if err := sitereset.FinishPhaseOneLocked(ctx, db, store, siteID); err != nil {
				return fmt.Errorf("finish a pending site reset first: %w", err)
			}
			return fn(ctx)
		})
	}
	start := time.Now()
	markRollups := func(ctx context.Context, firstHour, lastHour time.Time) error {
		return aggregator.MarkRollupsDirtyForChangedRows(ctx, db, siteID, firstHour, lastHour)
	}
	res, err := store.RewritePageRules(ctx, siteID, from, rules, autoGroup, learned, lock, markRollups)
	if err != nil {
		err = fmt.Errorf("reprocess trigger: rewrite on clickhouse: %w", err)
	} else {
		slog.Info("page rules reprocessing complete (clickhouse)", "siteID", siteID, "windows", res.Windows,
			"windowsChanged", res.WindowsChanged, "keysChanged", res.KeysChanged, "rows", res.Rows,
			"buckets", res.Buckets, "duration", time.Since(start))
	}
	// * The windows written before a failure changed their days too, and a retry would find nothing left to change
	// * in them: their days are rebuilt now, whatever the rest did.
	return errors.Join(err, rebuildChangedDays(ctx, db, siteID, res.ChangedHours, from, lock))
}

// rebuildChangedDays rebuilds page_daily and Journeys for the site-local days that hours (the UTC hour starts holding a
// rewritten row, eventstore.RewriteResult.ChangedHours) reach, from the rewritten rows.
//
//   - A day that starts before from, the rewrite window's start, is left alone: its rows before from are the purge's
//     (gone or going), and recomputing it would write a partial day over the one kept (the rollups' frozen-day rule,
//     aggregator.ErrRollupDayFrozen).
//   - page_daily is rebuilt one day at a time under lock, the site's events lock the rewrite windows hold (and its
//     finish of a reset left half done): a site reset deletes the site's page_daily under the same lock, so a day read
//     before a reset cannot be written after it.
//   - Journeys go through journeys.RebuildDays, whose writes take the site's Journeys lock, and NOT under the events
//     lock: a reset that clears Journeys takes the Journeys lock first and the events lock inside it
//     (api.resetSiteDataLocked), so holding them the other way round would make the two wait on each other until the
//     reset's lock timeout.
//
// A day that fails does not stop the others; the errors come back together.
func rebuildChangedDays(ctx context.Context, db *database.Client, siteID string, hours []time.Time, from time.Time,
	lock func(ctx context.Context, fn func(ctx context.Context) error) error) error {
	if len(hours) == 0 {
		return nil
	}
	tzs, err := db.GetSiteTimezones(ctx, []string{siteID})
	if err != nil {
		return fmt.Errorf("reprocess trigger: site timezone: %w", err)
	}
	days := changedDays(hours, siteLocation(tzs[siteID]), from)
	if len(days) == 0 {
		return nil
	}
	agg := aggregator.NewAggregator(db, 0)
	var errs []error
	pageDays := 0
	for _, d := range days {
		if err := lock(ctx, func(ctx context.Context) error {
			_, err := agg.RecomputeRange(ctx, siteID, d, d)
			return err
		}); err != nil {
			errs = append(errs, fmt.Errorf("reprocess trigger: rebuild page_daily %s: %w", d.Format("2006-01-02"), err))
			continue
		}
		pageDays++
	}
	journeyDays, err := journeys.RebuildDays(ctx, db, siteID, days)
	if err != nil {
		errs = append(errs, fmt.Errorf("reprocess trigger: rebuild journeys: %w", err))
	}
	slog.Info("page rules reprocessing: rebuilt the changed days", "siteID", siteID, "days", len(days),
		"pageDailyDays", pageDays, "journeyDays", journeyDays)
	return errors.Join(errs...)
}

// changedDays are the site-local days (loc) the UTC hours reach, as civil dates in ascending order: the day of each
// hour's start and of its last instant (an hour of a zone half an hour off UTC spans two days), leaving out every day
// that starts before from.
func changedDays(hours []time.Time, loc *time.Location, from time.Time) []time.Time {
	seen := map[time.Time]bool{}
	var out []time.Time
	add := func(t time.Time) {
		l := t.In(loc)
		day := time.Date(l.Year(), l.Month(), l.Day(), 0, 0, 0, 0, loc)
		if day.Before(from) {
			return
		}
		civil := time.Date(l.Year(), l.Month(), l.Day(), 0, 0, 0, 0, time.UTC)
		if !seen[civil] {
			seen[civil] = true
			out = append(out, civil)
		}
	}
	for _, h := range hours {
		add(h)
		add(h.Add(time.Hour - time.Nanosecond))
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Before(out[j]) })
	return out
}

// siteLocation is the site's zone, UTC when it has none or names one that does not load, as the writers read it.
func siteLocation(tz string) *time.Location {
	if tz == "" {
		return time.UTC
	}
	if l, err := time.LoadLocation(tz); err == nil {
		return l
	}
	return time.UTC
}
