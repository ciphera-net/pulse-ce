package retention

import (
	"context"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"github.com/ciphera/pulse-backend/internal/alerts"
	"github.com/ciphera/pulse-backend/internal/analytics/chjourneys"
	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/distributed"
	"github.com/ciphera/pulse-backend/internal/eventstore"
	"github.com/ciphera/pulse-backend/internal/metrics"
)

// * PurgeWorkerPoolConfig defines the parallelization settings for purging
type PurgeWorkerPoolConfig struct {
	// * MaxWorkers is the maximum number of concurrent purge workers
	// * Default: 5 (lower than aggregation to reduce database load)
	MaxWorkers int

	// * BatchSize is the number of rows to delete per batch
	// * Default: 1000 rows
	BatchSize int

	// * WorkerTimeout is the maximum time a single site purge can take
	// * Default: 10 minutes
	WorkerTimeout time.Duration
}

// * DefaultPurgeWorkerPoolConfig returns sensible defaults
func DefaultPurgeWorkerPoolConfig() PurgeWorkerPoolConfig {
	return PurgeWorkerPoolConfig{
		MaxWorkers:    5,
		BatchSize:     1000,
		WorkerTimeout: 10 * time.Minute,
	}
}

// * Purger runs periodically to delete raw events that exceed a site's data retention window.
// * Daily stats are preserved so historical charts remain intact after purge.
type Purger struct {
	db       *database.Client
	alerter  *alerts.Alerter
	interval time.Duration
	config   PurgeWorkerPoolConfig
	lock     *distributed.Lock // * Distributed lock for horizontal scaling (Fix 8.1)
}

// * purgeJob represents a single site's purge job
type purgeJob struct {
	siteID string
	cutoff time.Time
}

// * purgeResult represents the result of a single purge job
type purgeResult struct {
	siteID  string
	deleted int64
	err     error
}

// * NewPurger creates a retention purger that runs on the given interval.
func NewPurger(db *database.Client, interval time.Duration, alerter *alerts.Alerter) *Purger {
	return &Purger{
		db:       db,
		alerter:  alerter,
		interval: interval,
		config:   DefaultPurgeWorkerPoolConfig(),
		lock:     nil, // * No distributed lock by default (single instance)
	}
}

// * NewPurgerWithConfig creates a retention purger with custom worker pool config.
func NewPurgerWithConfig(db *database.Client, interval time.Duration, config PurgeWorkerPoolConfig, alerter *alerts.Alerter) *Purger {
	return &Purger{
		db:       db,
		alerter:  alerter,
		interval: interval,
		config:   config,
		lock:     nil, // * No distributed lock by default (single instance)
	}
}

// * NewPurgerWithLock creates a new purger with distributed locking
// * Use this when running multiple backend instances for horizontal scaling (Fix 8.1)
func NewPurgerWithLock(db *database.Client, interval time.Duration, lock *distributed.Lock, alerter *alerts.Alerter) *Purger {
	return &Purger{
		db:       db,
		alerter:  alerter,
		interval: interval,
		config:   DefaultPurgeWorkerPoolConfig(),
		lock:     lock,
	}
}

// * NewPurgerWithConfigAndLock creates a new purger with custom config and distributed locking
// * Use this when running multiple backend instances for horizontal scaling (Fix 8.1)
func NewPurgerWithConfigAndLock(db *database.Client, interval time.Duration, config PurgeWorkerPoolConfig, lock *distributed.Lock, alerter *alerts.Alerter) *Purger {
	return &Purger{
		db:       db,
		alerter:  alerter,
		interval: interval,
		config:   config,
		lock:     lock,
	}
}

// RunOnce runs one pass, as Start does at boot and on every tick (distributed lock included).
func (p *Purger) RunOnce(ctx context.Context) { p.runWithLock(ctx) }

