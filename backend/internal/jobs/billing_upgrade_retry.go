//go:build !community

package jobs

import (
	"context"
	"log/slog"
	"time"

	"github.com/ciphera/pulse-backend/internal/billing"
	"github.com/ciphera/pulse-backend/internal/billingstate"
	"github.com/ciphera/pulse-backend/internal/config"
	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/metrics"
)

// The retries of a failed upgrade charge (migration 301). An upgrade charges its prorated amount as a one-off payment
// on the team's mandate (handleUpgrade), and Mollie retries only the charges of its own subscriptions: a failed upgrade
// charge used to be dropped at once while the payment-failed email said it would be tried again. The payment webhook
// now schedules a retry a day after each failure (billing.NextUpgradeFailureStep, up to billing.UpgradeRetryLimit), and
// this pass charges the retries that are due:
//
//   - Who: a team whose retry is due, whose pending upgrade still stands, which is active (not past due, not
//     cancelling, not cancelled) and has a mandate (screenUpgradeRetry). A past-due team waits: it is never charged
//     while its renewal is unpaid, and a renewal is retried by Mollie, or by the renewal tries once Mollie has ended
//     the subscription (billing_renewal_retry.go), never by this pass.
//   - What: the prorated amount for what is left of the current period, re-estimated now with the functions the plan
//     change charged the first time (billing.UpgradeCredit, billing.UpgradeCharge; priceUpgradeRetry), so no day already
//     used is credited again. A period that has ended, or nothing due, drops the upgrade: the plan stays.
//   - Never twice: the pass first asks Mollie whether it holds a charge for this team's upgrade that is still open, or
//     paid and not booked yet, and charges nothing if it does. It then claims the retry in the database BEFORE it
//     creates the payment (database.ClaimUpgradeRetry, a compare-and-set under the team's billing lock): a crash, a
//     second replica or a second tick finds the retry claimed and charges nothing. A charge Mollie could not be asked
//     to create gives the claim back (the retry is due again at the next pass, not counted); a charge Mollie refused
//     counts as a failed retry. Once Mollie names the payment the row records it, and its outcome comes from the
//     payment webhook: paid applies the upgrade as a first charge does (handleProrationPaid), failed schedules the
//     next retry or, after the last, drops the upgrade.
//
// The team hears nothing from this pass: the payment-failed email went at the upgrade's first failure.

const (
	// upgradeRetriesPerPass bounds one pass's retries (and Mollie calls: two each). The pass is hourly; a backlog
	// drains over several.
	upgradeRetriesPerPass = 50
	// upgradeRetryPassBudget bounds one pass's time on the retries, inside the billing pass's 10-minute lock. A pass
	// starts no retry once it is spent; what is left waits for the next pass.
	upgradeRetryPassBudget = 2 * time.Minute
	// upgradeRetryClaimLease is how long a claimed retry is left alone when the pass never named its payment (a crash
	// between the claim and the record). After it, the pass acts on the upgrade again, asking Mollie first.
	upgradeRetryClaimLease = time.Hour
)

// upgradeRetryStore is what the upgrade retries use of *database.Client.
type upgradeRetryStore interface {
	ListUpgradeRetriesDue(ctx context.Context, now time.Time, limit int) ([]string, error)
	WithBillingLock(ctx context.Context, orgID string, fn func(ctx context.Context) error) error
	GetOrganizationBilling(ctx context.Context, orgID string) (*database.OrganizationBilling, error)
	GetBillingOffer(ctx context.Context, offerID string) (*database.BillingOffer, error)
	GetInvoiceTotalByPaymentID(ctx context.Context, providerPaymentID string) (int, error)
	PaymentsWithoutInvoice(ctx context.Context, paymentIDs []string) ([]string, error)
	ClaimUpgradeRetry(ctx context.Context, claim database.UpgradeRetryClaim) (bool, error)
	RecordUpgradePayment(ctx context.Context, orgID string, retries int, paymentID string) (bool, error)
	ReleaseUpgradeRetry(ctx context.Context, orgID string, retries int, dueAt time.Time) (bool, error)
	ScheduleUpgradeRetry(ctx context.Context, s database.UpgradeRetrySchedule) (bool, error)
	DropPendingUpgrade(ctx context.Context, d database.UpgradeDrop) (bool, error)
	ClearUpgradeRetry(ctx context.Context, orgID string) error
}

var _ upgradeRetryStore = (*database.Client)(nil)

