//go:build !community

package jobs

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"time"

	"github.com/ciphera/pulse-backend/internal/alerts"
	"github.com/ciphera/pulse-backend/internal/billing"
	"github.com/ciphera/pulse-backend/internal/config"
	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/distributed"
	"github.com/ciphera/pulse-backend/internal/features"
	"github.com/ciphera/pulse-backend/internal/messaging"
	"github.com/ciphera/pulse-backend/internal/metrics"
	"github.com/ciphera/pulse-backend/internal/notifications"
	"github.com/ciphera/pulse-backend/internal/plans"
)

// billingLifecycleLock is the distributed-lock name so only one replica runs the
// lifecycle pass when the backend is horizontally scaled.
const billingLifecycleLock = "billing-lifecycle"

// billingLifecycleLockTTL bounds how long the lock is held per pass; the pass
// releases it as soon as it finishes.
const billingLifecycleLockTTL = 10 * time.Minute

// OSS threshold constants (design §5). The €10,000 distance-selling threshold for
// EU B2C cross-border supplies, tracked in cents, plus the 80% early-warning mark.
const (
	// ossThresholdReachedCents is the €10,000 OSS registration threshold in cents.
	ossThresholdReachedCents int64 = 1_000_000
	// ossThresholdWarnCents is 80% of the threshold (€8,000) — the early warning.
	ossThresholdWarnCents int64 = 800_000
)

// ossCheckWeekday / ossCheckHour pin the weekly OSS threshold check to a single
// deterministic slot (Monday 09:00 UTC). The hourly ticker only performs the OSS
// sum during that slot; the alerter's per-type cooldown suppresses duplicates if
// the process restarts within the hour.
const (
	ossCheckWeekday = time.Monday
	ossCheckHour    = 9
)

// BillingLifecycleWorker drives the time-based subscription state transitions that
// no webhook can deliver (design §2/§4):
//
//   - FinalizeCanceledSubscriptions: at-period-end cancellations whose
//     cancel_effective_at has arrived → entitlements drop to free.
//   - ExpireDunning: subscriptions stuck past_due beyond BILLING_DUNNING_DAYS →
//     Mollie subscription canceled and entitlements drop to free.
//   - RetryRenewalCharges: a failed renewal whose subscription Mollie ended is tried
//     again once a day, up to five times, and a try whose webhook never came is read
//     back at Mollie and applied through the payment webhook's own code
//     (billing_renewal_retry.go).
//   - ReadBackPayNows: a Pay now whose webhook has not settled it within the hour is
//     read back at Mollie and applied through the payment webhook's own code
//     (billing_pay_now.go).
//   - retryUpgradeCharges: a failed upgrade charge is charged again once a day, up
//     to five times, as Mollie retries a renewal (billing_upgrade_retry.go).
//   - refreshCardExpiries: each renewing subscription's card expiry, read from its
//     Mollie mandate at most once a day (the "card expires before the next
//     charge" email; billing_card_expiry.go).
//   - Weekly OSS threshold check: cross-border EU B2C revenue vs the €10,000 OSS
//     registration threshold, alerting at 80% and 100%.
//
// It runs on an hourly ticker under a distributed lock. All entitlement changes
// are applied by the composite DB operations (one tx each); Mollie I/O and
// notifications happen outside those transactions, best-effort and logged.
type BillingLifecycleWorker struct {
	db       *database.Client
	cfg      *config.Config
	alerter  *alerts.Alerter
	lock     *distributed.Lock
	interval time.Duration
	// payments is the payment webhook's own code (api.MolliePaymentProcessor), which applies a renewal try whose webhook
	// never came from Mollie's record of it.
	payments PaymentWebhook
	// flags carries the umbrella kill switch the retries-ended email asks (customer-email-disabled); nil sends nothing.
	flags features.Flags
}

