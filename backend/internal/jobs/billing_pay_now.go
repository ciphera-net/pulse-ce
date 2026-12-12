//go:build !community

package jobs

import (
	"context"
	"fmt"
	"log/slog"
	"time"

	"github.com/ciphera/pulse-backend/internal/billing"
	"github.com/ciphera/pulse-backend/internal/billingstate"
	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/metrics"
)

// "Pay now" in the background (migration 321, ruling R164): POST /api/billing/pay-now charges a past-due team's open
// amount on its saved payment method and waits a few seconds for Mollie's answer; what it does not see settled, the
// payment webhook settles. Two things here keep that true without a person:
//
//   - ReadBackPayNows: a Pay now whose payment is still named on the row an hour after it started (its webhook never
//     came, or failed every time) is read back at Mollie by the billing pass; settled (paid, failed, expired or
//     canceled), it is handed to the payment webhook's own code, which takes the team's billing lock itself, so the
//     webhook arriving later, or twice, finds its work done; still open (a direct debit takes days), it is read again at
//     the next pass. A paid Pay now whose webhook was lost would otherwise leave the team past due, the card change and
//     the tries held back, until day 14 moved it to the free plan.
//   - reconcileOpenAmount: a past-due team whose open amount is not stored (its failure was recorded before the amount
//     was) gets it from the reconciler's hourly read of its subscription, so the Billing page can show it.
//   - reconcileMollieRetry: a past-due team's record of Mollie's own retry of its failed renewal (migration 322) is kept
//     true to Mollie's list by the reconciler's hourly read, so the Billing page says a payment is being processed while
//     Mollie holds one, without a press of Pay now, and stops saying it once Mollie no longer does, its webhook lost or
//     not.

const (
	// payNowReadBackAfter is how long after it started a Pay now whose payment is still named on the row is read back
	// at Mollie: the route itself waits seconds, and a webhook comes within minutes.
	payNowReadBackAfter = time.Hour
	// payNowReadBacksPerPass bounds one pass's read-backs (one Mollie read each). The pass is hourly.
	payNowReadBacksPerPass = 50
)

// payNowReadBackStore is what the read-back uses of *database.Client.
type payNowReadBackStore interface {
	ListPayNowsToReadBack(ctx context.Context, startedBefore time.Time, limit int) ([]database.PayNowToReadBack, error)
	GetOrganizationBilling(ctx context.Context, orgID string) (*database.OrganizationBilling, error)
}

var _ payNowReadBackStore = (*database.Client)(nil)

// payNowReadBackMollie is the Mollie read the read-back makes (billing.MollieAPI has it).
type payNowReadBackMollie interface {
	GetPayment(ctx context.Context, paymentID string) (*billing.MolliePaymentAccessor, error)
}

// ReadBackPayNows is the billing pass's step for Pay now payments whose webhook has not settled them an hour after they
// started (payNowReadBackAfter): each is read at Mollie, and one Mollie holds settled is applied through the payment
// webhook's own code (webhook). Never fails the pass: what could not be read or applied is read again at the next pass.
// Exported so the payment webhook's tests (internal/api) run it against the webhook's own code.
func ReadBackPayNows(ctx context.Context, store payNowReadBackStore, mollie payNowReadBackMollie, webhook PaymentWebhook, now time.Time) {
	due, err := store.ListPayNowsToReadBack(ctx, now.Add(-payNowReadBackAfter), payNowReadBacksPerPass)
	if err != nil {
		metrics.BillingPayNow.WithLabelValues(metrics.PayNowError).Inc()
		slog.Error("billing lifecycle: list Pay now payments to read back failed", "component", "billing", "error", err)
		return
	}
	for _, p := range due {
		if ctx.Err() != nil {
			return
		}
		readBackPayNow(ctx, store, mollie, webhook, p)
	}
}