// * Start begins the retention purge loop. It runs immediately on startup, then on the interval.
// * When running multiple instances, only one will hold the lock and perform purging
func (p *Purger) Start(ctx context.Context) {
	ticker := time.NewTicker(p.interval)
	defer ticker.Stop()

	// * Run immediately on start
	p.runWithLock(ctx)

	for {
		select {
		case <-ctx.Done():
			slog.Info("retention purger stopped")
			return
		case <-ticker.C:
			p.runWithLock(ctx)
		}
	}
}

// * runWithLock runs the purge with distributed locking if configured
// * This ensures only one instance runs purging when horizontally scaled (Fix 8.1)
func (p *Purger) runWithLock(ctx context.Context) {
	// * If no distributed lock configured, run directly (single instance mode)
	if p.lock == nil {
		p.purgeAll(ctx)
		return
	}

	// * Try to acquire distributed lock (30-minute TTL to prevent deadlocks - purging can take longer)
	lockName := "retention:purge"
	ttl := 30 * time.Minute

	owner, err := p.lock.Acquire(ctx, lockName, ttl)
	if err != nil {
		slog.Error("failed to acquire retention lock", "error", err)
		return
	}

	if owner == "" {
		slog.Info("another instance is running retention purge, skipping this cycle")
		return
	}

	// * Execute purge
	p.purgeAll(ctx)

	// * Release the lock (only if we still own it)
	if err := p.lock.Release(ctx, lockName, owner); err != nil {
		slog.Error("failed to release retention lock", "error", err)
	}
}

func (p *Purger) purgeAll(ctx context.Context) {
	sites, err := p.db.ListSitesWithRetention(ctx)
	if err != nil {
		slog.Error("retention purger failed to list sites", "error", err)
		return
	}

	if len(sites) == 0 {
		return
	}

	slog.Info("retention purger starting cleanup", "siteCount", len(sites))
	startTime := time.Now()

	// Step 1 (expired-partition dropping) was REMOVED 04-08-2026 and now belongs solely to
	// internal/partition.Manager.
	//
	// WHY. This purger and the partition manager both called the same four
	// drop_expired_partitions* SQL functions, with the same maxRetention derived from the
	// same ListSitesWithRetention query, on their own 24h tickers. The SQL is idempotent so
	// the duplication never corrupted anything — but one broken function produced TWO alerts
	// from two workers, and the two implementations had silently drifted (this one continued
	// past a failure; the manager's returned early, so a failure on the first table skipped
	// the rest).
	//
	// The partition manager owns it because it owns the whole partition lifecycle: it CREATES
	// the upcoming partitions in the same pass, and it is the only one that handles the
	// quarantine partitions. Dropping here while creating there split one invariant across
	// two files. The manager's early-return has been fixed as part of this change, so the
	// behaviour retained is the better of the two.
	//
	// Row-level retention — journey data, bunny rows, pagespeed checks — remains this
	// purger's job (steps 3-5 below). See
	// an internal note §10.5.

	// * Step 2: Process sites in parallel using worker pool with batch deletion
	// * This handles any remaining data in old tables or edge cases
	totalDeleted := p.purgeSitesParallel(ctx, sites)

	// * Step 3: Purge expired journey data (the ClickHouse Journeys store)
	p.purgeJourneysClickHouse(ctx, sites)

	// * Step 4: Purge expired BunnyCDN data (bunny_data rows older than retention window)
	p.purgeExpiredBunnyData(ctx, sites)

	// * Step 5: Purge expired Performance checks (performance_checks rows older than retention window)
	p.purgeExpiredPerformanceChecks(ctx, sites)

	elapsed := time.Since(startTime)
	if totalDeleted > 0 {
		slog.Info("retention purger completed", "elapsed", elapsed, "purgedEvents", totalDeleted)
	} else {
		slog.Info("retention purger completed, no events to purge", "elapsed", elapsed)
	}
}

