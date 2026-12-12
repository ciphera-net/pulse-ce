package journeys

import (
	"context"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"github.com/ciphera/pulse-backend/internal/analytics"
	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/distributed"
	"github.com/ciphera/pulse-backend/internal/metrics"
)

const (
	maxWorkers    = 10
	workerTimeout = 5 * time.Minute
	lockName      = "journeys:flow-aggregator"
	lockTTL       = 30 * time.Minute

	// * initialBackfillDays is how far back a site with NO completed day yet (a brand-new site, or
	// * one this build has never run for) is first backfilled: yesterday and the 29 days before it,
	// * 30 calendar days total.
	initialBackfillDays = 30
)

// * FlowAggregator processes raw pageview events into each site-local day's session flows and path
// * transitions, written to the Journeys store on ClickHouse (internal/analytics/chjourneys, the
// * only store since the Postgres session_flows / path_transitions were retired, PUL-17), and records
// * each day complete in journey_day_state. It runs hourly, following the same pattern as the stats
// * aggregator. cmd/server starts it only when the journeys writer is installed.
type FlowAggregator struct {
	db       *database.Client
	interval time.Duration
	lock     *distributed.Lock
}

// * flowJob represents a single site+day aggregation job.
type flowJob struct {
	siteID    string
	dayStart  time.Time
	dayEnd    time.Time
	dayString string
}

// * flowResult represents the outcome of a single flow aggregation job.
type flowResult struct {
	siteID string
	date   string
	err    error
}

// * NewFlowAggregator creates a new flow aggregator without distributed locking.
func NewFlowAggregator(db *database.Client, interval time.Duration) *FlowAggregator {
	return &FlowAggregator{
		db:       db,
		interval: interval,
		lock:     nil,
	}
}

// * NewFlowAggregatorWithLock creates a new flow aggregator with distributed locking.
// * Use this when running multiple backend instances for horizontal scaling.
func NewFlowAggregatorWithLock(db *database.Client, interval time.Duration, lock *distributed.Lock) *FlowAggregator {
	return &FlowAggregator{
		db:       db,
		interval: interval,
		lock:     lock,
	}
}

// RunOnce runs one pass, as Start does at boot and on every tick (distributed lock included).
func (f *FlowAggregator) RunOnce(ctx context.Context) { f.runWithLock(ctx) }

// * Start starts the flow aggregation worker.
// * It runs immediately on start and then on the configured interval.
func (f *FlowAggregator) Start(ctx context.Context) {
	ticker := time.NewTicker(f.interval)
	defer ticker.Stop()

	// * Run immediately on start
	f.runWithLock(ctx)

	// * Then run on interval
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			f.runWithLock(ctx)
		}
	}
}

// * runWithLock runs the flow aggregation with distributed locking if configured.
func (f *FlowAggregator) runWithLock(ctx context.Context) {
	if f.lock == nil {
		f.run(ctx)
		return
	}

	owner, err := f.lock.Acquire(ctx, lockName, lockTTL)
	if err != nil {
		slog.Error("failed to acquire flow aggregator lock", "error", err)
		return
	}

	if owner == "" {
		slog.Info("another instance is running flow aggregation, skipping this cycle")
		return
	}

	// * Start lock renewal goroutine to prevent TTL expiry during long runs
	renewCtx, cancelRenew := context.WithCancel(ctx)
	defer cancelRenew()

	go func() {
		renewInterval := lockTTL / 3
		ticker := time.NewTicker(renewInterval)
		defer ticker.Stop()
		for {
			select {
			case <-renewCtx.Done():
				return
			case <-ticker.C:
				if err := f.lock.Extend(renewCtx, lockName, owner, lockTTL); err != nil {
					slog.Error("failed to extend flow aggregator lock", "error", err)
					return
				}
				slog.Debug("flow aggregator lock renewed")
			}
		}
	}()

	f.run(ctx)

	cancelRenew()

	if err := f.lock.Release(ctx, lockName, owner); err != nil {
		slog.Error("failed to release flow aggregator lock", "error", err)
	}
}