// readBackPayNow reads one team's Pay now back at Mollie and, when Mollie holds it settled, applies it through the
// payment webhook's own code, outside any lock (that code takes the team's billing lock itself).
func readBackPayNow(ctx context.Context, store payNowReadBackStore, mollie payNowReadBackMollie, webhook PaymentWebhook, p database.PayNowToReadBack) {
	payment, err := mollie.GetPayment(ctx, p.PaymentID)
	if err != nil {
		slog.Warn("billing lifecycle: a Pay now could not be read back at Mollie; read again at the next pass",
			"component", "billing", "org_id", p.OrgID, "paymentID", p.PaymentID, "error", err)
		return
	}
	if payment == nil || payment.ID != p.PaymentID {
		metrics.BillingPayNow.WithLabelValues(metrics.PayNowError).Inc()
		slog.Error("billing lifecycle: Mollie answered the read of a Pay now with another payment, or none; a person should look",
			"component", "billing", "org_id", p.OrgID, "paymentID", p.PaymentID)
		return
	}
	if md := billing.MetadataStrings(payment.Metadata); md["org_id"] != p.OrgID || !billing.IsPayNow(md) {
		metrics.BillingPayNow.WithLabelValues(metrics.PayNowError).Inc()
		slog.Error("billing lifecycle: the payment a team's Pay now names is not a Pay now of that team; a person should look",
			"component", "billing", "org_id", p.OrgID, "paymentID", p.PaymentID, "metadataOrgID", md["org_id"], "metadataType", md["type"])
		return
	}
	switch payment.Status {
	case "paid", "failed", "expired", "canceled":
	default:
		// Open, pending or authorized: a direct debit takes days, and its webhook comes when it settles.
		slog.Debug("billing lifecycle: a Pay now is still open at Mollie; read again at the next pass",
			"component", "billing", "org_id", p.OrgID, "paymentID", p.PaymentID, "mollieStatus", payment.Status)
		return
	}
	if webhook == nil {
		metrics.BillingPayNow.WithLabelValues(metrics.PayNowError).Inc()
		slog.Error("billing lifecycle: a Pay now whose webhook never came is settled at Mollie, and no payment webhook is wired to apply it; read back again at the next pass",
			"component", "billing", "org_id", p.OrgID, "paymentID", p.PaymentID, "mollieStatus", payment.Status)
		return
	}
	metrics.BillingPayNow.WithLabelValues(metrics.PayNowWebhookMissed).Inc()
	slog.Warn("billing lifecycle: a Pay now's webhook has not settled it within the hour; Mollie's own record of it is applied through the payment webhook's code",
		"component", "billing", "org_id", p.OrgID, "paymentID", p.PaymentID, "mollieStatus", payment.Status)
	ignoreReason, err := webhook.ProcessMolliePayment(ctx, payment)
	if err != nil {
		metrics.BillingPayNow.WithLabelValues(metrics.PayNowError).Inc()
		slog.Error("billing lifecycle: the payment webhook's code could not apply a Pay now whose webhook never came; read back again at the next pass",
			"component", "billing", "org_id", p.OrgID, "paymentID", p.PaymentID, "mollieStatus", payment.Status, "error", err)
		return
	}
	ob, err := store.GetOrganizationBilling(ctx, p.OrgID)
	if err != nil {
		metrics.BillingPayNow.WithLabelValues(metrics.PayNowError).Inc()
		slog.Error("billing lifecycle: a Pay now was applied from Mollie's record, and the billing row could not be read after",
			"component", "billing", "org_id", p.OrgID, "paymentID", p.PaymentID, "error", err)
		return
	}
	if ob != nil && ob.PayNowPaymentID == p.PaymentID {
		metrics.BillingPayNow.WithLabelValues(metrics.PayNowError).Inc()
		slog.Error("billing lifecycle: the payment webhook's code processed a Pay now whose webhook never came, and the team still names it; a person should look",
			"component", "billing", "org_id", p.OrgID, "paymentID", p.PaymentID, "mollieStatus", payment.Status, "ignoreReason", ignoreReason)
	}
}

// openAmountStore is what the reconciler's open-amount fill writes (*database.Client).
type openAmountStore interface {
	SetOpenAmountIfUnknown(ctx context.Context, orgID string, cents int64, currency string) (bool, error)
}

// reconcileOpenAmount stores a past-due team's open amount from its subscription as Mollie states it (sched, just read
// for the reconciler's schedule refresh; billing.OpenAmount, what the tries, the card change and a Pay now charge) when
// none is stored for its failure (database.SetOpenAmountIfUnknown): a team whose failure was recorded before the amount
// was stored. A subject that is not past due, or a subscription that states no amount, is left alone, and a known amount
// is never overwritten, so reading it every hour writes once.
func reconcileOpenAmount(ctx context.Context, store openAmountStore, s database.ReconcileSubject, sched billing.MollieSchedule) {
	if s.SubscriptionStatus != billingstate.StatusPastDue || sched.SubscriptionID != s.SubscriptionID {
		return
	}
	cents, currency, ok := billing.OpenAmount(sched)
	if !ok {
		return
	}
	set, err := store.SetOpenAmountIfUnknown(ctx, s.OrganizationID, cents, currency)
	if err != nil {
		slog.Error("billing reconciler: the open amount of a past-due team could not be stored; read again at the next pass",
			"component", "billing", "orgID", s.OrganizationID, "error", err)
		return
	}
	if set {
		slog.Info("billing reconciler: stored the open amount of a past-due team from its subscription",
			"component", "billing", "orgID", s.OrganizationID, "amountCents", cents, "currency", currency)
	}
}