// journeysRetentionLockWait bounds how long the retention pass waits for a day write of the same
// site (database/journeys_lock.go). A day write holds the lock for seconds; past this the site's
// purge is counted as failed and runs again on the next daily pass.
const journeysRetentionLockWait = 5 * time.Minute

// purgeJourneysClickHouse is the journey step (PUL-17), run when the journeys writer is installed
// (with none, Journeys are stored nowhere): the per-site retention cutoff on the Journeys store —
// its only store since the Postgres session_flows / path_transitions were retired — then two
// whole-store passes a foreign key and in-place deletes would otherwise give: garbage-collecting
// the generations a replaced, reset or rebuilt-to-empty day left behind
// (chjourneys.Store.GCSuperseded), and deleting the rows of every site that no longer exists (the
// store has no foreign key to `sites`, so nothing removes them when the site, its account or its
// organisation is deleted). Each per-site step runs under the site's Journeys lock, like every
// other writer of the site's Journeys (database/journeys_lock.go). A failure is counted and
// alerted, and never stops the rest of the pass.
func (p *Purger) purgeJourneysClickHouse(ctx context.Context, sites []*database.SiteRetentionInfo) {
	w := chjourneys.CurrentWriter()
	if w == nil {
		return
	}
	fail := func(step, what string, err error) {
		slog.Error("failed to purge journey data on clickhouse", "step", what, "error", err)
		metrics.RetentionPurgeFailures.WithLabelValues(step).Inc()
		metrics.JourneysCHWriteFailures.Inc()
		p.alerter.Fire(alerts.Alert{
			Type:     alerts.RetentionPurgeFailed,
			Severity: alerts.Error,
			Title:    "Retention purge failed",
			Details:  fmt.Sprintf("Failed to purge journey data on ClickHouse (%s): %v", what, err),
		})
	}

	for _, site := range sites {
		if site.DataRetentionMonths == 0 {
			continue
		}
		// * The store takes this instant's calendar date as the cutoff day.
		cutoff := time.Now().AddDate(0, -site.DataRetentionMonths, 0)
		var deleted uint64
		err := p.db.WithJourneysSiteLock(ctx, site.ID, journeysRetentionLockWait, func(ctx context.Context) error {
			var err error
			deleted, err = w.PurgeRetention(ctx, site.ID, cutoff)
			return err
		})
		if err != nil {
			fail("journey_clickhouse", "retention "+site.ID, err)
		} else if deleted > 0 {
			slog.Info("purged expired journey data on clickhouse", "siteID", site.ID, "deleted", deleted)
		}
	}

	if deleted, err := w.GCSuperseded(ctx); err != nil {
		fail("journey_clickhouse_gc", "superseded generations", err)
	} else if deleted > 0 {
		slog.Info("garbage-collected superseded journey generations on clickhouse", "deleted", deleted)
	}

	ids, err := w.SiteIDs(ctx)
	if err != nil {
		fail("journey_clickhouse_gc", "list sites", err)
		return
	}
	if len(ids) == 0 {
		return
	}
	// * A site soft-deleted but not yet purged still has its sites row and keeps its Journeys
	// * until the soft-delete purger removes the row.
	existing, err := p.db.GetSiteTimezones(ctx, ids)
	if err != nil {
		fail("journey_clickhouse_gc", "existing sites", err)
		return
	}
	for _, id := range ids {
		if _, ok := existing[id]; ok {
			continue
		}
		var deleted uint64
		err := p.db.WithJourneysSiteLock(ctx, id, journeysRetentionLockWait, func(ctx context.Context) error {
			var err error
			deleted, err = w.PurgeSite(ctx, id)
			return err
		})
		if err != nil {
			fail("journey_clickhouse_gc", "deleted site "+id, err)
		} else {
			slog.Info("purged a deleted site's journey data on clickhouse", "siteID", id, "deleted", deleted)
		}
	}
}

