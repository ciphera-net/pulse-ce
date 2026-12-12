package retention

import (
	"context"
	"fmt"
	"log/slog"
	"time"

	"github.com/ciphera/pulse-backend/internal/alerts"
	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/distributed"
	"github.com/ciphera/pulse-backend/internal/metrics"
)

// * APIKeyUsagePurger deletes api_key_usage rows older than the retention window.
// *
// * The window comes from config.APIKeyUsageRetentionDays
// * (API_KEY_USAGE_RETENTION_DAYS, default 90 days) — the justification for that
// * default is on the config field, next to the value it defends.
// *
// * Unlike Purger, the window is global rather than per-site: the trail belongs to a
// * key and an organization, and sites.data_retention_months is a setting about
// * VISITOR data. Honouring a site's 1-month analytics retention here would delete
// * the security trail of the key that read it, which is the opposite of what either
// * setting is for.
type APIKeyUsagePurger struct {
	db            *database.Client
	alerter       *alerts.Alerter
	interval      time.Duration
	retentionDays int
	batchSize     int
	lock          *distributed.Lock
}

// * apiKeyUsagePurgeBatchSize matches PurgeWorkerPoolConfig.BatchSize — same
// * tradeoff between lock duration and round trips.
const apiKeyUsagePurgeBatchSize = 1000

// * NewAPIKeyUsagePurger creates a purger that runs on the given interval.
func NewAPIKeyUsagePurger(db *database.Client, interval time.Duration, retentionDays int, alerter *alerts.Alerter) *APIKeyUsagePurger {
	return &APIKeyUsagePurger{
		db:            db,
		alerter:       alerter,
		interval:      interval,
		retentionDays: retentionDays,
		batchSize:     apiKeyUsagePurgeBatchSize,
		lock:          nil, // * No distributed lock by default (single instance)
	}
}

// * NewAPIKeyUsagePurgerWithLock creates a purger with distributed locking, so only
// * one instance purges when horizontally scaled.
func NewAPIKeyUsagePurgerWithLock(db *database.Client, interval time.Duration, retentionDays int, lock *distributed.Lock, alerter *alerts.Alerter) *APIKeyUsagePurger {
	p := NewAPIKeyUsagePurger(db, interval, retentionDays, alerter)
	p.lock = lock
	return p
}

// * Start begins the purge loop. It runs immediately on startup, then on the interval.
func (p *APIKeyUsagePurger) Start(ctx context.Context) {
	ticker := time.NewTicker(p.interval)
	defer ticker.Stop()

	// * Run immediately on start
	p.runWithLock(ctx)

	for {
		select {
		case <-ctx.Done():
			slog.Info("api key usage purger stopped")
			return
		case <-ticker.C:
			p.runWithLock(ctx)
		}
	}
}

// * runWithLock runs the purge with distributed locking if configured.
func (p *APIKeyUsagePurger) runWithLock(ctx context.Context) {
	if p.lock == nil {
		p.purge(ctx)
		return
	}

	lockName := "retention:api-key-usage-purge"
	ttl := 30 * time.Minute

	owner, err := p.lock.Acquire(ctx, lockName, ttl)
	if err != nil {
		slog.Error("failed to acquire api key usage purge lock", "error", err)
		return
	}
	if owner == "" {
		slog.Info("another instance is running api key usage purge, skipping this cycle")
		return
	}

	p.purge(ctx)

	if err := p.lock.Release(ctx, lockName, owner); err != nil {
		slog.Error("failed to release api key usage purge lock", "error", err)
	}
}

// * purge deletes everything older than the window. Exported behaviour is in Start;
// * this is the unit a test drives directly.
func (p *APIKeyUsagePurger) purge(ctx context.Context) {
	// * A non-positive window disables the job rather than deleting the whole table.
	// * Guarding here (not only at startup) means a misconfigured
	// * API_KEY_USAGE_RETENTION_DAYS=0 costs a log line, not the entire audit trail —
	// * the same "0 means keep" convention sites.data_retention_months already uses.
	if p.retentionDays <= 0 {
		slog.Info("api key usage purge disabled", "retention_days", p.retentionDays)
		return
	}

	cutoff := time.Now().UTC().AddDate(0, 0, -p.retentionDays)

	deleted, err := p.db.DeleteExpiredAPIKeyUsageBatch(ctx, cutoff, p.batchSize)
	if err != nil {
		slog.Error("failed to purge api key usage", "error", err, "cutoff", cutoff, "component", "retention")
		metrics.RetentionPurgeFailures.WithLabelValues("api_key_usage").Inc()
		p.alerter.Fire(alerts.Alert{
			Type:     alerts.RetentionPurgeFailed,
			Severity: alerts.Error,
			Title:    "Retention purge failed",
			Details:  fmt.Sprintf("Failed to purge api_key_usage rows older than %s: %v", cutoff.Format(time.RFC3339), err),
		})
		// * A partial batch loop still deleted rows before it failed; report them.
		if deleted > 0 {
			slog.Info("purged expired api key usage before failure", "deleted", deleted)
		}
		return
	}

	if deleted > 0 {
		slog.Info("purged expired api key usage", "deleted", deleted, "retention_days", p.retentionDays)
	}
}
