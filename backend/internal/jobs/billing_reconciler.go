//go:build !community

package jobs

import (
	"context"
	"log/slog"
	"time"

	"github.com/ciphera/pulse-backend/internal/billing"
	"github.com/ciphera/pulse-backend/internal/billingstate"
	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/metrics"
)

// reconcileWindow is how far back the provider sweep looks.
//
// Stateless each pass — no watermark. A watermark is a stored position that rots:
// it needs backfilling when the window definition changes, it silently narrows the
// sweep if it is ever written wrong, and it is one more piece of derived state to
// keep true. At four billing customers the cost of re-reading 90 days every hour is
// nil, and a watermark can be introduced when scale actually demands it.
const reconcileWindow = 90 * 24 * time.Hour

// unbookedLogLimit bounds how many offending rows a single pass names in the log.
// A systemic write-path regression must not turn one tick into an unbounded write.
const unbookedLogLimit = 20

// reconcileMoneyInvariant asserts that every captured payment has exactly one
// invoice mirror, and refreshes the schedule cache from the provider.
//
// It is a SUB-STEP of the hourly lifecycle pass rather than a worker of its own,
// deliberately: it then runs under billingLifecycleLock, which already provides
// cross-replica mutual exclusion via internal/distributed. In-process dedup is blind
// to the other pod, this service runs two replicas, and that lesson has already been
// paid for once.
//
// A separate faster ticker for tier 1 was considered — one query could run every
// minute — and rejected. The hourly tick already collapses detection latency ~60x
// versus the renewal-overdue rule's ~2.5 days, and both tiers born together on one
// gauge under one lock beats a second scheduler chasing minutes-versus-hour on a
// bookkeeping signal.
//
// Neither tier replaces the renewal-overdue gauge. Three detectors now watch three
// disjoint shapes: the charge that never happened (overdue — invisible to any
// payment-driven scan, because there is no payment), the charge recorded locally but
// unbooked (tier 1), and the charge with no local trace at all (tier 2). Retiring
// any one of them reopens a blind spot.
func (w *BillingLifecycleWorker) reconcileMoneyInvariant(ctx context.Context, now time.Time) {
	w.reconcileLocal(ctx)
	w.reconcileProvider(ctx, now)
}

// reconcileLocal is tier 1: local evidence only, every tick, zero API calls.
func (w *BillingLifecycleWorker) reconcileLocal(ctx context.Context) {
	n, err := w.db.CountChargedButUnbooked(ctx)
	if err != nil {
		// Leave the gauge holding its prior value rather than writing a 0 we did not
		// measure. Publishing 0 on a failed read would turn a database problem into
		// an all-clear, which is worse than a stale number.
		slog.Error("billing reconciler: tier 1 count failed", "component", "billing", "error", err)
		return
	}
	metrics.BillingPaymentsUnreconciled.WithLabelValues("local").Set(float64(n))
	if n == 0 {
		return
	}

	// Name them. "1 unreconciled payment" is not actionable; an org id and a payment
	// id are.
	rows, lerr := w.db.ListChargedButUnbooked(ctx, unbookedLogLimit)
	if lerr != nil {
		slog.Error("billing reconciler: tier 1 detail lookup failed", "component", "billing", "error", lerr, "count", n)
		return
	}
	for orgID, paymentID := range rows {
		slog.Error("billing reconciler: a payment was recorded against an org and never booked",
			"component", "billing", "orgID", orgID, "paymentID", paymentID)
	}
	if n > len(rows) {
		slog.Error("billing reconciler: more unbooked payments than logged",
			"component", "billing", "total", n, "logged", len(rows))
	}
}

