//go:build !community

package jobs

import (
	"context"
	"log/slog"
	"time"

	"github.com/ciphera/pulse-backend/internal/alerts"
	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/distributed"
	"github.com/ciphera/pulse-backend/internal/metrics"
	"github.com/ciphera/pulse-backend/internal/odoosync"
)

// odooSyncWorkerLock is the distributed-lock name so only one replica retries
// Odoo syncs when the backend is horizontally scaled.
const odooSyncWorkerLock = "billing-odoo-sync"

// odooSyncBatchLimit caps how many due invoice-mirror rows one pass drains, so a
// large backlog is worked through incrementally rather than in one long tick.
const odooSyncBatchLimit = 50

// odooSyncAlertAttempts is the consecutive-failure count at which a stuck invoice
// row fires an ops alert (design §4: "alerter.Error after 5 consecutive
// failures of a row"). odoo_sync_attempts is bumped once per failed attempt.
const odooSyncAlertAttempts = 5

// odooSyncLockTTL bounds how long the distributed lock is held per pass. It must
// comfortably exceed a full batch of sync attempts; the pass releases the lock
// as soon as it finishes regardless.
const odooSyncLockTTL = 10 * time.Minute

// BillingOdooSyncWorker retries Odoo invoice/credit-note syncs for invoice-mirror
// rows left 'pending' or 'failed' by the request-path best-effort attempt. It
// runs on a 5-minute ticker, drives the same durable odoosync engine the handlers
// use, and honours the exponential backoff schedule persisted on each row
// (odoo_next_attempt_at). After odooSyncAlertAttempts consecutive failures of a
// single row it pages ops so a permanently-broken invoice cannot rot silently.
type BillingOdooSyncWorker struct {
	db       *database.Client
	engine   odoosync.Deps
	alerter  *alerts.Alerter
	lock     *distributed.Lock
	interval time.Duration
}

// NewBillingOdooSyncWorker constructs the worker. engine must be the same
// odoosync.Deps used on the request path (db + cfg + odoo/relay/sos clients).
// lock may be nil (single-instance mode); alerter may be nil (Fire is nil-safe).
func NewBillingOdooSyncWorker(db *database.Client, engine odoosync.Deps, alerter *alerts.Alerter, lock *distributed.Lock, interval time.Duration) *BillingOdooSyncWorker {
	WarmMetrics() // pre-warm panics_total cells so increase()>0 catches a first-ever panic
	return &BillingOdooSyncWorker{
		db:       db,
		engine:   engine,
		alerter:  alerter,
		lock:     lock,
		interval: interval,
	}
}

// Start begins the retry loop with a short initial delay, respecting ctx
// cancellation throughout.
func (w *BillingOdooSyncWorker) Start(ctx context.Context) {
	RunWorkerLoop(ctx, workerOdooSync, 1*time.Minute, w.interval,
		func() RunOutcome { return w.run(ctx) })
}

// run acquires the distributed lock (if configured), drains one batch of due
// invoice-mirror rows, and publishes the backlog gauges. It returns the tick
// outcome for pulse_billing_worker_runs_total: disabled when Odoo is unconfigured,
// lock_busy when another instance holds the lock, error on a lock/list failure,
// otherwise success. Per-row sync failures are handled in-band (they do not fail
// the whole tick).
func (w *BillingOdooSyncWorker) run(ctx context.Context) RunOutcome {
	// Odoo not configured → nothing to retry; the engine no-ops anyway.
	if w.engine.OdooClient == nil {
		return RunDisabled
	}

	if w.lock != nil {
		owner, err := w.lock.Acquire(ctx, odooSyncWorkerLock, odooSyncLockTTL)
		if err != nil {
			slog.Debug("billing odoo sync skipped (lock error)", "component", "billing", "error", err)
			return RunError
		}
		if owner == "" {
			slog.Debug("billing odoo sync skipped (lock held by another instance)", "component", "billing")
			return RunLockBusy
		}
		defer func() {
			if err := w.lock.Release(ctx, odooSyncWorkerLock, owner); err != nil {
				slog.Error("billing odoo sync: release lock failed", "component", "billing", "error", err)
			}
		}()
	}

	now := time.Now()
	due, err := w.db.ListInvoicesDueOdooSync(ctx, now, odooSyncBatchLimit)
	if err != nil {
		slog.Error("billing odoo sync: list due invoices failed", "component", "billing", "error", err)
		return RunError
	}

	if len(due) > 0 {
		slog.Info("billing odoo sync: processing due invoices", "component", "billing", "count", len(due))
		for i := range due {
			select {
			case <-ctx.Done():
				return RunSuccess
			default:
			}
			w.syncOne(ctx, &due[i])
		}
	}

	// Re-drive owed invoice emails (F-A31): rows whose send failed, was never
	// attempted, or was stranded mid-send. The due-sync loop above cannot see
	// them — their odoo_sync_status is already 'synced'.
	w.engine.RetryDueInvoiceEmails(ctx)

	// Publish the backlog gauges after draining so they reflect what remains
	// (rows that just synced drop out; still-failing rows stay counted).
	w.publishBacklogGauges(ctx)
	return RunSuccess
}

