//go:build !community

package api

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/ciphera/pulse-backend/internal/billing"
	"github.com/ciphera/pulse-backend/internal/billingstate"
	"github.com/ciphera/pulse-backend/internal/config"
	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/jobs"
	"github.com/ciphera/pulse-backend/internal/metrics"
)

// POST /api/billing/pay-now (ruling R164, migration 321): a past-due team's owner pays the open amount in one click.
//
//   - With the team's saved payment method still valid at Mollie (ruling R171: only that one, never another of the
//     customer's mandates), Pulse charges it there: a one-off recurring payment of the open amount, typed as the dunning
//     cure, so a paid one restores the plan through the cure's code. A card answers within seconds, so the route waits a
//     few (payNowWait) and answers paid, failed (with Mollie's checkout to pay with another card) or processing (a
//     direct debit takes days; the payment webhook settles it).
//   - With no valid saved payment method (none, or revoked: Mollie revokes a subscription's fixed mandate when it ends
//     the subscription at a declined renewal), Mollie's checkout for the open amount opens at once: the card change's
//     (startCardChangeCheckout), the path "Update payment method" takes.
//
// 🔴 A Pay now ends Mollie's own retries first (ruling R239). While the team's subscription is live after the failed
// renewal, Mollie retries the charge itself (a direct debit's retries). When Mollie holds none of them in progress, the
// Pay now cancels the live subscription (a merchant cancellation keeps the customer's mandates), reads the team's
// payments at Mollie again, and charges as for a subscription Mollie has ended (endMollieRetries); the payment webhook
// then starts a new subscription when the open amount is paid. A retry Mollie holds in progress, or paid and not booked,
// is never overridden: nothing is charged, the retry is recorded on the row (mollie_retry_payment_id, migration 322) and
// the answer is payment_in_progress, so the Billing page says a payment is being processed. Pulse's own tries keep their
// rule: never while the subscription is live (ruling R163).
//
// 🔴 One payment of the open amount at a time: refused while one of Pulse's tries, another Pay now (a second click), the
// card change's checkout, an upgrade charge or Mollie's own retry of the team is at Mollie or may be
// (billing.PayNowRefusalFor on the row, then billing.OpenAmountPaymentsHeld on Mollie's list: the billing pass's rule,
// read before the subscription is cancelled and again after), and the Pay now is claimed on the row under the team's
// billing lock before Mollie is asked to create the payment (database.ClaimPayNow).
//
// Request: {"amount_cents": 1500, "currency": "EUR"}, the open amount the page shows (the Billing read's open_amount).
// Nothing is charged unless it is the open amount Mollie states now: a page showing another one gets 409
// amount_changed with the amount.
//
// Answers:
//
//	200 {"state": "paid"}                               paid on the saved method; the plan is restored
//	200 {"state": "processing"}                         charged on the saved method, not settled within the wait
//	200 {"state": "failed", "checkout_url": "..."}      the saved method was declined: open Mollie's checkout
//	                                                    (no checkout_url when it could not be opened)
//	200 {"state": "checkout", "checkout_url": "..."}    no valid saved method: open Mollie's checkout
//	409 {"error", "code": "not_past_due" | "cancelling" | "no_open_amount" | "payment_in_progress" |
//	     "amount_changed" (with "open_amount")}
//	                                                    nothing charged
//	400 a body without the amount; 403 not the owner (billing.manage)
//	502 {"error", "code": "mollie_unavailable"}         Mollie could not be read, refused for a reason that says
//	                                                    nothing of the team, or did not cancel a live subscription:
//	                                                    nothing charged, try again
//	502 {"error", "code": "mollie_unclear"}             Mollie did not answer the charge clearly: it may exist, so a
//	                                                    new Pay now is refused for an hour, then Mollie's list decides
//	500 a database read or write failed before anything was charged

// payNowBudget bounds one Pay now end to end, inside the server's 30-second write timeout (cmd/server/main.go).
const payNowBudget = 24 * time.Second

// payNowWait is how long a Pay now waits for Mollie to settle a payment on the saved method before it answers
// processing. A card answers within seconds; a direct debit takes days, and its webhook settles it.
const payNowWait = 8 * time.Second

// payNowPoll is how often the payment is read back while the route waits.
const payNowPoll = time.Second

// payNowCheckoutReserve is the part of payNowBudget the wait leaves for opening Mollie's checkout after a decline.
const payNowCheckoutReserve = 8 * time.Second

// payNowCheckoutMethod is the method Mollie's checkout opens with, as the card change's does when it is not told one:
// after a declined card, paying with another card.
const payNowCheckoutMethod = "creditcard"