// upgradeRetryMollie is the two Mollie calls a retry makes (billing.MollieAPI has both).
type upgradeRetryMollie interface {
	ListCustomerPayments(ctx context.Context, customerID string, since time.Time) ([]billing.MolliePaymentSummary, error)
	CreateRecurringPayment(ctx context.Context, customerID, mandateID string, amountCents int64, description, webhookURL string, metadata map[string]string) (string, error)
}

// retryUpgradeCharges is the billing pass's step: every upgrade retry due by now, each under its team's billing lock (the
// lock the plan change, the cancel and the payment webhook take), within upgradeRetryPassBudget by clock. Never fails
// the pass: a team that could not be handled is handled at the next pass, its retry still due.
func retryUpgradeCharges(ctx context.Context, store upgradeRetryStore, mollie upgradeRetryMollie, cfg *config.Config, now time.Time, clock func() time.Time) {
	started := clock()
	due, err := store.ListUpgradeRetriesDue(ctx, now, upgradeRetriesPerPass)
	if err != nil {
		slog.Error("billing lifecycle: list due upgrade retries failed", "component", "billing", "error", err)
		return
	}
	for i, orgID := range due {
		if ctx.Err() != nil {
			return
		}
		if spent := clock().Sub(started); spent >= upgradeRetryPassBudget {
			slog.Info("billing lifecycle: upgrade retries stopped at their time budget; the rest wait for the next pass",
				"component", "billing", "done", i, "left", len(due)-i, "spent", spent.Round(time.Second))
			return
		}
		if err := store.WithBillingLock(ctx, orgID, func(ctx context.Context) error {
			return retryUpgradeCharge(ctx, store, mollie, cfg, orgID, now)
		}); err != nil {
			slog.Error("billing lifecycle: upgrade retry failed; tried again at the next pass", "component", "billing",
				"org_id", orgID, "error", err)
		}
	}
}

// retryUpgradeCharge acts on one team's due retry, under its billing lock: it re-reads the row, decides, and charges,
// drops or waits. An error leaves the row as it was (or as its last compare-and-set left it) for the next pass.
func retryUpgradeCharge(ctx context.Context, store upgradeRetryStore, mollie upgradeRetryMollie, cfg *config.Config, orgID string, now time.Time) error {
	ob, err := store.GetOrganizationBilling(ctx, orgID)
	if err != nil {
		return err
	}
	decision := screenUpgradeRetry(ob, now)
	if decision.action == upgradeRetryPrice {
		in, err := upgradeRetryPricing(ctx, store, cfg, ob)
		if err != nil {
			return err
		}
		decision = priceUpgradeRetry(ob, in, now)
	}
	switch decision.action {
	case upgradeRetryWait:
		slog.Debug("billing lifecycle: upgrade retry waits", "component", "billing", "org_id", orgID, "reason", decision.reason)
		return nil
	case upgradeRetryReset:
		slog.Error("billing lifecycle: upgrade retry state with no upgrade waiting on its charge; retry state reset, any pending change kept",
			"component", "billing", "org_id", orgID, "reason", decision.reason, "pendingPlanID", ob.PendingPlanID)
		return store.ClearUpgradeRetry(ctx, orgID)
	case upgradeRetryDrop:
		return dropUpgrade(ctx, store, ob, metrics.UpgradeRetryDropped, decision.reason, decision.tell, 0)
	case upgradeRetryCharge:
		return chargeUpgradeRetry(ctx, store, mollie, cfg, ob, decision.amountCents, now)
	}
	return nil
}

