//go:build !community

package api

import (
	"context"
	"fmt"
	"log/slog"
	"time"

	"github.com/ciphera/pulse-backend/internal/billing"
	"github.com/ciphera/pulse-backend/internal/billingstate"
	"github.com/ciphera/pulse-backend/internal/database"
)

// A paid charge of the team's own subscription (handleRenewal) whose renewal fell due before it was paid (design
// an internal note, change 4, ruled 11-12-2026: every paid charge, and the
// renewal day kept). R244 started the month's event meter at the renewal for the three ways Pulse collects a late
// renewal (its own tries, Pay now, the card-change checkout); Mollie's own retry of the failed renewal was the fourth way
// and still started it at the payment, so the events between the renewal's day and the payment were counted in no month.
// A direct debit marked paid days after its charge day lost those days the same way.

// renewalLateness is where a paid charge's month starts when that is not the payment (renewalPaidLate).
type renewalLateness struct {
	// renewalDueOn is the day the failed renewal was due, when the charge is a retry of Mollie's of it, paid while the
	// team is past due: the paid period starts on it and the team keeps its billing day (keepRenewalDay). Zero
	// otherwise.
	renewalDueOn billing.ChargeDate
	// usageAnchorAt is where the event meter counts from (database.RenewalInput.UsageAnchorAt); nil counts from the
	// payment.
	usageAnchorAt *time.Time
}

// renewalPaidLate decides renewalLateness for payment, a paid charge of ob's subscription (ob read before it is
// applied), paid at paidAt, for a plan billed every interval:
//
//   - the team is past due with its failure recorded: the charge is Mollie's retry of the failed renewal. Its day is
//     found as the cure finds it (failedRenewalDay, billing.FailedRenewalOf) and the meter counts from
//     billing.OpenAmountUsageAnchor of it, the function R244 uses, so all four ways of paying late start the month in
//     the same place. A renewal day one interval or more before the payment dates nothing (the cure's guard);
//   - otherwise, and when Mollie lists no failed renewal: the meter counts from the charge's own creation at Mollie
//     (the day it was made), when that is earlier than the payment. For a card the two are seconds apart.
//
// billing.RenewalUsageAnchor drops an anchor after the payment, or a month or more before it, and the meter then counts
// from the payment (logged). An error is Mollie's list not answering.
//
// 🔴 A team that chose to cancel at the period's end is leaving, as settleOpenAmount treats it
// (openAmountLeaveSubscription): its charge is booked as before, dated from the payment, with no anchor and never a
// replacement subscription. Its subscription was cancelled at Mollie when it chose to cancel, so a replacement would be
// one nothing ever cancels, charging a team on the free plan a period later.
func (d webhookDeps) renewalPaidLate(ctx context.Context, ob *database.OrganizationBilling, payment *billing.MolliePaymentAccessor,
	paidAt time.Time, interval string) (renewalLateness, error) {
	if ob.CancelAtPeriodEnd {
		slog.Info("renewal: paid by a team cancelling at the period's end; booked from the payment, no replacement subscription",
			"orgID", ob.OrganizationID, "paymentID", payment.ID, "subscriptionID", payment.SubscriptionID)
		return renewalLateness{}, nil
	}
	if ob.SubscriptionStatus == billingstate.StatusPastDue && ob.PaymentFailedAt != nil {
		day, found, err := d.failedRenewalDay(ctx, ob)
		if err != nil {
			return renewalLateness{}, err
		}
		switch {
		case found && billing.AddIntervalDate(day, interval).StartOfDayUTC().After(paidAt):
			due := billing.OpenAmountUsageAnchor(day, ob.PaymentFailedAt)
			anchor := billing.RenewalUsageAnchor(due, paidAt)
			if anchor == nil {
				slog.Warn("renewal: the failed renewal's moment is after the payment or a month or more before it; the events count from the payment",
					"orgID", ob.OrganizationID, "paymentID", payment.ID, "renewalDueOn", day.String(), "paidAt", paidAt)
			}
			return renewalLateness{renewalDueOn: day, usageAnchorAt: anchor}, nil
		case found:
			slog.Warn("renewal: the failed renewal's day is an interval or more before the payment; the period and the events count from the payment",
				"orgID", ob.OrganizationID, "paymentID", payment.ID, "renewalDueOn", day.String())
			return renewalLateness{}, nil
		}
		slog.Warn("renewal: paid while past due, and the failed renewal is not among the customer's payments at Mollie; the events count from the charge",
			"orgID", ob.OrganizationID, "paymentID", payment.ID, "subscriptionID", ob.BillingSubscriptionID, "failedAt", ob.PaymentFailedAt)
	}
	if payment.CreatedAt == nil {
		return renewalLateness{}, nil
	}
	anchor := billing.RenewalUsageAnchor(payment.CreatedAt, paidAt)
	if anchor == nil && payment.CreatedAt.Before(paidAt.AddDate(0, -1, 0)) {
		slog.Warn("renewal: the charge was made a month or more before it was paid; the events count from the payment",
			"orgID", ob.OrganizationID, "paymentID", payment.ID, "createdAt", payment.CreatedAt, "paidAt", paidAt)
	}
	return renewalLateness{usageAnchorAt: anchor}, nil
}