// The states of a Pay now that went ahead, as its 200's "state".
const (
	payNowStatePaid       = "paid"
	payNowStateProcessing = "processing"
	payNowStateFailed     = "failed"
	payNowStateCheckout   = "checkout"
)

// The codes of a Pay now's 502, beside billing's refusal codes (its 409s).
const (
	payNowMollieUnavailable = "mollie_unavailable"
	payNowMollieUnclear     = "mollie_unclear"
)

// payNowMessages are the answers' "error" texts, by code. The dashboard words what a person reads from the code.
var payNowMessages = map[string]string{
	billing.PayNowNotPastDue:    "There is no open amount to pay.",
	billing.PayNowCancelling:    "This team is cancelling its plan, so there is nothing to pay.",
	billing.PayNowNoOpenAmount:  "We couldn't read the open amount, so nothing was charged.",
	billing.PayNowInProgress:    "A payment of the open amount is already being processed.",
	billing.PayNowAmountChanged: "The open amount has changed, so nothing was charged.",
	payNowMollieUnavailable:     "We couldn't reach our payment provider, so nothing was charged. Please try again.",
	payNowMollieUnclear:         "Our payment provider didn't confirm the payment. Please check again in a few minutes before you try again.",
}

// payNowAmount is an amount as the Billing read's open_amount and a Pay now's request carry it: cents, VAT included,
// and the currency.
type payNowAmount struct {
	AmountCents int64  `json:"amount_cents"`
	Currency    string `json:"currency"`
}

// payNowRequest is POST /api/billing/pay-now's body: the open amount the page shows.
type payNowRequest struct {
	AmountCents *int64 `json:"amount_cents"`
	Currency    string `json:"currency"`
}

// payNowView is what the Billing read (GET /api/billing/subscription) says of a past-due team's open amount and its Pay
// now, from the billing row alone, never from Mollie (rulings R164, R231, R232):
//
//	open_amount         {"amount_cents", "currency"}: what the failed renewal tried to take, VAT included, which "Pay
//	                    {amount} now" pays; null while not known (the reconciler fills it within the hour for a team
//	                    whose failure was recorded before it was stored)
//	next_try_at         when Pulse's next try of the failed renewal is due, absent while none is ahead
//	                    (billing.NextRenewalTry)
//	dunning_ends_at     when the team moves to the free plan without a payment (billing.DunningDeadline; the billing
//	                    pass moves it within the hour after)
//	payment_processing  a payment of the open amount is at Mollie: a Pay now's, a try's, or Mollie's own retry of the
//	                    failed renewal that a Pay now or the reconciler found (a direct debit takes days)
//	pay_now_available   the owner may press "Pay {amount} now", as far as the row tells: past due, not cancelling, the
//	                    open amount known, nothing of it at Mollie or claimed (billing.PayNowRefusalFor). The route
//	                    checks it all again when it is pressed, and asks Mollie what the row cannot tell: a payment
//	                    Mollie holds (payment_in_progress)
//
// The failure's date is payment_failed_at, which the read carries already.
type payNowView struct {
	OpenAmount        *payNowAmount
	NextTryAt         *time.Time
	DunningEndsAt     time.Time
	PaymentProcessing bool
	Available         bool
}

// payNowViewOf is ob's payNowView at now; ok is false for a team that is not past due with its failure recorded, whose
// read carries none of it.
func payNowViewOf(ob *database.OrganizationBilling, dunningDays int, now time.Time) (payNowView, bool) {
	if ob == nil || ob.SubscriptionStatus != billingstate.StatusPastDue || ob.PaymentFailedAt == nil {
		return payNowView{}, false
	}
	v := payNowView{
		DunningEndsAt:     billing.DunningDeadline(*ob.PaymentFailedAt, dunningDays),
		PaymentProcessing: billing.PaymentProcessing(ob),
	}
	if ob.OpenAmountCents != nil && *ob.OpenAmountCents > 0 && ob.OpenAmountCurrency != "" {
		v.OpenAmount = &payNowAmount{AmountCents: *ob.OpenAmountCents, Currency: ob.OpenAmountCurrency}
	}
	if next, ok := billing.NextRenewalTry(ob); ok {
		v.NextTryAt = &next
	}
	_, mayPay := billing.PayNowRefusalFor(ob, now)
	v.Available = mayPay && v.OpenAmount != nil
	return v, true
}

