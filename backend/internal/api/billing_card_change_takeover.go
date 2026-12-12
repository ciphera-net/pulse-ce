//go:build !community

package api

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/ciphera/pulse-backend/internal/billing"
	"github.com/ciphera/pulse-backend/internal/billingstate"
	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/metrics"
)

// The card change while Mollie's subscription is live (design an internal note,
// change 3, option B, ruled 11-12-2026). The checkout used to ask a past-due team for the open amount and leave Mollie's
// subscription running, so Mollie's next retry of the failed renewal could charge the same period again. Now the
// subscription is ended first, as a Pay now ends it, and recorded as a takeover (renewal_takeover_at, the reconciler's
// claim): the checkout then asks for the open amount as for an ended subscription, the paid webhook replaces the
// subscription (settleOpenAmount), and only one party can charge from the moment the checkout opens. Left unpaid, the
// team is on Pulse's tries from the takeover, as after any takeover; the reconciler joins it within the hour, and the
// open checkout payment holds any try back while it is open (billing.OpenAmountPaymentsHeld).

// errCardChangeTakeover: Mollie did not end the team's live subscription, or its state after the cancellation could not
// be read. No checkout starts (502): nothing was charged, and the subscription may still be live. A subscription that
// cannot be read, or states no amount, before anything is asked of Mollie is errCardChangeAmount, as it was before the
// takeover (500): nothing is cancelled for a checkout that could not ask for the amount.
var errCardChangeTakeover = errors.New("card change: Mollie's live subscription was not ended")

// cardChangeTakeoverStore is what ending the live subscription writes (*database.Client).
type cardChangeTakeoverStore interface {
	billing.PaymentBookings
	ClaimRenewalTakeover(ctx context.Context, c database.RenewalTakeoverClaim) (bool, error)
	ReleaseRenewalTakeover(ctx context.Context, orgID string, at time.Time) (bool, error)
	RecordMollieRetryPayment(ctx context.Context, orgID string, failedAt time.Time, paymentID string) (bool, error)
}

var _ cardChangeTakeoverStore = (*database.Client)(nil)

// cardChangeTakeoverMollie is what it asks Mollie.
type cardChangeTakeoverMollie interface {
	GetSubscription(ctx context.Context, customerID, subscriptionID string) (billing.MollieSchedule, error)
	billing.SubscriptionCanceller
	ListCustomerPayments(ctx context.Context, customerID string, since time.Time) ([]billing.MolliePaymentSummary, error)
}

// cardChangeTakeover is what endLiveSubscriptionForCardChange did.
type cardChangeTakeover struct {
	// endedLive: the team's live subscription was ended and the takeover recorded; the checkout asks for the open amount
	// (the audit entry says so).
	endedLive bool
	// plain: the checkout must be a plain card change: a payment of the open amount is held at Mollie (a retry Mollie
	// made before the cancellation), or the takeover was not claimed and the subscription stays live.
	plain bool
}