// * run performs the flow aggregation cycle across all sites.
func (f *FlowAggregator) run(ctx context.Context) {
	startTime := time.Now()
	slog.Info("starting flow aggregation")

	// * Day boundaries computed per-site using each site's local timezone.
	utcNow := time.Now().UTC()

	// * Deliberately NOT filtered on `excluded` — see the same note in
	// * internal/aggregator/aggregator.go. This picks which SITES to process; the
	// * event filtering belongs in processDay. Filtering here would silently drop
	// * sites whose recent traffic is entirely excluded.
	siteIDs, err := activeSiteIDsEver(ctx, f.db)
	if err != nil {
		slog.Error("flow aggregator: failed to query sites", "error", err)
		return
	}

	if len(siteIDs) == 0 {
		slog.Info("flow aggregation: no sites found, skipping")
		return
	}

	siteTimezones, err := f.db.GetSiteTimezones(ctx, siteIDs)
	if err != nil {
		slog.Warn("flow aggregator: failed to load timezones, using UTC", "error", err)
		siteTimezones = make(map[string]string)
	}

	// * One queue per site, each in ascending calendar order (buildJobsForSite's forward range) —
	// * see worker's own comment for why a site's queue is dispatched as a unit rather than
	// * flattened into one shared channel of individual days.
	var siteQueues [][]flowJob
	totalJobs := 0
	for _, siteID := range siteIDs {
		tz := siteTimezones[siteID]
		if tz == "" {
			tz = "UTC"
		}
		loc, err := time.LoadLocation(tz)
		if err != nil {
			loc = time.UTC
		}

		localNow := utcNow.In(loc)
		yesterday := time.Date(localNow.Year(), localNow.Month(), localNow.Day(), 0, 0, 0, 0, loc).AddDate(0, 0, -1)

		siteJobs, err := buildJobsForSite(ctx, f.db, siteID, loc, yesterday)
		if err != nil {
			slog.Error("flow aggregator: failed to build jobs for site", "siteID", siteID, "error", err)
			continue
		}
		if len(siteJobs) == 0 {
			continue
		}
		siteQueues = append(siteQueues, siteJobs)
		totalJobs += len(siteJobs)
	}

	if totalJobs == 0 {
		slog.Info("flow aggregation: all sites up to date", "sites", len(siteIDs))
		return
	}

	// * Scale workers based on the number of SITES with pending work, capped at maxWorkers — the
	// * unit of concurrency is now a site's whole queue, not an individual day (PULSE-284 round 2,
	// * pulse-backend#992): see siteQueue's comment.
	workers := len(siteQueues)
	if workers > maxWorkers {
		workers = maxWorkers
	}

	slog.Info("flow aggregation: processing", "jobs", totalJobs, "siteQueues", len(siteQueues), "workers", workers, "sites", len(siteIDs))

	queuesCh := make(chan []flowJob, len(siteQueues))
	results := make(chan flowResult, totalJobs)

	// * Start worker pool
	var wg sync.WaitGroup
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go f.worker(ctx, &wg, queuesCh, results)
	}

	// * Close results channel when all workers are done
	go func() {
		wg.Wait()
		close(results)
	}()

	// * Send one site's whole queue at a time
	go func() {
		for _, q := range siteQueues {
			queuesCh <- q
		}
		close(queuesCh)
	}()

	// * Collect results
	successCount := 0
	errorCount := 0
	for result := range results {
		if result.err != nil {
			errorCount++
			slog.Error("flow aggregator: failed to process day", "siteID", result.siteID, "date", result.date, "error", result.err)
		} else {
			successCount++
		}
	}

	slog.Info("flow aggregation cycle completed",
		"duration", time.Since(startTime).Round(time.Millisecond),
		"sites", len(siteIDs),
		"succeeded", successCount,
		"failed", errorCount,
	)
}

// buildJobsForSite computes the flowJobs run() should run for ONE site this cycle: the forward
// range, from the site-local day after its last COMPLETED day (journey_day_state) through
// site-local yesterday — or, for a site with no completed day, the initialBackfillDays before
// yesterday.
//
// No day behind the watermark is ever re-queued. Until PUL-17 retired the Postgres tables, a gap
// scan (database.GetIncompleteFlowDays) re-offered any day holding session_flows rows with no
// completion record — the shape a pre-atomic run that timed out part-way left behind. A day of the
// ClickHouse store is atomic through its pointer (a write that fails part-way publishes nothing),
// and worker() never lets a later day of a site complete before an earlier one, so a day behind
// the watermark is complete by construction.
//
// Pulled out of run() as its own function so the resume arithmetic is directly testable without
// controlling time.Now(): in particular, that a day boundary is computed in the site's OWN
// location — never a UTC-shifted approximation of it — and that the resume point survives a DST
// transition (loc.AddDate on a time built from Y/M/D components in loc always lands on the
// intended calendar day, 23 or 25 real hours later as the transition dictates).
func buildJobsForSite(ctx context.Context, db *database.Client, siteID string, loc *time.Location, yesterday time.Time) ([]flowJob, error) {
	lastCompleted, err := db.GetLastCompletedFlowDate(ctx, siteID)
	if err != nil {
		return nil, fmt.Errorf("last completed flow date: %w", err)
	}

	var startDate time.Time
	if lastCompleted.IsZero() {
		startDate = yesterday.AddDate(0, 0, -(initialBackfillDays - 1))
	} else {
		startDate = time.Date(lastCompleted.Year(), lastCompleted.Month(), lastCompleted.Day(), 0, 0, 0, 0, loc).AddDate(0, 0, 1)
	}

	var jobs []flowJob
	for d := startDate; !d.After(yesterday); d = d.AddDate(0, 0, 1) {
		jobs = append(jobs, flowJob{siteID: siteID, dayStart: d, dayEnd: d.AddDate(0, 0, 1), dayString: d.Format("2006-01-02")})
	}
	return jobs, nil
}