// payNowStore is what a Pay now uses of *database.Client.
type payNowStore interface {
	paymentMethodUpdateRecorder
	billing.PaymentBookings
	billingAuditWriter
	WithBillingLock(ctx context.Context, orgID string, fn func(ctx context.Context) error) error
	GetOrganizationBilling(ctx context.Context, orgID string) (*database.OrganizationBilling, error)
	RefreshOpenAmount(ctx context.Context, orgID string, failedAt time.Time, cents int64, currency string) (bool, error)
	RecordMollieRetryPayment(ctx context.Context, orgID string, failedAt time.Time, paymentID string) (bool, error)
	ClaimPayNow(ctx context.Context, claim database.PayNowClaim) (bool, error)
	RecordPayNowPayment(ctx context.Context, orgID string, startedAt time.Time, paymentID string) (bool, error)
	ReleasePayNow(ctx context.Context, orgID string, startedAt time.Time) (bool, error)
	EndPayNow(ctx context.Context, orgID, paymentID string) (bool, error)
}

var _ payNowStore = (*database.Client)(nil)

// PayNowHandler serves POST /api/billing/pay-now for the team's owner (billing.manage). payments is the payment
// webhook's own code (NewMolliePaymentProcessor): a Pay now Mollie says is paid within the wait is applied through it
// before the answer, so the Billing page the person returns to shows the plan restored; the webhook arriving after finds
// its claim done.
func PayNowHandler(db payNowStore, cfg *config.Config, payments jobs.PaymentWebhook) gin.HandlerFunc {
	return payNowHandler(payNow{store: db, cfg: cfg, payments: payments, clock: time.Now, pause: sleepContext})
}

// payNowHandler is PayNowHandler with its collaborators given: the tests give a clock and a wait of their own.
func payNowHandler(p payNow) gin.HandlerFunc {
	return func(c *gin.Context) {
		orgID := c.GetString("organizationID")
		c.Header("Cache-Control", "no-store")
		var req payNowRequest
		if err := c.ShouldBindJSON(&req); err != nil || req.AmountCents == nil || *req.AmountCents <= 0 || req.Currency == "" {
			BadRequest(c, "Invalid request body: amount_cents and currency, the open amount the page shows, are required")
			return
		}
		// Detached from the person's connection and bounded: a payment Mollie is asked to make is recorded however the
		// request ends (a tab closed while it waits), and all of it ends inside the server's write timeout.
		ctx, cancel := context.WithTimeout(context.WithoutCancel(c.Request.Context()), payNowBudget)
		defer cancel()
		res := p.runPayNow(ctx, orgID, payNowAmount{AmountCents: *req.AmountCents, Currency: req.Currency})
		metrics.BillingPayNow.WithLabelValues(res.outcome).Inc()
		// The audit row of a Pay now that charged, or opened Mollie's checkout: the open amount and what came of it, never
		// a card detail. Written as a literal, which the audit-action list test reads (testdata/audit_actions.txt).
		if res.audit != nil {
			auditBillingAction(c, ctx, p.store, orgID, "billing_pay_now_started", "subscription", res.audit)
		}
		c.JSON(res.status, res.body)
	}
}

// payNow is one Pay now's collaborators: the store, Mollie (billing.GlobalMollieClient), the payment webhook's code, and
// the clock and the wait, which the tests replace.
type payNow struct {
	store    payNowStore
	cfg      *config.Config
	payments jobs.PaymentWebhook
	clock    func() time.Time
	pause    func(ctx context.Context, d time.Duration) error
}

// payNowResult is how a Pay now is answered: the status and body, the outcome it is counted under
// (metrics.BillingPayNow), and the audit row's details (nil for none: nothing was charged or opened).
type payNowResult struct {
	status  int
	body    gin.H
	outcome string
	audit   map[string]interface{}
}

// payNowStep is what the locked half of a Pay now decided: an answer, or a payment created on the saved method to wait
// on outside the lock.
type payNowStep struct {
	ended     *payNowResult
	paymentID string
	open      payNowAmount
	createdAt time.Time
}

func payNowEnds(r payNowResult) payNowStep { return payNowStep{ended: &r} }

// payNowRefused is a 409: nothing charged, nothing opened. open, when set, is the open amount the answer carries.
func payNowRefused(code string, open *payNowAmount) payNowResult {
	body := gin.H{"error": payNowMessages[code], "code": code}
	if open != nil {
		body["open_amount"] = *open
	}
	return payNowResult{status: http.StatusConflict, body: body, outcome: metrics.PayNowRefused}
}