// mollieRetryStore is what the reconciler's record of Mollie's own retries uses (*database.Client).
type mollieRetryStore interface {
	billing.PaymentBookings
	WithBillingLock(ctx context.Context, orgID string, fn func(ctx context.Context) error) error
	GetOrganizationBilling(ctx context.Context, orgID string) (*database.OrganizationBilling, error)
	RecordMollieRetryPayment(ctx context.Context, orgID string, failedAt time.Time, paymentID string) (bool, error)
	EndMollieRetryPayment(ctx context.Context, orgID, paymentID string) (bool, error)
}

var _ mollieRetryStore = (*database.Client)(nil)

// mollieRetryLister is the Mollie read the reconciler makes for it (billing.MollieAPI has it).
type mollieRetryLister interface {
	ListCustomerPayments(ctx context.Context, customerID string, since time.Time) ([]billing.MolliePaymentSummary, error)
}

// reconcileMollieRetry keeps a past-due team's record of Mollie's own retry of its failed renewal
// (mollie_retry_payment_id, migration 322) true to Mollie's list: the payment of the team's subscription that Mollie
// holds in progress, or paid and not booked yet (billing.OpenAmountPaymentsHeld), is recorded, so the Billing page says
// a payment is being processed without a press of Pay now; a recorded one Mollie no longer holds (failed, expired or
// cancelled with its webhook lost) is forgotten. Under the team's billing lock (the lock a Pay now and the payment
// webhook take), the list read inside it, so a webhook that settles the payment comes before or after the whole of it,
// never between the read and the write. A subject that is not past due is left alone: every statement that ends a
// failure resets the record. Never fails the reconciler: what could not be read or written is read again at the next
// pass.
func reconcileMollieRetry(ctx context.Context, store mollieRetryStore, mollie mollieRetryLister, s database.ReconcileSubject, now time.Time) {
	if s.SubscriptionStatus != billingstate.StatusPastDue || s.SubscriptionID == "" || !billing.IsMollieCustomerID(s.BillingCustomerID) {
		return
	}
	err := store.WithBillingLock(ctx, s.OrganizationID, func(ctx context.Context) error {
		ob, err := store.GetOrganizationBilling(ctx, s.OrganizationID)
		if err != nil {
			return err
		}
		if ob == nil || ob.SubscriptionStatus != billingstate.StatusPastDue || ob.PaymentFailedAt == nil || ob.BillingSubscriptionID == "" {
			return nil
		}
		payments, err := mollie.ListCustomerPayments(ctx, ob.BillingCustomerID, now.Add(-reconcileWindow))
		if err != nil {
			return fmt.Errorf("list the team's payments: %w", err)
		}
		hold, err := billing.OpenAmountPaymentsHeld(ctx, store, payments, ob)
		if err != nil {
			return fmt.Errorf("read the bookings of the team's payments: %w", err)
		}
		switch {
		case hold.MollieRetry != "" && hold.MollieRetry != ob.MollieRetryPaymentID:
			recorded, err := store.RecordMollieRetryPayment(ctx, ob.OrganizationID, *ob.PaymentFailedAt, hold.MollieRetry)
			if err != nil {
				return err
			}
			slog.Info("billing reconciler: Mollie holds its own retry of a past-due team's failed renewal; the Billing page says it is being processed",
				"component", "billing", "orgID", ob.OrganizationID, "paymentID", hold.MollieRetry, "recorded", recorded)
		case hold.MollieRetry == "" && ob.MollieRetryPaymentID != "":
			ended, err := store.EndMollieRetryPayment(ctx, ob.OrganizationID, ob.MollieRetryPaymentID)
			if err != nil {
				return err
			}
			slog.Warn("billing reconciler: Mollie no longer holds the retry a past-due team's row recorded (its webhook did not clear it); forgotten",
				"component", "billing", "orgID", ob.OrganizationID, "paymentID", ob.MollieRetryPaymentID, "forgotten", ended)
		}
		return nil
	})
	if err != nil {
		slog.Error("billing reconciler: Mollie's own retry of a past-due team's failed renewal could not be checked; read again at the next pass",
			"component", "billing", "orgID", s.OrganizationID, "error", err)
	}
}