// * purgeSitesParallel processes site purges in parallel using a worker pool
// * Returns the total number of events deleted
func (p *Purger) purgeSitesParallel(ctx context.Context, sites []*database.SiteRetentionInfo) int64 {
	now := time.Now().UTC()

	// * Create jobs channel and results channel
	jobs := make(chan purgeJob, len(sites))
	results := make(chan purgeResult, len(sites))

	// * Start worker pool
	var wg sync.WaitGroup
	for i := 0; i < p.config.MaxWorkers; i++ {
		wg.Add(1)
		go p.worker(ctx, &wg, jobs, results)
	}

	// * Close results channel when all workers are done
	go func() {
		wg.Wait()
		close(results)
	}()

	// * Generate jobs for each site
	go func() {
		for _, s := range sites {
			// * One definition with the rollup writer's freeze (database.EventsRetentionCutoff).
			cutoff := database.EventsRetentionCutoff(s.DataRetentionMonths, now)

			job := purgeJob{
				siteID: s.ID,
				cutoff: cutoff,
			}
			jobs <- job
		}
		close(jobs)
	}()

	// * Collect results
	var totalDeleted int64
	successCount := 0
	errorCount := 0

	for result := range results {
		if result.err != nil {
			errorCount++
			slog.Error("retention purger failed to purge site", "siteID", result.siteID, "error", result.err)
		} else {
			successCount++
			totalDeleted += result.deleted
			if result.deleted > 0 {
				slog.Info("retention purger purged events", "siteID", result.siteID, "count", result.deleted)
			}
		}
	}

	if errorCount > 0 {
		slog.Warn("retention purger completed with errors", "succeeded", successCount, "failed", errorCount)
	}

	return totalDeleted
}

// * worker processes purge jobs from the jobs channel
func (p *Purger) worker(ctx context.Context, wg *sync.WaitGroup, jobs <-chan purgeJob, results chan<- purgeResult) {
	defer wg.Done()

	for job := range jobs {
		// * Create a timeout context for each job
		jobCtx, cancel := context.WithTimeout(ctx, p.config.WorkerTimeout)

		// * Record the boundary BEFORE deleting (migration 217): the rollup writer never recomputes a day
		// * whose events this purge may have removed, even after the site's retention is raised later.
		// * No record, no delete: a purge the writer does not know about is exactly how preserved
		// * aggregates got overwritten with zeros (round-3 reviews, 02-10-2026).
		if wmErr := p.db.RecordEventsPurgedBefore(jobCtx, job.siteID, job.cutoff); wmErr != nil {
			slog.Error("failed to record the retention watermark; purge skipped for this site until it succeeds", "siteID", job.siteID, "error", wmErr)
			metrics.RetentionPurgeFailures.WithLabelValues("retention_watermark").Inc()
			results <- purgeResult{siteID: job.siteID, err: wmErr}
			cancel()
			continue
		}

		deleted, err := p.purgeSiteEvents(jobCtx, job)

		// * visit_rollup and the visitor presence tables (migrations 208/214) were purged here, on the
		// * same cutoff, until the Visitors surface moved to per-day state and they were retired
		// * (09/10-10-2026): per-day state's own rows follow retention through the rebuild of a day
		// * whose events this purge removes (an internal note §7).

		results <- purgeResult{
			siteID:  job.siteID,
			deleted: deleted,
			err:     err,
		}

		cancel() // * Clean up timeout context
	}
}

// siteEventsLockWait bounds how long a site's purge waits for a ClickHouse page-rule rewrite window of
// the same site (database.WithSiteEventsLock). Past it the site's purge fails this pass and runs again
// on the next: the watermark is already recorded, so readers and the rollup writer already treat the
// range as gone.
const siteEventsLockWait = 5 * time.Minute