// payNowMollieError is a 502: Mollie could not be read, refused for a reason that says nothing of the team, or did not
// answer the charge clearly (audit names the open amount for a charge that may exist).
func payNowMollieError(code string, audit map[string]interface{}) payNowResult {
	return payNowResult{status: http.StatusBadGateway, body: gin.H{"error": payNowMessages[code], "code": code},
		outcome: metrics.PayNowError, audit: audit}
}

// payNowInternalError is a 500: a database read or write failed before anything was charged.
func payNowInternalError() payNowResult {
	return payNowResult{status: http.StatusInternalServerError, body: gin.H{"error": "We couldn't start the payment. Please try again."},
		outcome: metrics.PayNowError}
}

// payNowAudit is the audit row's details: the open amount and what came of the Pay now.
func payNowAudit(open payNowAmount, result string) map[string]interface{} {
	return map[string]interface{}{"open_amount_cents": open.AmountCents, "currency": open.Currency, "result": result}
}

// runPayNow is one Pay now: the decision, the claim and the charge under the team's billing lock (decidePayNow), then, outside it so
// the payment webhook can take it, the wait for Mollie's answer (awaitPayNowPayment).
func (p payNow) runPayNow(ctx context.Context, orgID string, asked payNowAmount) payNowResult {
	now := p.clock().UTC().Truncate(time.Microsecond)
	var step payNowStep
	if err := p.store.WithBillingLock(ctx, orgID, func(ctx context.Context) error {
		step = p.decidePayNow(ctx, orgID, asked, now)
		return nil
	}); err != nil {
		slog.Error("pay now: billing lock failed; nothing charged", "error", err, "orgID", orgID)
		return payNowInternalError()
	}
	if step.ended != nil {
		return *step.ended
	}
	return p.awaitPayNowPayment(ctx, orgID, step)
}