// reconcileProvider is tier 2: the sweep against Mollie's own books, plus the
// schedule-cache refresh.
func (w *BillingLifecycleWorker) reconcileProvider(ctx context.Context, now time.Time) {
	subjects, err := w.db.ListReconcileSubjects(ctx)
	if err != nil {
		slog.Error("billing reconciler: list subjects failed", "component", "billing", "error", err)
		return
	}

	since := now.Add(-reconcileWindow)
	unreconciled := 0
	unscannable := 0
	sweptAll := true

	for _, s := range subjects {
		if !billing.IsMollieCustomerID(s.BillingCustomerID) {
			// A pre-Mollie (Chargebee) customer id. Mollie cannot answer for it, so
			// the sweep genuinely cannot cover this org — but the gap is counted
			// rather than passed over, so "0 unreconciled" never quietly means
			// "0 unreconciled among the ones we happened to look at".
			unscannable++
			slog.Debug("billing reconciler: skipping a non-Mollie billing customer id",
				"component", "billing", "orgID", s.OrganizationID, "customerID", s.BillingCustomerID)
			continue
		}

		missing, swept := w.sweepCustomerPayments(ctx, s, since)
		unreconciled += missing
		if !swept {
			sweptAll = false
		}
		w.refreshSchedule(ctx, s, now)
		// A past-due team's record of Mollie's own retry of its failed renewal, kept true to Mollie's list (migration 322).
		reconcileMollieRetry(ctx, w.db, billing.GlobalMollieClient(), s, now)
	}

	metrics.BillingReconcilerUnscannableCustomers.Set(float64(unscannable))
	if !sweptAll {
		// A provider error means this pass did not see everything. Publishing a
		// count anyway would report a partial sweep as a complete one — the same
		// shape as a monitor narrower than its subject. Hold the previous value; the
		// next pass corrects it, and tier 1 is unaffected because it never calls out.
		slog.Warn("billing reconciler: tier 2 sweep incomplete; leaving the provider gauge at its previous value",
			"component", "billing")
		return
	}
	metrics.BillingPaymentsUnreconciled.WithLabelValues("provider").Set(float64(unreconciled))
}

// sweepCustomerPayments lists a customer's recent payments at Mollie and reports how
// many paid ones have no invoice mirror. The bool is false when the provider could
// not be read, so the caller can tell "nothing wrong" from "did not look".
func (w *BillingLifecycleWorker) sweepCustomerPayments(ctx context.Context, s database.ReconcileSubject, since time.Time) (int, bool) {
	payments, err := billing.GlobalMollieClient().ListCustomerPayments(ctx, s.BillingCustomerID, since)
	if err != nil {
		slog.Error("billing reconciler: list customer payments failed",
			"component", "billing", "orgID", s.OrganizationID, "customerID", s.BillingCustomerID, "error", err)
		return 0, false
	}

	ids := make([]string, 0, len(payments))
	byID := make(map[string]billing.MolliePaymentSummary, len(payments))
	for _, p := range payments {
		// Only captured money needs an invoice. An open, failed, expired or canceled
		// payment has none to mirror.
		if p.Status != "paid" {
			continue
		}
		// Nor does a ZERO-amount payment. An invoice mirrors captured money and
		// exists to be a VAT document; €0.00 is not captured money, and no document
		// is owed for it. Mollie produces these for mandate verification and similar
		// flows.
		//
		// 🔴 This was found by the reconciler's own first live pass on staging
		// (16-08-2026): it flagged tr_sgjZ2EGMaQf6Zp3n559UJ, amount 0.00 EUR, on org
		// 2c1f74ec — correctly, by the letter of the invariant, and uselessly. Left
		// in, it would hold a CRITICAL alert non-zero forever over a payment nobody
		// can act on, which is precisely how an alert becomes something people mute.
		// Every other staging payment in the same sweep (13.31, 27.83, 4.85) matched
		// its invoice, so the sweep itself was working.
		if p.AmountCents == 0 {
			slog.Debug("billing reconciler: skipping a zero-amount payment; there is no money to invoice",
				"component", "billing", "orgID", s.OrganizationID, "paymentID", p.ID)
			continue
		}
		ids = append(ids, p.ID)
		byID[p.ID] = p
	}
	if len(ids) == 0 {
		return 0, true
	}

	missing, err := w.db.PaymentsWithoutInvoice(ctx, ids)
	if err != nil {
		slog.Error("billing reconciler: invoice lookup failed",
			"component", "billing", "orgID", s.OrganizationID, "error", err)
		return 0, false
	}
	for _, id := range missing {
		p := byID[id]
		slog.Error("billing reconciler: Mollie holds a captured payment with no invoice mirror",
			"component", "billing", "orgID", s.OrganizationID, "paymentID", id,
			"amount", p.AmountValue, "currency", p.AmountCurrency, "paidAt", p.PaidAt)
	}
	return len(missing), true
}