// activeSiteIDsEver returns the ids of every site with at least one event, ever — PR-1, L1
// (an internal note §5). It used to be one
// query, `SELECT DISTINCT site_id FROM events`, with no window at all — the widest possible
// version of the same full-partition scan internal/aggregator's two discovery queries ran.
//
// This is its own copy of the same per-site-probe shape as internal/aggregator's
// activeSiteIDsInWindow and discoverActiveSiteIDsForRollups, not a call to either — this package
// does not import internal/aggregator, and PULSE-182 fix-round decision 2 keeps that package's
// own two discovery queries independent of each other in the first place, so a cross-package
// shared helper would be a new coupling, not a continuation of an existing one. The planner trap
// is the same one documented there: `SELECT s.id FROM sites s WHERE EXISTS (SELECT 1 FROM events
// e WHERE e.site_id = s.id)` would be flattened into a semijoin forcing a Seq Scan of the current
// month's partition. Reading `sites` once and probing each site with its own bound-parameter
// statement avoids it — measured on the production standby, this form resolves entirely through
// Index Only Scans, one per partition, for every site.
//
// The returned set is identical to the old DISTINCT query's for every database state —
// events.site_id references sites(id) ON DELETE CASCADE, so every events row's site_id names a
// real sites row, including a soft-deleted one — and this probes every row of `sites`,
// unfiltered by deleted_at or anything else, for the same reason the caller's own comment gives:
// this selects which SITES to process, and filtering here would silently drop one whose traffic
// still needs its flows computed.

// activeSiteIDsEverProbeSQL is the per-site probe activeSiteIDsEver runs once per row of
// `sites` — named and package-level so the plan-shape test can EXPLAIN the EXACT text
// production runs, never a hand-copied duplicate of it.
const activeSiteIDsEverProbeSQL = `-- cerberus-visibility-exempt: site discovery, not an event count. See aggregator.go.
	SELECT EXISTS (SELECT 1 FROM events WHERE site_id = $1)`

// 🔑 Cut gate 9b (Phase 4 design §4A.14): routed under the producer's own surface (CH_READ_JOURNEYS,
// database.CHJourneysSurface). Postgres `events` receives nothing after the ingest cut, so a site
// created after it would never be scheduled; with the surface on the same question is answered from
// ClickHouse (database.DiscoverSites), filtered to the rows of `sites` in the same order, and after
// the cut the router refuses the Postgres leaf (the run logs the error and retries next hour).
func activeSiteIDsEver(ctx context.Context, db *database.Client) ([]string, error) {
	return db.DiscoverSites(ctx, database.CHJourneysSurface, time.Time{}, time.Time{},
		func(ctx context.Context) ([]string, error) { return activeSiteIDsEverPG(ctx, db) })
}

// allSiteIDs reads every row of `sites`, unfiltered.
func allSiteIDs(ctx context.Context, db *database.Client) ([]string, error) {
	siteRows, err := db.GetDB().QueryContext(ctx, `SELECT id FROM sites`)
	if err != nil {
		return nil, err
	}
	var allSites []string
	for siteRows.Next() {
		var id string
		if err := siteRows.Scan(&id); err != nil {
			siteRows.Close()
			return nil, err
		}
		allSites = append(allSites, id)
	}
	if err := siteRows.Err(); err != nil {
		siteRows.Close()
		return nil, err
	}
	siteRows.Close()
	return allSites, nil
}

// activeSiteIDsEverPG is the Postgres leaf: one bound-parameter probe per row of `sites`.
func activeSiteIDsEverPG(ctx context.Context, db *database.Client) ([]string, error) {
	allSites, err := allSiteIDs(ctx, db)
	if err != nil {
		return nil, err
	}
	var active []string
	for _, id := range allSites {
		var hit bool
		if err := db.GetDB().QueryRowContext(ctx, activeSiteIDsEverProbeSQL, id).Scan(&hit); err != nil {
			return nil, err
		}
		if hit {
			active = append(active, id)
		}
	}
	return active, nil
}