// decidePayNow is the locked half of a Pay now: it reads the team's row and refuses, reads the open amount and the team's
// payments at Mollie and refuses, reads the saved payment method, ends Mollie's own retries when the subscription is
// still live (endMollieRetries, which reads the payments again), then charges the saved payment method when Mollie
// states it valid (claimed first), or opens Mollie's checkout when it is not. Everything that can refuse is read before
// the subscription is cancelled.
func (p payNow) decidePayNow(ctx context.Context, orgID string, asked payNowAmount, now time.Time) payNowStep {
	ob, err := p.store.GetOrganizationBilling(ctx, orgID)
	if err != nil {
		slog.Error("pay now: read billing failed; nothing charged", "error", err, "orgID", orgID)
		return payNowEnds(payNowInternalError())
	}
	if code, ok := billing.PayNowRefusalFor(ob, now); !ok {
		slog.Info("pay now: refused", "orgID", orgID, "code", code)
		return payNowEnds(payNowRefused(code, nil))
	}
	mollie := billing.GlobalMollieClient()

	// The open amount, as the tries and the card change read it (billing.OpenAmount): what the subscription charges.
	sched, err := mollie.GetSubscription(ctx, ob.BillingCustomerID, ob.BillingSubscriptionID)
	if err != nil {
		if billing.IsMollieFinalAnswer(err) {
			slog.Error("pay now: Mollie does not show the team's subscription; its open amount cannot be stated, nothing charged",
				"orgID", orgID, "subscriptionID", ob.BillingSubscriptionID, "mollieStatus", billing.MollieErrorStatus(err))
			return payNowEnds(payNowRefused(billing.PayNowNoOpenAmount, nil))
		}
		slog.Warn("pay now: the team's subscription could not be read at Mollie; nothing charged", "error", err, "orgID", orgID)
		return payNowEnds(payNowMollieError(payNowMollieUnavailable, nil))
	}
	cents, currency, ok := billing.OpenAmount(sched)
	if !ok || currency != "EUR" {
		slog.Error("pay now: the subscription states no EUR amount; nothing charged", "orgID", orgID,
			"subscriptionID", ob.BillingSubscriptionID, "amountCents", sched.AmountCents, "currency", sched.Currency)
		return payNowEnds(payNowRefused(billing.PayNowNoOpenAmount, nil))
	}
	open := payNowAmount{AmountCents: cents, Currency: currency}
	// The Billing page shows the stored amount: it is kept the one a Pay now asks for.
	if _, err := p.store.RefreshOpenAmount(ctx, orgID, *ob.PaymentFailedAt, cents, currency); err != nil {
		slog.Error("pay now: the open amount read at Mollie could not be stored", "error", err, "orgID", orgID)
	}
	if asked != open {
		slog.Warn("pay now: the open amount is not the one the page showed; nothing charged", "orgID", orgID,
			"askedCents", asked.AmountCents, "askedCurrency", asked.Currency, "openCents", cents, "openCurrency", currency)
		return payNowEnds(payNowRefused(billing.PayNowAmountChanged, &open))
	}

	// 🔴 Never two payments of the open amount at once: what Mollie holds of the team, by the billing pass's rule, Mollie's
	// own retries of the failed renewal included.
	if held := p.heldAtMollie(ctx, mollie, ob, now, "before charging"); held != nil {
		return payNowEnds(*held)
	}

	// 🔴 Only the team's saved payment method, only while Mollie states it valid (ruling R171). Read before Mollie's
	// retries are ended, so a read Mollie does not answer cancels nothing.
	mandate, noMandate, err := savedMandateFor(ctx, mollie, ob)
	if err != nil {
		slog.Warn("pay now: the saved payment method could not be read at Mollie; nothing charged", "error", err, "orgID", orgID)
		return payNowEnds(payNowMollieError(payNowMollieUnavailable, nil))
	}

	// 🔴 Mollie's own retries end before anything is charged or asked for (ruling R239): a live subscription would retry
	// the failed renewal on its own, and both could be paid.
	if !sched.Ended() {
		if ended := p.endMollieRetries(ctx, mollie, ob, sched, now); ended != nil {
			return payNowEnds(*ended)
		}
	}

	if mandate.ID == "" {
		slog.Info("pay now: the saved payment method cannot be charged; Mollie's checkout opens", "orgID", orgID, "reason", noMandate)
		return payNowEnds(p.openPayNowCheckout(ctx, ob, open, payNowStateCheckout))
	}
	// A direct debit takes days to settle: too close to the end of the dunning window, it could be paid after the team
	// moved to the free plan. Mollie's checkout instead, where a card, iDEAL or Bancontact pays at once.
	if billing.IsDirectDebit(mandate) && billing.PayNowDirectDebitTooLate(*ob.PaymentFailedAt, p.cfg.BillingDunningDays, now) {
		slog.Info("pay now: a direct debit could still be settling when the dunning window ends; Mollie's checkout opens",
			"orgID", orgID, "failedAt", ob.PaymentFailedAt)
		return payNowEnds(p.openPayNowCheckout(ctx, ob, open, payNowStateCheckout))
	}

	claimed, err := p.store.ClaimPayNow(ctx, database.PayNowClaim{
		OrgID: orgID, FailedAt: *ob.PaymentFailedAt, Now: now, StaleBefore: now.Add(-billing.PayNowClaimLease),
	})
	if err != nil {
		slog.Error("pay now: claim failed; nothing charged", "error", err, "orgID", orgID)
		return payNowEnds(payNowInternalError())
	}
	if !claimed {
		slog.Warn("pay now: not claimed, the row changed since it was read; nothing charged", "orgID", orgID)
		return payNowEnds(payNowRefused(billing.PayNowInProgress, nil))
	}

	planID, interval := openAmountPlan(ob)
	paymentID, err := mollie.CreateRecurringPayment(ctx, ob.BillingCustomerID, mandate.ID, cents,
		billing.RenewalRetryDescription(planID, interval), p.cfg.MollieWebhookURL(), billing.PayNowMetadata(orgID))
	// What Mollie answered is written even if the request's time runs out: a write lost here leaves only the claim.
	writeCtx := context.WithoutCancel(ctx)
	switch {
	case err == nil:
		if recorded, rerr := p.store.RecordPayNowPayment(writeCtx, orgID, now, paymentID); rerr != nil || !recorded {
			// The payment exists either way: its claim holds for its lease, Mollie's list after it, and its webhook
			// settles it.
			slog.Error("pay now: charged, and the payment could not be recorded on the row", "orgID", orgID,
				"paymentID", paymentID, "recorded", recorded, "error", rerr)
		}
		slog.Info("pay now: the saved payment method was charged", "orgID", orgID, "paymentID", paymentID,
			"amountCents", cents, "mandateID", mandate.ID, "method", mandate.Method)
		return payNowStep{paymentID: paymentID, open: open, createdAt: now}
	case billing.IsMollieFinalAnswer(err):
		// Mollie refused this payment for good (a mandate or an amount it will not charge): nothing was created. The claim
		// is given back and Mollie's checkout opens, as for a method that is not valid.
		slog.Warn("pay now: Mollie refused the charge on the saved payment method; Mollie's checkout opens", "orgID", orgID,
			"mollieStatus", billing.MollieErrorStatus(err), "error", err)
		p.releasePayNowClaim(writeCtx, orgID, now)
		return payNowEnds(p.openPayNowCheckout(ctx, ob, open, payNowStateCheckout))
	case billing.MollieMayHaveActed(err):
		// No clear answer (a timeout, a 5xx): Mollie may have created the payment. The claim is kept, so nothing else asks
		// for the open amount for its lease; after it, Mollie's list of the team's payments finds the payment by its
		// metadata if it exists, and its webhook settles it.
		slog.Error("pay now: Mollie gave no clear answer to the charge; the claim is kept for its lease", "orgID", orgID,
			"leaseUntil", now.Add(billing.PayNowClaimLease), "error", err)
		return payNowEnds(payNowMollieError(payNowMollieUnclear, payNowAudit(open, "unclear")))
	default:
		// Mollie refused the request for a reason that says nothing of the team (a 401 or 403: a key it does not take; a
		// 429): it created nothing, so the claim is given back.
		slog.Error("pay now: Mollie refused the request for a reason that says nothing of the team; nothing charged",
			"orgID", orgID, "mollieStatus", billing.MollieErrorStatus(err), "error", err)
		p.releasePayNowClaim(writeCtx, orgID, now)
		return payNowEnds(payNowMollieError(payNowMollieUnavailable, nil))
	}
}