// purgeSiteEvents deletes one site's events older than its cutoff from the system of record — ONE
// path per call (Phase 4 step 6, an internal note §4A.11):
//
//   - Postgres `events` while it is the system of record (INGEST_TARGET=postgres): batched deletes,
//     which pulse-cdc carries to pulse.events as tombstones with dirty markers.
//   - pulse.events once ClickHouse is (eventstore.Resolve non-nil): the lightweight-delete primitive,
//     under the site's events lock so a page-rule rewrite cannot re-insert what it masks.
//
// Either way the caller has recorded the cutoff first (RecordEventsPurgedBefore), so a crash between
// the record and the delete is finished by the next pass, and the per-day state pass
// (daystatebuilder.PurgeSiteRetention) deletes no events of its own.
func (p *Purger) purgeSiteEvents(ctx context.Context, job purgeJob) (int64, error) {
	// * ClickHouse declared the system of record with no store installed yet (a boot-order fault) is
	// * a failed purge, retried next pass — never the Postgres delete (eventstore.Resolve).
	store, err := eventstore.Resolve()
	if err != nil {
		return 0, err
	}
	if store != nil {
		n, err := store.DeleteSiteEventsBefore(ctx, job.siteID, job.cutoff, func(ctx context.Context, fn func(ctx context.Context) error) error {
			return p.db.WithSiteEventsLock(ctx, job.siteID, siteEventsLockWait, fn)
		})
		if err != nil {
			return int64(n), err
		}
		// * After the cut the hold is the conviction (database/conviction_cut.go): a hold whose whole
		// * range retention just deleted hides nothing and goes with its rows, as the Postgres
		// * purge's per-batch hold sync removes it before the cut.
		if _, err := p.db.DeleteSessionHoldsBefore(ctx, job.siteID, job.cutoff); err != nil {
			return int64(n), err
		}
		return int64(n), nil
	}
	// * Use batch deletion for better performance and shorter locks
	return p.db.PurgeExpiredEventsBatch(ctx, job.siteID, job.cutoff, p.config.BatchSize)
}

// * purgeExpiredBunnyData deletes bunny_data rows older than each site's retention window
func (p *Purger) purgeExpiredBunnyData(ctx context.Context, sites []*database.SiteRetentionInfo) {
	for _, site := range sites {
		if site.DataRetentionMonths == 0 {
			continue
		}
		cutoff := time.Now().AddDate(0, -site.DataRetentionMonths, 0)
		if err := p.db.PurgeBunnyDataBefore(ctx, site.ID, cutoff); err != nil {
			slog.Error("failed to purge bunny data", "error", err, "site_id", site.ID, "component", "retention")
			metrics.RetentionPurgeFailures.WithLabelValues("bunny").Inc()
			p.alerter.Fire(alerts.Alert{
				Type:     alerts.RetentionPurgeFailed,
				Severity: alerts.Error,
				Title:    "Retention purge failed",
				Details:  fmt.Sprintf("Failed to purge Bunny data for site %s: %v", site.ID, err),
			})
		}
	}
}

// * purgeExpiredPerformanceChecks deletes performance_checks older than the site's retention window
func (p *Purger) purgeExpiredPerformanceChecks(ctx context.Context, sites []*database.SiteRetentionInfo) {
	for _, site := range sites {
		if site.DataRetentionMonths == 0 {
			continue
		}
		cutoff := time.Now().AddDate(0, -site.DataRetentionMonths, 0)
		deleted, err := p.db.DeleteExpiredPerformanceChecks(ctx, site.ID, cutoff)
		if err != nil {
			slog.Error("failed to purge pagespeed checks", "error", err, "site_id", site.ID, "component", "retention")
			metrics.RetentionPurgeFailures.WithLabelValues("pagespeed").Inc()
			p.alerter.Fire(alerts.Alert{
				Type:     alerts.RetentionPurgeFailed,
				Severity: alerts.Error,
				Title:    "Retention purge failed",
				Details:  fmt.Sprintf("Failed to purge Performance checks for site %s: %v", site.ID, err),
			})
			continue
		}
		if deleted > 0 {
			slog.Info("purged expired pagespeed checks", "siteID", site.ID, "deleted", deleted)
		}
	}
}