// * worker drains site queues (one whole site's ordered day-jobs per channel receive) and, within
// * each queue, processes days STRICTLY IN ORDER, stopping at the first failure instead of going on
// * to that site's later days (PULSE-284 round 2, pulse-backend#992).
// *
// * WHY: buildJobsForSite's output for one site is already in ascending calendar order, but the old
// * dispatch flattened every site's days into one shared channel with no ordering constraint
// * between two days of the SAME site — so a worker pool of up to maxWorkers goroutines could
// * finish a LATER day before an EARLIER one finished (or failed). database.GetLastCompletedFlowDate
// * is a bare MAX(day), which has no notion of contiguity: if the later day completed first, the
// * watermark would jump straight to it, and the earlier (failed, all-or-nothing-rolled-back) day
// * would never re-enter the forward range (which starts strictly after the new, too-high
// * watermark). The day would be silently and permanently skipped.
// *
// * Processing one site's queue on a single goroutine, in order, closes this: day N+1 is never even
// * ATTEMPTED in this cycle unless day N succeeded, so the watermark can never advance past a day
// * that is still outstanding. A day that keeps failing blocks that site's forward progress rather
// * than letting a sibling day slip past it — see metrics.FlowDayCommitFailures for observing a
// * site stuck this way. Cross-site parallelism is
// * unaffected: each of up to maxWorkers goroutines owns a different site's queue at a time.
func (f *FlowAggregator) worker(ctx context.Context, wg *sync.WaitGroup, queues <-chan []flowJob, results chan<- flowResult) {
	defer wg.Done()

	for queue := range queues {
		for _, job := range queue {
			if ctx.Err() != nil {
				return
			}

			jobCtx, cancel := context.WithTimeout(ctx, workerTimeout)
			err := f.processDay(jobCtx, job.siteID, job.dayStart, job.dayEnd)
			cancel()

			results <- flowResult{
				siteID: job.siteID,
				date:   job.dayString,
				err:    err,
			}

			if err != nil {
				metrics.FlowDayCommitFailures.Add(1)
				// * Stop this site's queue here: do not let a later day for the same site run
				// * ahead of one that just failed. The next cycle's buildJobsForSite will offer
				// * this exact day again, since the watermark never advanced past it.
				break
			}
		}
	}
}

// * processDay processes raw pageview events for a single site and day,
// * producing session flow records and path transition counts.
func (f *FlowAggregator) processDay(ctx context.Context, siteID string, dayStart, dayEnd time.Time) error {
	flows, transitions, err := computeDay(ctx, f.db, siteID, dayStart, dayEnd)
	if err != nil {
		return err
	}

	// * If no sessions found for this day, skip silently — nothing written, no completion marker,
	// * and the next cycle simply tries it again as part of the forward range.
	if len(flows) == 0 {
		return nil
	}

	// * The day's rows to the Journeys store and its journey_day_state completion marker, in ONE
	// * transaction holding the site's Journeys lock — the store write first, the marker only after
	// * it succeeded (PULSE-284, pulse-backend#992; PUL-17). ctx carries this job's real budget
	// * (workerTimeout, set by worker()) straight through; CommitFlowDay does not shrink it. A refused
	// * write records nothing, so the next cycle offers the day again.
	if err := f.db.CommitFlowDay(ctx, siteID, dayStart, len(flows), chWriteFor(siteID, dayStart, flows, transitions)); err != nil {
		return err
	}

	slog.Info("flow aggregator processed day", "siteID", siteID, "date", dayStart.Format("2006-01-02"), "sessions", len(flows))

	return nil
}

// computeDay reads one site-local day of visible pageviews and returns the session flows and path
// transitions they produce, writing nothing. processDay (the forward aggregator: upsert a day it
// has not processed yet) and RebuildRange (replace a day it already has, after paths were
// regrouped, PULSE-131) share it, so the two can never disagree on what a day's Journeys are.
//
// The rows come from database.ComputeJourneyDay under the read router's "journeys" surface
// (CH_READ_JOURNEYS, PULSE-305): ClickHouse when the surface is on, Postgres otherwise or on any
// ClickHouse failure. The grouping is the same code either way.
func computeDay(ctx context.Context, db *database.Client, siteID string, dayStart, dayEnd time.Time) ([]database.SessionFlowRecord, map[database.TransitionKey]int, error) {
	return db.ComputeJourneyDay(analytics.WithSurface(ctx, database.CHJourneysSurface), siteID, dayStart, dayEnd)
}