// releasePayNowClaim gives back a Pay now's claim whose payment Mollie certainly did not create.
func (p payNow) releasePayNowClaim(ctx context.Context, orgID string, startedAt time.Time) {
	if released, err := p.store.ReleasePayNow(ctx, orgID, startedAt); err != nil || !released {
		// The claim then holds for its lease (billing.PayNowClaimLease), and Mollie's list decides after it.
		slog.Error("pay now: a claim Mollie created nothing for could not be given back; it holds for its lease",
			"orgID", orgID, "released", released, "error", err)
	}
}

// heldAtMollie reads the team's payments at Mollie and, when one of them holds the open amount back
// (billing.OpenAmountPaymentsHeld: one of Pulse's payments of it, or Mollie's own retry of the failed renewal, open or
// paid and not booked), answers payment_in_progress, nothing charged. Mollie's own retry is recorded on the row first
// (database.RecordMollieRetryPayment), so the Billing page the person returns to says a payment is being processed.
// when names the read in the log. nil: nothing holds it back.
func (p payNow) heldAtMollie(ctx context.Context, mollie billing.MollieAPI, ob *database.OrganizationBilling, now time.Time, when string) *payNowResult {
	orgID := ob.OrganizationID
	payments, err := mollie.ListCustomerPayments(ctx, ob.BillingCustomerID, now.Add(-billing.OpenAmountPaymentsLookback))
	if err != nil {
		slog.Warn("pay now: the team's payments could not be read at Mollie; nothing charged", "when", when, "error", err, "orgID", orgID)
		r := payNowMollieError(payNowMollieUnavailable, nil)
		return &r
	}
	hold, err := billing.OpenAmountPaymentsHeld(ctx, p.store, payments, ob)
	if err != nil {
		slog.Error("pay now: could not tell whether the team's payments are booked; nothing charged", "when", when, "error", err, "orgID", orgID)
		r := payNowInternalError()
		return &r
	}
	if !hold.Held() {
		return nil
	}
	if hold.MollieRetry != "" {
		// What Mollie answered is written even if the request's time runs out: the page reads it on its return.
		if _, err := p.store.RecordMollieRetryPayment(context.WithoutCancel(ctx), orgID, *ob.PaymentFailedAt, hold.MollieRetry); err != nil {
			slog.Error("pay now: Mollie holds a retry of the failed renewal and it could not be recorded on the row; the reconciler records it within the hour",
				"orgID", orgID, "paymentID", hold.MollieRetry, "error", err)
		}
	}
	slog.Warn("pay now: Mollie holds a payment of the team that is open, or paid and not booked; nothing charged",
		"when", when, "orgID", orgID, "payments", hold.IDs, "mollieRetry", hold.MollieRetry)
	r := payNowRefused(billing.PayNowInProgress, nil)
	return &r
}