// endLiveSubscriptionForCardChange ends ob's live Mollie subscription before the card change's checkout opens, under the
// team's billing lock the caller holds, for a past-due team with its failure recorded that is not cancelling and has
// no payment of the open amount in flight (those keep today's checkout: cardChangeCheckoutFor makes it a plain card
// change):
//
//   - the subscription is read; an ended one needs nothing, and one that cannot be read or states no EUR amount is
//     errCardChangeAmount before anything is cancelled;
//   - the team's payments are read at Mollie first: a payment of the open amount in progress there (a retry Mollie
//     created before the reconciler recorded it) leaves the subscription alone, is recorded on the row, and the checkout
//     is a plain card change;
//   - a live one is claimed as a takeover (database.ClaimRenewalTakeover, the compare-and-set the reconciler uses, so the
//     two can never both take a team over) BEFORE Mollie is asked; a claim the row refuses asks Mollie nothing, and the
//     checkout is a plain card change;
//   - the subscription is ended with Pay now's cancellation (billing.EndMollieRetries); Mollie refusing or not answering
//     gives the claim back and starts no checkout (an error);
//   - the team's payments are read again: a retry Mollie made in between is found there, recorded on the row (the
//     Billing page then says a payment is being processed), the checkout is a plain card change and the claim is given
//     back. Payments that cannot be read after the cancellation start no checkout either; the takeover stays.
func endLiveSubscriptionForCardChange(ctx context.Context, store cardChangeTakeoverStore, mollie cardChangeTakeoverMollie,
	ob *database.OrganizationBilling, now time.Time) (cardChangeTakeover, error) {
	switch {
	case ob == nil || ob.SubscriptionStatus != billingstate.StatusPastDue || ob.PaymentFailedAt == nil || ob.CancelAtPeriodEnd:
		return cardChangeTakeover{}, nil
	case !billing.IsMollieCustomerID(ob.BillingCustomerID) || ob.BillingSubscriptionID == "":
		return cardChangeTakeover{}, nil
	case billing.OpenAmountPaymentInFlight(ob, now):
		return cardChangeTakeover{}, nil
	}
	orgID, subscriptionID := ob.OrganizationID, ob.BillingSubscriptionID
	sched, err := mollie.GetSubscription(ctx, ob.BillingCustomerID, subscriptionID)
	if err != nil {
		return cardChangeTakeover{}, fmt.Errorf("%w: read the subscription: %v", errCardChangeAmount, err)
	}
	if sched.Ended() {
		return cardChangeTakeover{}, nil
	}
	if _, currency, ok := billing.OpenAmount(sched); !ok || currency != "EUR" {
		return cardChangeTakeover{}, fmt.Errorf("%w: subscription %s states no EUR amount", errCardChangeAmount, subscriptionID)
	}
	// What Mollie answered is written even if the request's time runs out: a claim left behind is moved by the next.
	writeCtx := context.WithoutCancel(ctx)
	// 🔴 A payment of the open amount Mollie holds in progress (a retry Mollie created within the hour, before the
	// reconciler recorded it on the row) is found BEFORE anything is cancelled, as a Pay now and the reconciler's
	// takeover find it: the subscription is then left alone and the checkout is a plain card change.
	if held, err := cardChangeHeldAtMollie(ctx, writeCtx, store, mollie, ob, now); err != nil {
		return cardChangeTakeover{}, fmt.Errorf("%w: read the team's payments: %v", errCardChangeTakeover, err)
	} else if held {
		slog.Warn("update payment method: Mollie holds a payment of the open amount; nothing cancelled, a plain card change",
			"orgID", orgID, "subscriptionID", subscriptionID)
		return cardChangeTakeover{plain: true}, nil
	}
	claimed, err := store.ClaimRenewalTakeover(ctx, database.RenewalTakeoverClaim{
		OrgID: orgID, FailedAt: *ob.PaymentFailedAt, SubscriptionID: subscriptionID, At: now,
	})
	if err != nil {
		return cardChangeTakeover{}, fmt.Errorf("%w: claim the takeover: %v", errCardChangeTakeover, err)
	}
	if !claimed {
		slog.Warn("update payment method: the takeover was not claimed (the row changed since it was read); Mollie was not asked, a plain card change",
			"orgID", orgID, "subscriptionID", subscriptionID)
		return cardChangeTakeover{plain: true}, nil
	}
	if err := billing.EndMollieRetries(ctx, mollie, ob.BillingCustomerID, subscriptionID); err != nil {
		released, rerr := store.ReleaseRenewalTakeover(writeCtx, orgID, now)
		slog.Warn("update payment method: Mollie did not end the live subscription; the takeover is given back, no checkout",
			"orgID", orgID, "subscriptionID", subscriptionID, "mollieStatus", billing.MollieErrorStatus(err), "released", released,
			"releaseError", rerr)
		return cardChangeTakeover{}, fmt.Errorf("%w: %v", errCardChangeTakeover, err)
	}
	metrics.BillingRenewalRetries.WithLabelValues(metrics.RenewalRetryTakenOver).Inc()
	// Read again: a retry Mollie made between the first read and the cancellation is still found and waited on.
	if held, err := cardChangeHeldAtMollie(ctx, writeCtx, store, mollie, ob, now); err != nil {
		return cardChangeTakeover{}, fmt.Errorf("%w: read the team's payments after the cancellation: %v", errCardChangeTakeover, err)
	} else if held {
		released, rerr := store.ReleaseRenewalTakeover(writeCtx, orgID, now)
		slog.Warn("update payment method: Mollie holds a payment of the open amount made before the cancellation; a plain card change, the takeover given back",
			"orgID", orgID, "subscriptionID", subscriptionID, "released", released, "releaseError", rerr)
		return cardChangeTakeover{plain: true}, nil
	}
	slog.Warn("update payment method: ended the team's live subscription and took the failed renewal over; the checkout asks for the open amount",
		"orgID", orgID, "subscriptionID", subscriptionID, "mollieStatus", sched.Status)
	return cardChangeTakeover{endedLive: true}, nil
}

// cardChangeHeldAtMollie reads the team's payments at Mollie and reports whether one of them holds the open amount back
// (billing.OpenAmountPaymentsHeld: one of Pulse's payments of it, or Mollie's own retry of the failed renewal, open or
// paid and not booked). Mollie's own retry is recorded on the row (writeCtx), so the Billing page the person returns to
// says a payment is being processed, and the next card change and Pay now see it without asking Mollie.
func cardChangeHeldAtMollie(ctx, writeCtx context.Context, store cardChangeTakeoverStore, mollie cardChangeTakeoverMollie,
	ob *database.OrganizationBilling, now time.Time) (bool, error) {
	payments, err := mollie.ListCustomerPayments(ctx, ob.BillingCustomerID, now.Add(-billing.OpenAmountPaymentsLookback))
	if err != nil {
		return false, err
	}
	hold, err := billing.OpenAmountPaymentsHeld(ctx, store, payments, ob)
	if err != nil {
		return false, fmt.Errorf("tell whether the team's payments are booked: %w", err)
	}
	if !hold.Held() {
		return false, nil
	}
	if hold.MollieRetry != "" {
		if _, rerr := store.RecordMollieRetryPayment(writeCtx, ob.OrganizationID, *ob.PaymentFailedAt, hold.MollieRetry); rerr != nil {
			slog.Error("update payment method: Mollie holds a retry of the failed renewal and it could not be recorded on the row; the reconciler records it within the hour",
				"orgID", ob.OrganizationID, "paymentID", hold.MollieRetry, "error", rerr)
		}
	}
	slog.Info("update payment method: Mollie holds a payment of the open amount", "orgID", ob.OrganizationID, "payments", hold.IDs,
		"mollieRetry", hold.MollieRetry)
	return true, nil
}