// refreshSchedule re-reads the subscription's next charge date from Mollie and
// overwrites the stored one on drift. The same read lets a past-due team whose
// subscription Mollie has ended join Pulse's own tries of its renewal
// (reconcileRenewalRetries, migration 308), and stores a past-due team's open
// amount when none is stored (reconcileOpenAmount, migration 321).
//
// This is what makes next_charge_on a materialized CACHE of the authority's answer
// rather than a forecast filed as a fact: it is asserted against its source on every
// pass, so a value that drifts is corrected within the hour instead of surviving
// until someone notices a wrong date on a billing page. It also backstops the
// renewal path — if a webhook exhausted its redeliveries during a Mollie outage, the
// schedule still converges here.
func (w *BillingLifecycleWorker) refreshSchedule(ctx context.Context, s database.ReconcileSubject, now time.Time) {
	if s.SubscriptionID == "" {
		// A grant, or a customer with no live subscription. NULL next_charge_on is
		// the correct state and there is nothing at Mollie to read.
		return
	}
	sched, err := billing.GlobalMollieClient().GetSubscription(ctx, s.BillingCustomerID, s.SubscriptionID)
	if err != nil {
		slog.Warn("billing reconciler: could not read subscription schedule",
			"component", "billing", "orgID", s.OrganizationID, "subscriptionID", s.SubscriptionID, "error", err)
		return
	}
	// On every pass, not only the one that corrects the date: the payment webhook may not have seen Mollie end the
	// subscription (it ended it after its own retries, or the read failed), and a team already past due when the tries
	// shipped had its date corrected before.
	reconcileRenewalRetries(ctx, w.db, billing.GlobalMollieClient(), s, sched, now)
	// The same read stores a past-due team's open amount when its failure was recorded before the amount was (migration
	// 321), so the Billing page can show it.
	reconcileOpenAmount(ctx, w.db, s, sched)
	if sched.NextChargeOn.Equal(s.NextChargeOn) {
		return
	}
	// Mollie is the authority; the column is the cache. Overwrite, and count it —
	// repeated corrections on the same org mean a write path is bypassing the echo,
	// and that is the bug to chase rather than this correction.
	if err := w.db.UpdateNextChargeOn(ctx, s.OrganizationID, sched.NextChargeOn); err != nil {
		slog.Error("billing reconciler: schedule correction failed",
			"component", "billing", "orgID", s.OrganizationID, "error", err)
		return
	}
	metrics.BillingScheduleCorrections.Inc()
	slog.Warn("billing reconciler: next_charge_on disagreed with Mollie and was corrected",
		"component", "billing", "orgID", s.OrganizationID,
		"stored", s.NextChargeOn.String(), "mollie", sched.NextChargeOn.String())
	noteEndedSubscription(s, sched)
}

// noteEndedSubscription speaks up when Mollie has ended the subscription of a team that still pays (billing audit
// 06-12-2026, F14; nothing else reads a subscription's status). It runs on the pass that corrects the next charge date
// to Mollie's empty one, so each ending is counted once and the divergence alert fires once, not every hour.
//   - An active team that is not cancelling: its plan will never renew. Mollie ended the subscription without a
//     failed charge reaching us (a webhook lost for good, a cancellation in Mollie's dashboard). A divergence: a
//     person restarts the subscription or ends the plan.
//   - A past-due team: Mollie's retries of the failed renewal ran out (or its reason cancels at once). Expected inside
//     the failed-payment window: Pulse tries the renewal itself (refreshSchedule lets the team join), paying the open
//     amount starts a new subscription (handleDunningCure), and day 14 moves an unpaid team to the free plan.
//   - A team cancelling at the period's end: its subscription was cancelled at the click. Nothing to say.
func noteEndedSubscription(s database.ReconcileSubject, sched billing.MollieSchedule) {
	if !sched.Ended() {
		return
	}
	switch {
	case s.SubscriptionStatus == billingstate.StatusActive && !s.CancelAtPeriodEnd:
		metrics.BillingStateDivergence.Inc()
		slog.Error("billing reconciler: Mollie ended the subscription of an active team; its plan will never renew",
			"component", "billing", "orgID", s.OrganizationID, "subscriptionID", s.SubscriptionID, "mollieStatus", sched.Status)
	case s.SubscriptionStatus == billingstate.StatusPastDue:
		slog.Info("billing reconciler: Mollie ended a past-due team's subscription; paying the open amount starts a new one",
			"component", "billing", "orgID", s.OrganizationID, "subscriptionID", s.SubscriptionID, "mollieStatus", sched.Status)
	}
}