// endMollieRetries ends Mollie's own retries of the team's failed renewal before a Pay now charges (ruling R239): the
// live subscription (sched) is cancelled (billing.EndMollieRetries, the cancellation the reconciler's takeover makes
// too: a merchant cancellation, which leaves the customer's mandates as they are), and the team's payments are read
// again, so a retry Mollie made between the first read and the cancellation is found and waited on (heldAtMollie),
// never paid twice. A subscription Mollie ended in between counts as cancelled. A cancellation Mollie refused or did
// not answer charges nothing: the subscription may still be live, and the next Pay now reads it again. nil: Mollie's
// retries are over and nothing holds the open amount back, so the Pay now charges as for a subscription Mollie has
// ended (the payment webhook then starts a new subscription when it is paid).
func (p payNow) endMollieRetries(ctx context.Context, mollie billing.MollieAPI, ob *database.OrganizationBilling, sched billing.MollieSchedule,
	now time.Time) *payNowResult {
	orgID := ob.OrganizationID
	if err := billing.EndMollieRetries(ctx, mollie, ob.BillingCustomerID, ob.BillingSubscriptionID); err != nil {
		slog.Warn("pay now: Mollie's subscription could not be cancelled, so its own retries may still come; nothing charged",
			"orgID", orgID, "subscriptionID", ob.BillingSubscriptionID, "mollieStatus", billing.MollieErrorStatus(err), "error", err)
		r := payNowMollieError(payNowMollieUnavailable, nil)
		return &r
	}
	slog.Warn("pay now: cancelled the team's live subscription, which ends Mollie's own retries of the failed renewal; the open amount is charged as for an ended one",
		"orgID", orgID, "subscriptionID", ob.BillingSubscriptionID, "mollieStatus", sched.Status, "fixedMandateID", sched.MandateID)
	return p.heldAtMollie(ctx, mollie, ob, now, "after cancelling the subscription")
}

// awaitPayNowPayment waits, outside the team's billing lock, for Mollie to settle the payment a Pay now created: paid is applied
// through the payment webhook's own code and answered paid; failed, expired or canceled forgets the Pay now and opens
// Mollie's checkout (checkoutAfterDecline); anything else by the end of the wait is answered processing, for the payment
// webhook to settle. Bounded by payNowWait, and by the request's own budget less payNowCheckoutReserve.
func (p payNow) awaitPayNowPayment(ctx context.Context, orgID string, step payNowStep) payNowResult {
	mollie := billing.GlobalMollieClient()
	waitUntil := step.createdAt.Add(payNowWait)
	if deadline, ok := ctx.Deadline(); ok && deadline.Add(-payNowCheckoutReserve).Before(waitUntil) {
		waitUntil = deadline.Add(-payNowCheckoutReserve)
	}
	for {
		payment, err := mollie.GetPayment(ctx, step.paymentID)
		switch {
		case err != nil:
			slog.Warn("pay now: the payment could not be read back; read again", "orgID", orgID, "paymentID", step.paymentID, "error", err)
		case payment == nil || payment.ID != step.paymentID:
			slog.Error("pay now: Mollie answered the read of the payment with another payment, or none", "orgID", orgID,
				"paymentID", step.paymentID)
		case payment.Status == "paid":
			p.applyPaidPayNow(ctx, orgID, payment)
			slog.Info("pay now: paid", "orgID", orgID, "paymentID", step.paymentID)
			return payNowResult{status: http.StatusOK, body: gin.H{"state": payNowStatePaid}, outcome: metrics.PayNowPaid,
				audit: payNowAudit(step.open, payNowStatePaid)}
		case payment.Status == "failed" || payment.Status == "expired" || payment.Status == "canceled":
			slog.Info("pay now: the saved payment method was declined; Mollie's checkout opens", "orgID", orgID,
				"paymentID", step.paymentID, "mollieStatus", payment.Status)
			if _, err := p.store.EndPayNow(context.WithoutCancel(ctx), orgID, step.paymentID); err != nil {
				slog.Error("pay now: a declined Pay now could not be forgotten; its webhook does it", "orgID", orgID,
					"paymentID", step.paymentID, "error", err)
			}
			return p.checkoutAfterDecline(ctx, orgID, step)
		}
		if !p.clock().Before(waitUntil) || p.pause(ctx, payNowPoll) != nil {
			break
		}
	}
	slog.Info("pay now: not settled within the wait; the payment webhook settles it", "orgID", orgID, "paymentID", step.paymentID)
	return payNowResult{status: http.StatusOK, body: gin.H{"state": payNowStateProcessing}, outcome: metrics.PayNowProcessing,
		audit: payNowAudit(step.open, payNowStateProcessing)}
}