// keepRenewalDay replaces ob's subscription so its next charge falls one interval after renewalDueOn, the day of the
// renewal a retry of Mollie's just paid late (R240's rule, which the other three ways of paying late follow): Mollie
// documents that a paid retry moves the next charge to the payment plus the interval, and the team would otherwise pay
// on a later day from now on. The subscription Mollie charged is ended first (billing.EndMollieRetries: a merchant
// cancellation, which leaves the customer's mandates alone), then a new one starts on renewalDueOn's next interval
// (replaceEndedSubscription, the cure's own replacement, recorded for a redelivery to cancel), on the method the team
// chose last: the mandate that paid, or a newer one the team saved while the retry was at Mollie.
// Ending first means a failure between the two leaves no subscription rather than two: the claim is failed, Mollie
// sends the webhook again, and the next attempt ends nothing more and starts the replacement.
//
// Whether Mollie takes a new start date on a live subscription instead is not measured (design, "Measure before
// building", 2); this is the replacement the code already runs for an ended subscription. A team with no mandate to
// start a subscription on, or a subscription that states no EUR amount, keeps Mollie's day (logged): its paid renewal is
// booked either way.
func (d webhookDeps) keepRenewalDay(ctx context.Context, payment *billing.MolliePaymentAccessor, ob *database.OrganizationBilling,
	sched billing.MollieSchedule, planID, interval string, renewalDueOn billing.ChargeDate) (billing.MollieSchedule, bool, error) {
	// 🔴 Never for a team that is leaving or whose failure is over, whatever the caller decided: the same guard as
	// settleOpenAmount's (openAmountSubscriptionStepFor, openAmountRestores).
	if openAmountSubscriptionStepFor(ob, sched) == openAmountLeaveSubscription || !openAmountRestores(ob) {
		slog.Warn("renewal: no replacement subscription for a team cancelling at the period's end or no longer past due",
			"orgID", ob.OrganizationID, "paymentID", payment.ID, "cancelAtPeriodEnd", ob.CancelAtPeriodEnd, "status", ob.SubscriptionStatus)
		return sched, false, nil
	}
	// The next renewals charge the method the team chose last: a paid retry never takes back a newer one the team saved
	// while it was at Mollie (openAmountMandateFor's rule for a paid try that names no mandate of the team), and the
	// mandate it was paid on otherwise.
	mandateID := openAmountMandateFor(ob, openAmountSettlement{renewalRetry: true}, payment.MandateID)
	if mandateID != payment.MandateID && payment.MandateID != "" {
		// The team's newer method is pinned only while Mollie states it valid; otherwise (invalid, gone, or Mollie not
		// answering) the mandate that just paid, which is valid by definition, so the replacement is never refused and
		// a redelivery never wedges on it.
		stored, err := billing.GlobalMollieClient().GetMandate(ctx, ob.BillingCustomerID, mandateID)
		if err != nil || !billing.RenewalRetryMandateUsable(mandateID, stored) {
			slog.Warn("renewal: the team's newer payment method is not valid at Mollie; the replacement subscription is pinned to the mandate that paid",
				"orgID", ob.OrganizationID, "paymentID", payment.ID, "storedMandateID", mandateID, "mandateStatus", stored.Status,
				"mollieStatus", billing.MollieErrorStatus(err), "paidOnMandateID", payment.MandateID)
			mandateID = payment.MandateID
		}
	}
	if mandateID == "" || sched.AmountCents <= 0 || sched.Currency != "EUR" {
		slog.Warn("renewal: a retry of Mollie's was paid late, and the subscription cannot be replaced; the billing day stays where Mollie moved it",
			"orgID", ob.OrganizationID, "paymentID", payment.ID, "subscriptionID", payment.SubscriptionID, "mandateID", mandateID,
			"amountCents", sched.AmountCents, "currency", sched.Currency)
		return sched, false, nil
	}
	if err := billing.EndMollieRetries(ctx, billing.GlobalMollieClient(), ob.BillingCustomerID, payment.SubscriptionID); err != nil {
		return billing.MollieSchedule{}, false, fmt.Errorf("end the subscription before keeping the billing day: %w", err)
	}
	ended := sched
	ended.Status = "canceled"
	next, err := d.replaceEndedSubscription(ctx, payment, ob, ended, planID, interval, renewalDueOn, billingstate.EventRenewal, mandateID)
	if err != nil {
		return next, false, err
	}
	return next, true, nil
}

// renewedSubscriptionID is the subscription a renewal is booked on: the one it was paid on, or the replacement
// keepRenewalDay started.
func renewedSubscriptionID(paidOn string, sched billing.MollieSchedule, replaced bool) string {
	if replaced && sched.SubscriptionID != "" {
		return sched.SubscriptionID
	}
	return paidOn
}