// chargeUpgradeRetry charges the next retry of ob's pending upgrade: amountCents, re-estimated now. Mollie is asked
// first, then the retry is claimed, then the charge is created and its payment recorded.
func chargeUpgradeRetry(ctx context.Context, store upgradeRetryStore, mollie upgradeRetryMollie, cfg *config.Config,
	ob *database.OrganizationBilling, amountCents int64, now time.Time) error {
	orgID := ob.OrganizationID
	held, err := upgradeChargesHeld(ctx, store, mollie, ob, now)
	if err != nil {
		metrics.BillingUpgradeRetries.WithLabelValues(metrics.UpgradeRetryDeferred).Inc()
		slog.Warn("billing lifecycle: could not read the team's payments at Mollie; upgrade retry charged at the next pass",
			"component", "billing", "org_id", orgID, "error", err)
		return nil
	}
	if len(held) > 0 {
		metrics.BillingUpgradeRetries.WithLabelValues(metrics.UpgradeRetryDeferred).Inc()
		slog.Warn("billing lifecycle: Mollie holds an upgrade charge for this team that is open, or paid and not booked; no second charge",
			"component", "billing", "org_id", orgID, "payments", held)
		return nil
	}

	claimed, err := store.ClaimUpgradeRetry(ctx, database.UpgradeRetryClaim{
		OrgID:           orgID,
		Retries:         ob.UpgradeRetries,
		MaxRetries:      billing.UpgradeRetryLimit,
		PendingPlanID:   ob.PendingPlanID,
		PendingLimit:    ob.PendingLimit,
		PendingInterval: ob.PendingInterval,
		Now:             now,
		LeaseUntil:      now.Add(upgradeRetryClaimLease),
	})
	if err != nil {
		return err
	}
	if !claimed {
		slog.Warn("billing lifecycle: upgrade retry not claimed; the row changed since it was read, nothing charged",
			"component", "billing", "org_id", orgID)
		return nil
	}
	retries := ob.UpgradeRetries + 1

	paymentID, err := mollie.CreateRecurringPayment(ctx, ob.BillingCustomerID, ob.BillingMandateID, amountCents,
		billing.UpgradePaymentDescription(ob.PendingPlanID), cfg.MollieWebhookURL(),
		billing.UpgradePaymentMetadata(orgID, ob.PendingPlanID, ob.PendingInterval, ob.PendingLimit))
	// What Mollie answered is written even if the pass is being stopped: a write lost here leaves only the lease.
	ctx = context.WithoutCancel(ctx)
	switch {
	case err == nil:
		metrics.BillingUpgradeRetries.WithLabelValues(metrics.UpgradeRetryCharged).Inc()
		recorded, rerr := store.RecordUpgradePayment(ctx, orgID, retries, paymentID)
		if rerr != nil || !recorded {
			// The charge exists either way; its webhook applies a paid one, and the claim's lease lets the next passes
			// ask Mollie about it before they charge again.
			slog.Error("billing lifecycle: upgrade retry charged but its payment was not recorded",
				"component", "billing", "org_id", orgID, "paymentID", paymentID, "recorded", recorded, "error", rerr)
		}
		slog.Info("billing lifecycle: upgrade retry charged", "component", "billing", "org_id", orgID,
			"paymentID", paymentID, "retry", retries, "amountCents", amountCents, "pendingPlanID", ob.PendingPlanID)
		return nil
	case billing.IsMollieRefusal(err):
		// Mollie refused the charge (a mandate no longer valid, an amount it will not take): a definite answer for
		// this retry, which counts as failed, as a payment that failed would.
		slog.Warn("billing lifecycle: Mollie refused an upgrade retry charge; counted as a failed retry",
			"component", "billing", "org_id", orgID, "retry", retries, "error", err)
		if retries >= billing.UpgradeRetryLimit {
			return dropUpgrade(ctx, store, ob, metrics.UpgradeRetryGivenUp, "Mollie refused the last retry", true, amountCents)
		}
		scheduled, serr := store.ScheduleUpgradeRetry(ctx, database.UpgradeRetrySchedule{
			OrgID: orgID, Retries: retries, DueAt: now.Add(billing.UpgradeRetryEvery), FailedAmountCents: amountCents,
		})
		if serr != nil {
			return serr
		}
		if scheduled {
			metrics.BillingUpgradeRetries.WithLabelValues(metrics.UpgradeRetryScheduled).Inc()
		}
		return nil
	default:
		// Mollie could not be reached: give the claim back. The retry is not counted and is due at the next pass,
		// which asks Mollie first in case the charge was created after all.
		metrics.BillingUpgradeRetries.WithLabelValues(metrics.UpgradeRetryDeferred).Inc()
		released, rerr := store.ReleaseUpgradeRetry(ctx, orgID, retries, now)
		slog.Warn("billing lifecycle: upgrade retry charge failed at Mollie; claim given back, tried again at the next pass",
			"component", "billing", "org_id", orgID, "retry", retries, "error", err, "released", released, "releaseError", rerr)
		return rerr
	}
}