// applyPaidPayNow applies a paid Pay now through the payment webhook's own code (the dunning cure: the plan restored, the
// failure ended, the renewal booked), outside the team's billing lock, which that code takes itself, within what is
// left of the request's budget (the wait leaves at least payNowCheckoutReserve). The webhook arriving after finds its
// claim done. A failure here, the budget running out included, leaves it to the webhook, which Mollie sends until it is
// applied: the webhook's code fails its claim and cancels a subscription it started, so a run cut short is run again
// whole.
func (p payNow) applyPaidPayNow(ctx context.Context, orgID string, payment *billing.MolliePaymentAccessor) {
	if p.payments == nil {
		return
	}
	if ignoreReason, err := p.payments.ProcessMolliePayment(ctx, payment); err != nil || ignoreReason != "" {
		slog.Error("pay now: paid, and the payment webhook's code did not apply it now; its webhook does", "orgID", orgID,
			"paymentID", payment.ID, "ignoreReason", ignoreReason, "error", err)
	}
}

// checkoutAfterDecline opens Mollie's checkout for the open amount after the saved payment method was declined, under the
// team's billing lock again, if the team can still pay it (billing.PayNowRefusalFor: still past due, not cancelling,
// nothing of the open amount at Mollie). The answer says failed either way, with the checkout's address when it opened.
func (p payNow) checkoutAfterDecline(ctx context.Context, orgID string, step payNowStep) payNowResult {
	declined := payNowResult{status: http.StatusOK, body: gin.H{"state": payNowStateFailed}, outcome: metrics.PayNowFailed,
		audit: payNowAudit(step.open, payNowStateFailed)}
	res := payNowResult{status: http.StatusOK, body: gin.H{"state": payNowStateFailed}, outcome: metrics.PayNowFailed,
		audit: payNowAudit(step.open, payNowStateFailed)}
	if err := p.store.WithBillingLock(ctx, orgID, func(ctx context.Context) error {
		ob, err := p.store.GetOrganizationBilling(ctx, orgID)
		if err != nil {
			return err
		}
		if code, ok := billing.PayNowRefusalFor(ob, p.clock()); !ok {
			slog.Warn("pay now: declined, and the open amount can no longer be asked for in the checkout", "orgID", orgID, "code", code)
			res = declined
			return nil
		}
		url, checkout, err := startCardChangeCheckout(ctx, p.store, p.cfg, ob, payNowCheckoutMethod)
		if err != nil {
			return err
		}
		res.body = gin.H{"state": payNowStateFailed, "checkout_url": url}
		res.audit["checkout_amount_cents"] = checkout.amountCents
		return nil
	}); err != nil {
		slog.Error("pay now: declined, and Mollie's checkout could not be opened", "orgID", orgID, "error", err)
		return declined
	}
	return res
}

// openPayNowCheckout opens Mollie's checkout for the open amount (startCardChangeCheckout) under the lock the caller holds,
// and answers state with its address. ob is the team's row as read under that lock.
func (p payNow) openPayNowCheckout(ctx context.Context, ob *database.OrganizationBilling, open payNowAmount, state string) payNowResult {
	url, checkout, err := startCardChangeCheckout(ctx, p.store, p.cfg, ob, payNowCheckoutMethod)
	switch {
	case errors.Is(err, errCardChangeAmount) || errors.Is(err, errCardChangeMollie):
		return payNowMollieError(payNowMollieUnavailable, nil)
	case err != nil:
		return payNowInternalError()
	}
	audit := payNowAudit(open, state)
	audit["checkout_amount_cents"] = checkout.amountCents
	return payNowResult{status: http.StatusOK, body: gin.H{"state": state, "checkout_url": url}, outcome: metrics.PayNowCheckout, audit: audit}
}

// savedMandateFor reads the team's saved payment method (billing_mandate_id) at Mollie: the mandate a Pay now charges
// when Mollie states it valid (billing.PayNowMandateUsable), else none and why: none saved, pending or invalid, or gone
// (410 for a mandate Mollie revoked with the subscription, 404). An error means Mollie did not say.
func savedMandateFor(ctx context.Context, mollie billing.MollieAPI, ob *database.OrganizationBilling) (billing.MollieMandate, string, error) {
	saved := ob.BillingMandateID
	if saved == "" {
		return billing.MollieMandate{}, "no saved payment method", nil
	}
	mandate, err := mollie.GetMandate(ctx, ob.BillingCustomerID, saved)
	switch {
	case err == nil && billing.PayNowMandateUsable(saved, mandate):
		return mandate, "", nil
	case err == nil:
		return billing.MollieMandate{}, "the saved payment method is " + mandate.Status, nil
	case billing.IsMollieFinalAnswer(err):
		return billing.MollieMandate{}, fmt.Sprintf("Mollie answered %d for the saved payment method", billing.MollieErrorStatus(err)), nil
	}
	return billing.MollieMandate{}, "", err
}

// sleepContext waits d, or less when ctx ends first (its error then).
func sleepContext(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}