// NewBillingLifecycleWorker constructs the worker. lock may be nil
// (single-instance mode); alerter may be nil (Fire is nil-safe). payments is the
// payment webhook's own code (api.MolliePaymentProcessor); without it a renewal try
// whose webhook never came is counted an error each pass instead of applied. flags carries the kill switches the
// retries-ended email asks; nil sends none.
func NewBillingLifecycleWorker(db *database.Client, cfg *config.Config, alerter *alerts.Alerter, lock *distributed.Lock, interval time.Duration,
	payments PaymentWebhook, flags features.Flags) *BillingLifecycleWorker {
	WarmMetrics() // pre-warm panics_total cells so increase()>0 catches a first-ever panic
	return &BillingLifecycleWorker{
		db:       db,
		cfg:      cfg,
		alerter:  alerter,
		lock:     lock,
		interval: interval,
		payments: payments,
		flags:    flags,
	}
}

// freeEntitlements is the plan/limit an org falls back to once its subscription
// ends, sourced from the shared billing constants.
func freeEntitlements() database.FreeEntitlements {
	return database.FreeEntitlements{
		PlanID:        billing.FreePlanID,
		PageviewLimit: billing.FreeEventLimit,
	}
}

// Start begins the lifecycle loop with a short initial delay, respecting ctx
// cancellation throughout.
func (w *BillingLifecycleWorker) Start(ctx context.Context) {
	RunWorkerLoop(ctx, workerLifecycle, 45*time.Second, w.interval,
		func() RunOutcome { return w.run(ctx) })
}

// run acquires the distributed lock (if configured) and performs one lifecycle
// pass: finalize due cancellations, expire dunning, (weekly) the OSS check, and
// publish the subscription gauges. It returns the tick outcome for
// pulse_billing_worker_runs_total: lock_busy when another instance holds the lock,
// error on a lock failure, otherwise success (the lifecycle sub-steps handle their
// own errors in-band and never fail the whole tick).
func (w *BillingLifecycleWorker) run(ctx context.Context) RunOutcome {
	if w.lock != nil {
		owner, err := w.lock.Acquire(ctx, billingLifecycleLock, billingLifecycleLockTTL)
		if err != nil {
			slog.Debug("billing lifecycle skipped (lock error)", "component", "billing", "error", err)
			return RunError
		}
		if owner == "" {
			slog.Debug("billing lifecycle skipped (lock held by another instance)", "component", "billing")
			return RunLockBusy
		}
		defer func() {
			if err := w.lock.Release(ctx, billingLifecycleLock, owner); err != nil {
				slog.Error("billing lifecycle: release lock failed", "component", "billing", "error", err)
			}
		}()
	}

	now := time.Now()
	w.finalizeCanceled(ctx, now)
	w.endGrants(ctx, now)
	w.expireDunning(ctx, now)
	// After the moves above, which end the renewal tries of every team whose plan ended.
	RetryRenewalCharges(ctx, w.db, billing.GlobalMollieClient(), w.payments, w.cfg, now, time.Now)
	// A Pay now whose webhook has not settled it within the hour, read back at Mollie and applied through the payment
	// webhook's own code (billing_pay_now.go).
	ReadBackPayNows(ctx, w.db, billing.GlobalMollieClient(), w.payments, now)
	// After the moves above, which clear the pending change (and an upgrade's retries) of every team whose plan ended.
	retryUpgradeCharges(ctx, w.db, billing.GlobalMollieClient(), w.cfg, now, time.Now)
	// After the tries and the upgrade retries above, which record when a failed payment's automatic tries end: the
	// retries-ended email, to the team's owner (billing_retries_ended.go).
	ProduceRetriesEndedNotices(ctx, w.db, billing.GlobalMollieClient(), w.flags, w.cfg.BillingDunningDays, now)
	refreshCardExpiries(ctx, w.db, billing.GlobalMollieClient(), now, time.Now)
	w.maybeCheckOSSThreshold(ctx, now)
	w.reconcileMoneyInvariant(ctx, now)
	w.publishSubscriptionGauges(ctx, now)
	return RunSuccess
}

