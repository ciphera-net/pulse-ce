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

// * IngestDropsPurger deletes site_ingest_drops buckets older than the window.
// *
// * The window is GLOBAL, like UptimeChecksPurger and APIKeyUsagePurger and
// * unlike Purger, and for the same reason: sites.data_retention_months is a
// * setting about VISITOR data. A drop bucket holds no visitor — it is a count
// * with no session id, no path, no address and no user agent — so shortening a
// * site's analytics retention has no business shortening the operational
// * record of whether that site's events were being refused.
// *
// * 🔑 THIS EXISTS BECAUSE THE TABLE DOES. The 28-08-2026 retention review found
// * nine Pulse tables growing forever because the sweep was never written
// * alongside the table that needed it (cerberus_verdicts, bing_daily,
// * org_audit_log and others). Shipping the purger in the same change as
// * migration 166 is the direct answer to that finding.
type IngestDropsPurger struct {
	db            *database.Client
	alerter       *alerts.Alerter
	interval      time.Duration
	retentionDays int
	batchSize     int
	lock          *distributed.Lock
}

// * ingestDropsPurgeBatchSize matches uptimeChecksPurgeBatchSize — same tradeoff
// * between lock duration and round trips.
const ingestDropsPurgeBatchSize = 1000

// * NewIngestDropsPurger creates a purger that runs on the given interval.
func NewIngestDropsPurger(db *database.Client, interval time.Duration, retentionDays int, alerter *alerts.Alerter) *IngestDropsPurger {
	return &IngestDropsPurger{
		db:            db,
		alerter:       alerter,
		interval:      interval,
		retentionDays: retentionDays,
		batchSize:     ingestDropsPurgeBatchSize,
		lock:          nil,
	}
}

// * NewIngestDropsPurgerWithLock creates a purger with distributed locking, so only
// * one instance purges when horizontally scaled.
func NewIngestDropsPurgerWithLock(db *database.Client, interval time.Duration, retentionDays int, lock *distributed.Lock, alerter *alerts.Alerter) *IngestDropsPurger {
	p := NewIngestDropsPurger(db, interval, retentionDays, alerter)
	p.lock = lock
	return p
}

// * Start begins the purge loop. It runs immediately on startup, then on the interval.
func (p *IngestDropsPurger) Start(ctx context.Context) {
	ticker := time.NewTicker(p.interval)
	defer ticker.Stop()

	p.runWithLock(ctx)

	for {
		select {
		case <-ctx.Done():
			slog.Info("ingest drops purger stopped")
			return
		case <-ticker.C:
			p.runWithLock(ctx)
		}
	}
}

// * runWithLock runs the purge with distributed locking if configured.
func (p *IngestDropsPurger) runWithLock(ctx context.Context) {
	if p.lock == nil {
		p.purge(ctx)
		return
	}

	lockName := "retention:ingest-drops-purge"
	ttl := 30 * time.Minute

	owner, err := p.lock.Acquire(ctx, lockName, ttl)
	if err != nil {
		slog.Error("failed to acquire ingest drops purge lock", "error", err)
		return
	}
	if owner == "" {
		slog.Info("another instance is running ingest drops purge, skipping this cycle")
		return
	}

	p.purge(ctx)

	if err := p.lock.Release(ctx, lockName, owner); err != nil {
		slog.Error("failed to release ingest drops purge lock", "error", err)
	}
}

// * purge deletes everything older than the window. Exported behaviour is in Start;
// * this is the unit a test drives directly.
func (p *IngestDropsPurger) purge(ctx context.Context) {
	// * A non-positive window disables the job rather than deleting the whole
	// * table — the same "0 means keep" convention as
	// * sites.data_retention_months, API_KEY_USAGE_RETENTION_DAYS and
	// * UPTIME_CHECK_RETENTION_DAYS. Guarding here and not only at startup means
	// * a misconfigured value costs a log line, not every drop counter ever
	// * recorded.
	if p.retentionDays <= 0 {
		slog.Info("ingest drops purge disabled", "retention_days", p.retentionDays)
		return
	}

	cutoff := time.Now().UTC().AddDate(0, 0, -p.retentionDays)

	deleted, err := p.db.DeleteExpiredIngestDropsBatch(ctx, cutoff, p.batchSize)
	if err != nil {
		slog.Error("failed to purge ingest drops", "error", err, "cutoff", cutoff, "component", "retention")
		metrics.RetentionPurgeFailures.WithLabelValues("site_ingest_drops").Inc()
		p.alerter.Fire(alerts.Alert{
			Type:     alerts.RetentionPurgeFailed,
			Severity: alerts.Error,
			Title:    "Retention purge failed",
			Details:  fmt.Sprintf("Failed to purge site_ingest_drops rows older than %s: %v", cutoff.Format(time.RFC3339), err),
		})
		if deleted > 0 {
			slog.Info("purged expired ingest drops before failure", "deleted", deleted)
		}
		return
	}

	if deleted > 0 {
		slog.Info("purged expired ingest drops", "deleted", deleted, "retention_days", p.retentionDays)
	}
}