// publishBacklogGauges samples the invoice-mirror Odoo-sync backlog and oldest-age
// each tick and sets pulse_billing_odoo_sync_backlog{status} +
// pulse_billing_odoo_sync_oldest_age_seconds. A query error is logged, not fatal:
// the gauge holds its prior value rather than zeroing on a transient DB blip.
func (w *BillingOdooSyncWorker) publishBacklogGauges(ctx context.Context) {
	// ⚠️ EACH GROUP IS INDEPENDENT AND NONE OF THEM RETURNS EARLY, deliberately.
	// Until 03-11-2026 this read the three groups in sequence with a bare `return` on
	// error between them, so a failure counting the INVOICE backlog silently stopped the
	// REFUND gauges being published that tick. They are plain gauges, so they then held
	// their previous values instead of dropping out: the symptom was a refund age frozen
	// at a healthy number, caused by something on the invoice side, with nothing naming
	// the connection. And run() returns RunSuccess regardless, so the worker heartbeat
	// (pulse_billing_worker_last_success_timestamp_seconds{worker="odoo_sync"}) kept
	// advancing and PulseBillingOdooSyncWorkerStale stayed green throughout — the same
	// shape the MollieJournalMissing comment in internal/metrics/billing_metrics.go
	// describes, and the same lesson as dropExpiredPartitions in
	// internal/partition/partition_manager.go, which stopped returning on first failure
	// on 04-08-2026 for exactly this reason.
	//
	// The groups query independent things; one failing is no reason to leave the others
	// stale. Each logs its own error and the next group still runs.
	if byStatus, err := w.db.CountInvoicesByOdooSyncStatus(ctx); err != nil {
		slog.Error("billing odoo sync: count backlog failed", "component", "billing", "error", err)
	} else {
		for status, n := range byStatus {
			metrics.BillingOdooSyncBacklog.WithLabelValues(status).Set(float64(n))
		}
	}

	if age, err := w.db.OldestPendingOdooSyncAge(ctx); err != nil {
		slog.Error("billing odoo sync: oldest backlog age failed", "component", "billing", "error", err)
	} else {
		metrics.BillingOdooSyncOldestAge.Set(age.Seconds())
	}

	// Refunds pulse issued and Mollie has not settled. Published on this tick
	// because it is the billing worker that already runs every cycle; the gauge
	// belongs to no other loop.
	if n, oldestRefund, err := w.db.CountInFlightRefundIntents(ctx); err != nil {
		slog.Error("billing odoo sync: count in-flight refund intents failed", "component", "billing", "error", err)
	} else {
		metrics.RefundIntentsInFlight.Set(float64(n))
		metrics.RefundIntentOldestAge.Set(oldestRefund.Seconds())
	}
}

// syncOne rebuilds the durable sync job for one mirror row, drives the shared
// engine (which records the outcome on the row), then re-reads the row to decide
// whether the consecutive-failure ops alert should fire.
func (w *BillingOdooSyncWorker) syncOne(ctx context.Context, mirror *database.InvoiceMirror) {
	// The engine needs the org billing row to fill in partner/address details on
	// the rebuilt invoice. A missing/errored billing row is not fatal — the engine
	// still syncs what it has and surfaces any Odoo error onto the row.
	ob, err := w.db.GetOrganizationBilling(ctx, mirror.OrgID)
	if err != nil {
		slog.Error("billing odoo sync: get org billing failed", "component", "billing", "org_id", mirror.OrgID, "error", err)
		// Continue with a nil billing row rather than skipping — the row would
		// otherwise never make progress. The engine tolerates a nil ob.
	}

	job := odoosync.JobFromMirror(mirror, ob)
	w.engine.Run(ctx, job)

	// The per-row "Odoo invoice sync stuck" email was removed 04-08-2026. It fired only
	// after odooSyncAlertAttempts consecutive failures; PulseBillingOdooSyncBacklogStuck
	// (alerts.yml:1084) watches pulse_billing_odoo_sync_backlog{status="failed"} > 0 for
	// 30m with NO attempt threshold, so it catches strictly more, sooner. The engine
	// already writes the outcome onto the row and publishBacklogGauges feeds the gauge,
	// so nothing needs re-reading here just to decide whether to send mail.
	// See an internal note §3.1.
}