// publishSubscriptionGauges samples the subscription-status counts and the
// renewal-overdue count each lifecycle tick and sets the corresponding gauges. A
// query error is logged, not fatal: the gauge simply holds its prior value until
// the next tick (better than zeroing it on a transient DB blip and firing a false
// dead-man). The empty-string status is remapped to 'none' inside the DB helper so
// the label set matches the design.
func (w *BillingLifecycleWorker) publishSubscriptionGauges(ctx context.Context, now time.Time) {
	byStatus, err := w.db.CountOrgSubscriptionsByStatus(ctx)
	if err != nil {
		slog.Error("billing lifecycle: count subscriptions by status failed", "component", "billing", "error", err)
	} else {
		for status, n := range byStatus {
			metrics.BillingSubscriptions.WithLabelValues(status).Set(float64(n))
		}
	}

	overdue, err := w.db.CountRenewalOverdue(ctx, now, billing.RenewalGracePeriod)
	if err != nil {
		slog.Error("billing lifecycle: count renewal overdue failed", "component", "billing", "error", err)
	} else {
		metrics.BillingSubscriptionsRenewalOverdue.Set(float64(overdue))
	}

	// Expired manual grants are counted, never enforced (migration 142). A separate
	// gauge from renewal_overdue on purpose: a grant running out is an entitlement
	// question for a human, not a charge that went missing.
	//
	// This used to `return` on the error above, which would have skipped whatever
	// gauge came after it — a silent coverage hole of exactly the kind this codebase
	// keeps paying for. Each sample now logs and continues.
	expiredGrants, err := w.db.CountExpiredGrants(ctx, now)
	if err != nil {
		slog.Error("billing lifecycle: count expired grants failed", "component", "billing", "error", err)
		return
	}
	metrics.BillingGrantsExpired.Set(float64(expiredGrants))
}

// finalizeCanceled applies free entitlements to every org whose at-period-end
// cancellation is now due, then tells each one its plan ended (W1-c).
func (w *BillingLifecycleWorker) finalizeCanceled(ctx context.Context, now time.Time) {
	orgs, err := w.db.FinalizeCanceledSubscriptions(ctx, now, freeEntitlements())
	if err != nil {
		slog.Error("billing lifecycle: finalize canceled subscriptions failed", "component", "billing", "error", err)
		return
	}
	if len(orgs) == 0 {
		return
	}
	slog.Info("billing lifecycle: finalized at-period-end cancellations", "component", "billing", "count", len(orgs))
	for _, orgID := range orgs {
		w.notifyPlanEnded(ctx, orgID, now)
	}
}

// endGrants moves to the free plan every grant whose last day has passed and whose end was announced for that date
// (database.EndNoticedGrants; plan "Phase 5 build order" 1b, ruled 05-11-2026), then tells each workspace its plan
// ended on the grant's last day. Runs before the gauges, so an ended grant is never counted as expired. A grant nobody
// was told about is left as it is, for PulseBillingGrantExpired and a human.
func (w *BillingLifecycleWorker) endGrants(ctx context.Context, now time.Time) {
	ended, err := w.db.EndNoticedGrants(ctx, now, freeEntitlements())
	if err != nil {
		slog.Error("billing lifecycle: end noticed grants failed", "component", "billing", "error", err)
		return
	}
	for _, g := range ended {
		slog.Info("billing lifecycle: a grant ended on its own, after its notice", "component", "billing",
			"org_id", g.OrganizationID, "last_day", g.LastDay.Format(time.DateOnly))
		metrics.BillingGrantsEnded.Inc()
		w.notifyPlanEnded(ctx, g.OrganizationID, g.LastDay)
	}
}