// dropUpgrade ends ob's pending upgrade, the plan kept, as a failed upgrade charge always ended it, and counts it under
// outcome (dropped, or given_up when its last retry failed). tell records the drop for the retries-ended email
// (database.UpgradeDrop.Notify) with amountCents, or with the last failed charge's amount the row kept when it is 0.
func dropUpgrade(ctx context.Context, store upgradeRetryStore, ob *database.OrganizationBilling, outcome, reason string, tell bool,
	amountCents int64) error {
	dropped, err := store.DropPendingUpgrade(ctx, database.UpgradeDrop{
		OrgID: ob.OrganizationID, PlanID: ob.PendingPlanID, Limit: ob.PendingLimit, Interval: ob.PendingInterval,
		Notify: tell, AmountCents: amountCents,
	})
	if err != nil {
		return err
	}
	if dropped {
		metrics.BillingUpgradeRetries.WithLabelValues(outcome).Inc()
		slog.Warn("billing lifecycle: pending upgrade dropped, plan kept", "component", "billing",
			"org_id", ob.OrganizationID, "reason", reason, "pendingPlanID", ob.PendingPlanID, "retriesMade", ob.UpgradeRetries,
			"teamTold", tell)
	}
	return nil
}

// upgradeRetryAction is what the pass does with one team's due retry.
type upgradeRetryAction int

const (
	// upgradeRetryWait: nothing now (not due, or the team is past due); the retry stays as it is.
	upgradeRetryWait upgradeRetryAction = iota
	// upgradeRetryPrice: the team may be charged; price the retry (priceUpgradeRetry) to decide.
	upgradeRetryPrice
	// upgradeRetryCharge: charge amountCents.
	upgradeRetryCharge
	// upgradeRetryDrop: end the pending upgrade, the plan kept.
	upgradeRetryDrop
	// upgradeRetryReset: retry state on a row whose pending change is not an upgrade waiting on its charge; reset it,
	// the pending change kept.
	upgradeRetryReset
)

// upgradeRetryDecision is what screenUpgradeRetry or priceUpgradeRetry decided, with why.
type upgradeRetryDecision struct {
	action      upgradeRetryAction
	reason      string
	amountCents int64
	// tell: a drop after the upgrade's retries (no retry left, no mandate, the period ended) is recorded for the
	// retries-ended email. Not a team cancelling or no longer active (its own messages cover it), nor a change with no
	// price or nothing due.
	tell bool
}

// screenUpgradeRetry decides, from the team's billing row alone, whether its retry may be charged at now: due, a
// pending upgrade that still stands, an active team that is not cancelling, with a mandate, retries left. The
// conditions are the ones database.ClaimUpgradeRetry requires again in its statement.
func screenUpgradeRetry(ob *database.OrganizationBilling, now time.Time) upgradeRetryDecision {
	switch {
	case ob == nil || ob.UpgradeRetryAt == nil:
		return upgradeRetryDecision{action: upgradeRetryWait, reason: "no retry scheduled"}
	case ob.UpgradeRetryAt.After(now):
		return upgradeRetryDecision{action: upgradeRetryWait, reason: "not due"}
	case ob.PendingPlanID == "":
		return upgradeRetryDecision{action: upgradeRetryReset, reason: "no pending change"}
	case ob.SubscriptionStatus == billingstate.StatusPastDue:
		// Its renewal failed: Mollie retries it, or the renewal tries do once Mollie has ended the subscription, and the
		// team is charged nothing else until it has paid.
		return upgradeRetryDecision{action: upgradeRetryWait, reason: "past due"}
	case ob.SubscriptionStatus != billingstate.StatusActive:
		return upgradeRetryDecision{action: upgradeRetryDrop, reason: "not active (" + ob.SubscriptionStatus + ")"}
	case ob.CancelAtPeriodEnd:
		return upgradeRetryDecision{action: upgradeRetryDrop, reason: "cancelling at the period's end"}
	case ob.BillingCustomerID == "" || ob.BillingMandateID == "":
		return upgradeRetryDecision{action: upgradeRetryDrop, reason: "no mandate", tell: true}
	case ob.UpgradeRetries >= billing.UpgradeRetryLimit:
		return upgradeRetryDecision{action: upgradeRetryDrop, reason: "no retries left", tell: true}
	}
	return upgradeRetryDecision{action: upgradeRetryPrice}
}

// upgradeRetryInputs is what pricing a retry reads: when the pending change applies, the new plan's price for a full
// interval in the team's VAT scenario, and what the team actually paid for its current period.
type upgradeRetryInputs struct {
	timing        string // billing.PendingChangeTimingOf
	newTotalCents int64
	newTotalOK    bool // false: the price list does not hold the pending plan
	paidCents     int64
}

