// Package pathcardinality is the hourly job that learns which parent paths hold mostly opaque ids
// as children (PULSE-128, design §3.1: cardinality-based path grouping, ruling PULSE-28
// option (c)). It grows sites.learned_dynamic_parents (migration 202), which
// internal/ingestnorm.ApplyPageRules and internal/pagerules.Reprocessor both read to group a
// learned parent's children into :id, the same way shape rules already group a UUID or a 4+ digit
// id.
package pathcardinality

import (
	"context"
	"log/slog"
	"time"

	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/distributed"
	"github.com/ciphera/pulse-backend/internal/metrics"
)

const (
	lockName = "pathcardinality:learn"
	// lockTTL is sized against the interval, the same ratio internal/journeys.FlowAggregator uses
	// for its own hourly cycle (30-minute lock against a 1-hour tick): long enough that a normal
	// pass renews well before it would expire (renewal fires at lockTTL/3), short enough that a
	// genuinely stuck holder does not silence every other instance for a full cycle.
	lockTTL = 30 * time.Minute
)

// Job is the hourly path-cardinality learning worker: for every site with
// auto_group_dynamic_paths on, it learns which parent paths hold mostly opaque ids as children
// and grows that site's learned_dynamic_parents.
//
// Same Redis-lock + ticker + renewal shape as internal/aggregator.Aggregator and
// internal/journeys.FlowAggregator (design §3.1: "never a bare goroutine") — copied deliberately
// rather than factored into a shared helper, the same independent choice those two packages
// already made from each other.
type Job struct {
	db       *database.Client
	interval time.Duration
	lock     *distributed.Lock
}

// New creates a path-cardinality job without distributed locking (single-instance mode).
func New(db *database.Client, interval time.Duration) *Job {
	return &Job{db: db, interval: interval}
}

// NewWithLock creates a path-cardinality job with distributed locking, for horizontal scaling.
func NewWithLock(db *database.Client, interval time.Duration, lock *distributed.Lock) *Job {
	return &Job{db: db, interval: interval, lock: lock}
}

// RunOnce runs one pass, as Start does at boot and on every tick (distributed lock included).
func (j *Job) RunOnce(ctx context.Context) { j.runWithLock(ctx) }

// Start runs one pass immediately, then on the configured interval, until ctx is done.
func (j *Job) Start(ctx context.Context) {
	ticker := time.NewTicker(j.interval)
	defer ticker.Stop()

	j.runWithLock(ctx)
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			j.runWithLock(ctx)
		}
	}
}

// runWithLock runs one pass with distributed locking if configured, so only one instance learns
// at a time when horizontally scaled.
func (j *Job) runWithLock(ctx context.Context) {
	if j.lock == nil {
		j.run(ctx)
		return
	}

	owner, err := j.lock.Acquire(ctx, lockName, lockTTL)
	if err != nil {
		slog.Error("failed to acquire path cardinality lock", "error", err)
		return
	}
	if owner == "" {
		slog.Info("another instance is running path cardinality learning, skipping this cycle")
		return
	}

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
				if err := j.lock.Extend(renewCtx, lockName, owner, lockTTL); err != nil {
					slog.Error("failed to extend path cardinality lock", "error", err)
					return
				}
				slog.Debug("path cardinality lock renewed")
			}
		}
	}()

	j.run(ctx)

	cancelRenew()
	if err := j.lock.Release(ctx, lockName, owner); err != nil {
		slog.Error("failed to release path cardinality lock", "error", err)
	}
}

// run performs one learning pass across every site with auto-grouping on. Sites are processed
// sequentially — the design asks for an hourly job, not a parallel worker pool, and each site's
// pass is already bounded (maxDistinctPathsPerSite in learn.go), so there is nothing here for
// parallelism to buy back that is worth the added complexity.
func (j *Job) run(ctx context.Context) {
	start := time.Now()
	slog.Info("path cardinality: learning pass started")

	sites, err := j.db.ListSitesWithAutoGroupDynamicPaths(ctx)
	if err != nil {
		slog.Error("path cardinality: failed to list sites", "error", err)
		return
	}

	learnedTotal := 0
	errCount := 0
	for _, site := range sites {
		if ctx.Err() != nil {
			slog.Warn("path cardinality: learning pass cancelled")
			return
		}
		n, err := learnSite(ctx, j.db, site)
		if err != nil {
			errCount++
			metrics.PathCardinalitySiteErrors.Inc()
			slog.Error("path cardinality: failed to learn site", "error", err, "siteID", site.ID)
			continue
		}
		learnedTotal += n
	}

	duration := time.Since(start)
	metrics.PathCardinalityRunDuration.Observe(duration.Seconds())
	// * Advances on every COMPLETED pass, including one that learned nothing — an idle job (no
	// * new parent qualifies this hour) is healthy, not stalled.
	metrics.PathCardinalityLastSuccess.SetToCurrentTime()
	slog.Info("path cardinality: learning pass completed",
		"duration", duration.Round(time.Millisecond), "sites", len(sites), "learned", learnedTotal, "failed", errCount)
}