// expireDunning cancels subscriptions stuck past_due beyond the dunning window:
// the DB downgrade is applied atomically in bulk, then each affected org's Mollie
// subscription is canceled (best-effort, already-gone tolerated) and the workspace
// is told its plan ended (notifyPlanEnded: "Your plan ended on <day>", the email the
// period-end move sends). Until 06-12-2026 this sent "Subscription canceled" / "Your
// plan will end at the current billing period.", false once the plan has ended
// (billing audit 06-12-2026, fault 10; ruling R109). The move stamps the plan-end
// retention hold (ExpireDunning carries planEndRetentionHoldSet), so the email's line
// about older data reads the hold the move just wrote.
func (w *BillingLifecycleWorker) expireDunning(ctx context.Context, now time.Time) {
	// * The same window as the payment-failed notice's and the reminder's deadline (billing.DunningDeadline).
	cutoff := now.AddDate(0, 0, -billing.DunningDays(w.cfg.BillingDunningDays))

	orgs, err := w.db.ExpireDunning(ctx, cutoff, freeEntitlements())
	if err != nil {
		slog.Error("billing lifecycle: expire dunning failed", "component", "billing", "error", err)
		return
	}
	if len(orgs) == 0 {
		return
	}
	slog.Info("billing lifecycle: expired dunning subscriptions", "component", "billing", "count", len(orgs), "cutoff", cutoff)
	for _, orgID := range orgs {
		w.cancelMollieForOrg(ctx, orgID)
		w.notifyPlanEnded(ctx, orgID, now)
	}
}

// cancelMollieForOrg cancels the org's live Mollie subscription so a dunned-out
// org stops being billed. The DB row still carries the subscription id after the
// downgrade (ExpireDunning does not clear it), so this reads it and cancels.
// Already-gone subscriptions are treated as success.
func (w *BillingLifecycleWorker) cancelMollieForOrg(ctx context.Context, orgID string) {
	ob, err := w.db.GetOrganizationBilling(ctx, orgID)
	if err != nil {
		slog.Error("billing lifecycle: get billing for mollie cancel failed", "component", "billing", "org_id", orgID, "error", err)
		return
	}
	if ob == nil || ob.BillingCustomerID == "" || ob.BillingSubscriptionID == "" {
		return
	}
	if cerr := billing.GlobalMollieClient().CancelSubscription(ctx, ob.BillingCustomerID, ob.BillingSubscriptionID); cerr != nil && !billing.IsAlreadyCanceled(cerr) {
		slog.Error("billing lifecycle: cancel mollie subscription failed (entitlements already dropped)", "component", "billing", "org_id", orgID, "subscription_id", ob.BillingSubscriptionID, "error", cerr)
	}
}

// notifyPlanEnded tells a workspace that its plan moved to the free plan (copy round 6, W1-c: "Your plan ended on
// ..."): on endedOn's UTC day, now for a cancellation, the grant's last day for a grant. It replaced, on 06-11-2026,
// the "subscription cancelled" email this pass sent at the period end, whose only words ("Your plan will end at the
// current billing period") are false once it has; that email still goes at the cancel click, where they are true.
// Since 06-12-2026 it is also what a workspace gets when a failed payment runs out (expireDunning). Best-effort like
// the email it replaced, with no kill switch either; exactly once per workspace and day by its dedup key.
func (w *BillingLifecycleWorker) notifyPlanEnded(ctx context.Context, orgID string, endedOn time.Time) {
	// * The hold the move just wrote (round 23, D3 A): its last day, and whether older data goes then. No hold (a row
	// * the move did not stamp) says nothing about it, and the email says the data stays, as it did.
	// * A failed read takes the hold the move just started (it was stamped NOW() + the hold's days a moment ago), so the
	// * email still states the rule rather than saying the data stays.
	var facts notifications.PlanEndRetention
	hold, err := w.db.GetRetentionHoldUntil(ctx, orgID)
	if err != nil {
		slog.Error("billing lifecycle: read the retention hold for the plan-ended email failed", "component", "billing", "org_id", orgID, "error", err)
		approx := time.Now().UTC().AddDate(0, 0, plans.PlanEndRetentionHoldDays)
		hold = &approx
	}
	if hold != nil {
		facts = planEndRetentionFacts(ctx, w.db, orgID, *hold)
	} else {
		facts = planEndRetentionFacts(ctx, noOlderVisit{}, orgID, time.Time{})
	}
	facts.OnlySiteDomain = onlySiteDomain(ctx, w.db, orgID) // ask 18: one site reads its name
	payload, dedupKey, err := planEndedEvent(orgID, endedOn, facts)
	if err != nil {
		slog.Error("billing lifecycle: marshal plan-ended notification failed", "component", "billing", "org_id", orgID, "error", err)
		return
	}
	linkURL := billingSettingsPath
	linkLabel := "view_billing"
	if _, _, err := w.db.CreateAndFanoutEvent(ctx, orgID, notifications.BillingPlanEnded, payload, &linkURL, &linkLabel,
		messaging.ProduceOpts{DedupKey: dedupKey}); err != nil {
		slog.Error("billing lifecycle: fan out plan-ended notification failed", "component", "billing", "org_id", orgID, "error", err)
	}
}