// upgradeRetryPricing reads upgradeRetryInputs for ob. The VAT scenario is the stored VAT id's, which checkout and the
// billing settings validate before they store one, as the payment webhook books the charge with (scenarioFor): no live
// VIES call, and the amount charged and the invoice booked agree.
func upgradeRetryPricing(ctx context.Context, store upgradeRetryStore, cfg *config.Config, ob *database.OrganizationBilling) (upgradeRetryInputs, error) {
	timing, err := billing.PendingChangeTimingOf(ctx, store, ob)
	if err != nil {
		return upgradeRetryInputs{}, err
	}
	ossEnabled := cfg != nil && cfg.VATOSSDestinationRates
	scenario := billing.DetermineVATScenario(ob.BillingCountry, ob.VatID, ob.VatID != "")
	in := upgradeRetryInputs{timing: timing}
	if listCents, ok := billing.GetPriceCentsOK(ob.PendingPlanID, ob.PendingLimit, ob.PendingInterval); ok {
		_, _, in.newTotalCents = billing.ChargeForListPrice(listCents, scenario, ob.BillingCountry, ossEnabled)
		in.newTotalOK = true
	}
	in.paidCents = billing.ActualPaidCents(ctx, store, ob, scenario, ossEnabled)
	return in, nil
}

// priceUpgradeRetry decides what a retry the screen let through charges at now, with the plan change's own arithmetic
// (billing.UpgradeCredit, billing.UpgradeCharge): the new plan's price for a full interval, less what is left of the
// current period's payment, so a day already used on the current plan is never credited. The upgrade is dropped when
// its period has ended (the current plan's renewal is due, and charging now would bill the new plan over a period the
// renewal bills too) or when nothing is due any more.
func priceUpgradeRetry(ob *database.OrganizationBilling, in upgradeRetryInputs, now time.Time) upgradeRetryDecision {
	switch in.timing {
	case billing.PendingChangeOnPayment:
	case billing.PendingChangeOnRenewal:
		return upgradeRetryDecision{action: upgradeRetryReset, reason: "the pending change is a downgrade"}
	default:
		return upgradeRetryDecision{action: upgradeRetryDrop, reason: "the pending change has no price"}
	}
	if !in.newTotalOK {
		return upgradeRetryDecision{action: upgradeRetryDrop, reason: "the pending change has no price"}
	}
	if ob.NextChargeOn.IsZero() || !now.Before(ob.NextChargeOn.StartOfDayUTC()) {
		return upgradeRetryDecision{action: upgradeRetryDrop, reason: "the period ended", tell: true}
	}
	credit := billing.UpgradeCredit(ob.NextChargeOn, ob.BillingInterval, in.paidCents, now)
	amount := billing.UpgradeCharge(in.newTotalCents, credit)
	if amount <= 0 {
		return upgradeRetryDecision{action: upgradeRetryDrop, reason: "nothing is due"}
	}
	return upgradeRetryDecision{action: upgradeRetryCharge, amountCents: amount}
}

// upgradeChargesHeld returns the upgrade charges of ob's team that Mollie still holds open, or holds as paid while Pulse
// has not booked them (no invoice mirror: the payment webhook has not applied them yet). Either means the upgrade may
// already be paid or on its way, and a second charge would charge twice: after a charge whose creation Mollie never
// confirmed, a crash between a charge and its record, or a webhook not processed yet. Paid charges are read back as far
// as the reconciler reads (reconcileWindow).
func upgradeChargesHeld(ctx context.Context, store upgradeRetryStore, mollie upgradeRetryMollie, ob *database.OrganizationBilling, now time.Time) ([]string, error) {
	payments, err := mollie.ListCustomerPayments(ctx, ob.BillingCustomerID, now.Add(-reconcileWindow))
	if err != nil {
		return nil, err
	}
	open, paid := upgradeChargesAt(payments, ob.OrganizationID)
	if len(paid) == 0 {
		return open, nil
	}
	unbooked, err := store.PaymentsWithoutInvoice(ctx, paid)
	if err != nil {
		return nil, err
	}
	return append(open, unbooked...), nil
}

// upgradeChargesAt sorts a customer's Mollie payments for orgID's upgrade charges (billing.PaymentTypeProrationUpgrade):
// the ones still open (open, pending, authorized), and the paid ones. Any other payment, or another team's, is left out.
func upgradeChargesAt(payments []billing.MolliePaymentSummary, orgID string) (open, paid []string) {
	for _, p := range payments {
		if p.Metadata["type"] != billing.PaymentTypeProrationUpgrade || p.Metadata["org_id"] != orgID {
			continue
		}
		switch p.Status {
		case "open", "pending", "authorized":
			open = append(open, p.ID)
		case "paid":
			paid = append(paid, p.ID)
		}
	}
	return open, paid
}