// planEndedEvent is billing_plan_ended's payload and dedup key for a plan that ended on at's UTC day, the billing
// pass's own calendar, with what the email says about the data (planEndRetentionFacts).
func planEndedEvent(orgID string, at time.Time, facts notifications.PlanEndRetention) (json.RawMessage, string, error) {
	endedOn := at.UTC().Format(time.DateOnly)
	payload, err := json.Marshal(notifications.BillingPlanEndedPayload{EndedOn: endedOn, PlanEndRetention: facts})
	if err != nil {
		return nil, "", err
	}
	return payload, "billing_plan_ended:" + orgID + ":" + endedOn, nil
}

// maybeCheckOSSThreshold runs the weekly OSS cross-border-revenue check during its
// pinned slot only. The alerter's per-type cooldown de-duplicates across the hour.
func (w *BillingLifecycleWorker) maybeCheckOSSThreshold(ctx context.Context, now time.Time) {
	utc := now.UTC()
	if utc.Weekday() != ossCheckWeekday || utc.Hour() != ossCheckHour {
		return
	}

	cents, err := w.db.SumEUB2CCrossBorderRevenue(ctx, utc.Year())
	if err != nil {
		slog.Error("billing lifecycle: sum OSS cross-border revenue failed", "component", "billing", "error", err)
		return
	}
	slog.Info("billing lifecycle: OSS threshold check", "component", "billing", "year", utc.Year(), "cross_border_cents", cents)

	switch {
	case cents >= ossThresholdReachedCents:
		w.alerter.Fire(alerts.Alert{
			Type:     alerts.OSSThresholdReached,
			Severity: alerts.Critical,
			Title:    "EU OSS €10,000 threshold reached",
			Details: fmt.Sprintf(
				"Cross-border EU B2C revenue for %d has reached €%.2f (threshold €10,000.00).\n\n"+
					"The flat-BE-VAT simplification is no longer legal. OSS registration and destination "+
					"VAT rates (VAT_OSS_DESTINATION_RATES) must be enabled — this is an owner/accountant "+
					"decision. Do not flip the flag without confirming OSS registration is in place.",
				utc.Year(), float64(cents)/100),
		})
	case cents >= ossThresholdWarnCents:
		w.alerter.Fire(alerts.Alert{
			Type:     alerts.OSSThresholdApproaching,
			Severity: alerts.Warning,
			Title:    "EU OSS threshold at 80%",
			Details: fmt.Sprintf(
				"Cross-border EU B2C revenue for %d has reached €%.2f — 80%% of the €10,000.00 OSS "+
					"registration threshold.\n\nStart the OSS registration + destination-VAT-rate decision "+
					"with the accountant now so the switch is ready before the threshold is crossed.",
				utc.Year(), float64(cents)/100),
		})
	}
}

// noOlderVisit is the plan-ended email's reader when no hold is running: with no day to name, it reports no older visit,
// so the email keeps its "data stays" sentence with the free plan's numbers.
type noOlderVisit struct{}

func (noOlderVisit) OldestCountedPageview(context.Context, string) (time.Time, bool, error) {
	return time.Time{}, false, nil
}
