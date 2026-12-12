//go:build !community

package jobs

import (
	"context"
	"fmt"
	"log/slog"
	"time"

	"github.com/ciphera/pulse-backend/internal/billing"
	"github.com/ciphera/pulse-backend/internal/billingstate"
	"github.com/ciphera/pulse-backend/internal/config"
	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/metrics"
)

// Pulse's tries of a failed renewal (migration 308, ruling R163). Mollie ends a card subscription at its first declined
// renewal, in the same second, and revokes the subscription's fixed mandate with it (billing audit 06-12-2026, section
// 7): the failed-payment window then ran to day 14 with no try at all. Pulse now tries the open amount itself, up to
// billing.RenewalRetryLimit times, once a day, the schedule of the upgrade retries:
//
//   - Who joins: a past-due team whose subscription Mollie has ended (billing.StartRenewalRetries). The payment webhook
//     lets it join at the failure, and the reconciler at each hourly read of a past-due team's subscription, which is
//     also how a team already past due when the tries shipped joins, for the tries left in its five days
//     (JoinRenewalRetries). A team whose subscription Mollie leaves active with no charge of it for two days (since
//     the failure, or since Mollie's own newest retry) is taken over (migration 330): the reconciler ends the
//     subscription itself, with the cancellation a Pay now makes, and the team joins for five tries counted from then,
//     the first at once (takeOverRenewal). A team whose ended subscription was fixed to a mandate Mollie revoked with it (Pulse pins
//     one after a card change and after the dunning cure) is recorded with no try at all (database.SkipRenewalRetries):
//     no next try is shown for it, and Pay now and the card-change checkout are what is left.
//   - Who is tried: a team whose try is due, still past due with its failure recorded, not cancelling, with a Mollie
//     customer and subscription, inside the six days after the failure and with tries left (screenRenewalRetry).
//   - 🔴 Never two parties charging one period: before each try the pass reads Mollie's subscription again and charges
//     nothing unless Mollie has ended it. A live subscription is Mollie's to charge (it retries a SEPA renewal itself):
//     the tries end.
//   - Never twice: the pass then asks Mollie whether it holds a try, a card-change payment, a Pay now, an upgrade charge
//     or a retry of Mollie's own (a payment of the subscription) of the team that is still open, or paid and not booked
//     yet, and charges nothing if it does (an upgrade's charge pays a period of the new plan of its own). A pending upgrade whose charge failed holds nothing: its retries wait while
//     the team is past due, so waiting on it too would hold both until day 14. It claims the try in the
//     database BEFORE it creates the payment (database.ClaimRenewalRetry, a compare-and-set under the team's billing
//     lock), so a crash, a second replica or a second tick finds the try taken.
//   - What: the open amount (billing.OpenAmount, what the ended subscription charged), a one-off recurring payment on
//     the mandate the failed renewal was charged on, and only while Mollie states it valid (ruling R171,
//     billing.RenewalRetryMandateUsable): never another of the customer's mandates. A mandate gone for good (revoked,
//     unknown or invalid: billing.MandateGoneForGood) ends the tries at once (counted no_mandate); a pending one means no
//     try today (counted no_mandate, the try used) and the next a day later. Its metadata names the team, the kind, the
//     try's number, the failed renewal and the day it was due.
//   - Mollie's answer to the create: a final refusal (404, 410, 422) counts as a failed try; an answer that leaves the
//     payment possible (a timeout, a 5xx) keeps the claim and its lease, so the try is counted once and the next pass
//     looks for it at Mollie first; any other refusal (401 and 403 included) created nothing, and the claim is given
//     back. A 401 or 403 never ends a team's tries or uses one: a key Mollie no longer takes says nothing of the team.
//   - Then: the payment webhook applies the outcome. A paid try restores the plan as the dunning cure does, on a new
//     subscription first charged one interval after the failed renewal's day (pinned to the mandate it was paid on, or
//     to a newer one the team set meanwhile); a failed one schedules the next a day later, and after the last nothing
//     more is charged.
//   - A webhook that never comes: the recorded try keeps the claim's lease (renewal_retry_at). If its webhook has not
//     settled it by then, the pass reads the payment back at Mollie (renewal_retry_payment_id): paid, failed, expired or
//     canceled, it hands the payment to the payment webhook's own code (PaymentWebhook) outside the team's billing lock,
//     which that code takes itself, so the webhook arriving later, or twice, finds its claim done
//     (billing_webhook_events) and changes nothing; still open, pending or authorized (a direct debit takes days), it
//     looks again an hour later. A lost webhook therefore never holds the tries, and the checkout's plain card change,
//     until day 14.
//
// The team hears nothing from this pass: the payment-failed email went at the renewal's first failure.

const (
	// renewalRetriesPerPass bounds one pass's tries (four Mollie calls each). The pass is hourly; a backlog drains over
	// several.
	renewalRetriesPerPass = 50
	// renewalRetryPassBudget bounds one pass's time on the tries, inside the billing pass's 10-minute lock. A pass
	// starts no try once it is spent; what is left waits for the next pass.
	renewalRetryPassBudget = 2 * time.Minute
	// renewalRetryClaimLease is how long a claimed try is left alone: when the pass never named its payment (a crash
	// between the claim and the record, or a create Mollie answered unclearly), after it the pass acts on the team again,
	// asking Mollie first; when Mollie named it, after it the pass reads the payment back at Mollie if its webhook has not
	// settled it.
	renewalRetryClaimLease = time.Hour
	// renewalRetryLookAgain is how long the pass waits before it reads back again a try Mollie still holds open after its
	// lease (a direct debit takes days to settle, and its webhook comes when it does).
	renewalRetryLookAgain = time.Hour
)

// RenewalRetryStarter is what letting a team join the tries writes (*database.Client): its first try scheduled, or, when
// the mandate its ended subscription was fixed to is gone, no try at all.
type RenewalRetryStarter interface {
	StartRenewalRetries(ctx context.Context, s database.RenewalRetryStart) (bool, error)
	SkipRenewalRetries(ctx context.Context, s database.RenewalRetrySkip) (bool, error)
	MarkRenewalRetriesOver(ctx context.Context, orgID string, failedAt time.Time) (bool, error)
}

// MandateReader reads one of a customer's mandates at Mollie (billing.MollieAPI has it): joining reads the mandate an
// ended subscription was fixed to.
type MandateReader interface {
	GetMandate(ctx context.Context, customerID, mandateID string) (billing.MollieMandate, error)
}

// renewalJoinStore is what the reconciler uses to let a team join, or to take its renewal over from Mollie
// (*database.Client).
type renewalJoinStore interface {
	RenewalRetryStarter
	billing.PaymentBookings
	WithBillingLock(ctx context.Context, orgID string, fn func(ctx context.Context) error) error
	GetOrganizationBilling(ctx context.Context, orgID string) (*database.OrganizationBilling, error)
	ClaimRenewalTakeover(ctx context.Context, c database.RenewalTakeoverClaim) (bool, error)
	ReleaseRenewalTakeover(ctx context.Context, orgID string, at time.Time) (bool, error)
}

// renewalReconcileMollie is the Mollie calls of the reconciler's part in the tries (billing.MollieAPI has them): the
// mandate an ended subscription was fixed to, read when a team joins, and for a takeover the team's payments and the
// cancellation of its live subscription.
type renewalReconcileMollie interface {
	MandateReader
	billing.SubscriptionCanceller
	ListCustomerPayments(ctx context.Context, customerID string, since time.Time) ([]billing.MolliePaymentSummary, error)
}

// renewalRetryStore is what the billing pass's tries use of *database.Client.
type renewalRetryStore interface {
	ListRenewalRetriesDue(ctx context.Context, now time.Time, limit int) ([]string, error)
	WithBillingLock(ctx context.Context, orgID string, fn func(ctx context.Context) error) error
	GetOrganizationBilling(ctx context.Context, orgID string) (*database.OrganizationBilling, error)
	GetBillingOffer(ctx context.Context, offerID string) (*database.BillingOffer, error)
	PaymentsWithoutInvoice(ctx context.Context, paymentIDs []string) ([]string, error)
	ClaimRenewalRetry(ctx context.Context, claim database.RenewalRetryClaim) (bool, error)
	RecordRenewalRetryPayment(ctx context.Context, orgID string, retries int, paymentID string) (bool, error)
	ReleaseRenewalRetry(ctx context.Context, orgID string, retries int, dueAt time.Time) (bool, error)
	ScheduleNextRenewalRetry(ctx context.Context, s database.RenewalRetryNext) (bool, error)
	EndRenewalRetries(ctx context.Context, e database.RenewalRetryEnd) (bool, error)
	ClearRenewalRetries(ctx context.Context, orgID string) error
	WaitOnRenewalRetryPayment(ctx context.Context, orgID string, retries int, paymentID string, until time.Time) (bool, error)
}

var (
	_ renewalRetryStore = (*database.Client)(nil)
	_ renewalJoinStore  = (*database.Client)(nil)
)

// renewalRetryMollie is the Mollie calls a try makes, and the read of a try back (billing.MollieAPI has them all).
type renewalRetryMollie interface {
	GetSubscription(ctx context.Context, customerID, subscriptionID string) (billing.MollieSchedule, error)
	ListCustomerPayments(ctx context.Context, customerID string, since time.Time) ([]billing.MolliePaymentSummary, error)
	GetMandate(ctx context.Context, customerID, mandateID string) (billing.MollieMandate, error)
	CreateRecurringPayment(ctx context.Context, customerID, mandateID string, amountCents int64, description, webhookURL string, metadata map[string]string) (string, error)
	GetPayment(ctx context.Context, paymentID string) (*billing.MolliePaymentAccessor, error)
}

// PaymentWebhook is the payment webhook's own processing of one payment read at Mollie (api.MolliePaymentProcessor, the
// code MollieWebhookHandler runs for every delivery): the payment routed by its economic event under the team's billing
// lock, each handler claiming its event in billing_webhook_events as a delivered webhook does, so the webhook arriving
// later, or twice, finds the event done and changes nothing. The billing pass hands it a try whose webhook has not
// settled it by its lease. ignoreReason names a payment the webhook's code deliberately took no responsibility for; an
// error means it must be processed again (the webhook would have answered 500).
type PaymentWebhook interface {
	ProcessMolliePayment(ctx context.Context, payment *billing.MolliePaymentAccessor) (ignoreReason string, err error)
}

// JoinRenewalRetries lets a team whose renewal failed join Pulse's tries when billing.StartRenewalRetries says it may,
// from its billing row (ob, read by the caller under the team's billing lock) and its subscription as Mollie states it
// (sched). The payment webhook calls it at a failed renewal, the reconciler at its hourly read of a past-due team's
// ended subscription (joinRenewalRetriesLocked). Counts what it decided (scheduled, mollie_retries, no_mandate) and
// reports whether the team joined with a try ahead; an error is the write's, which the caller counts.
//
// 🔴 A FIXED MANDATE DIES WITH THE SUBSCRIPTION. When Mollie ends a subscription fixed to a mandate (sched.MandateID:
// Pulse pins one after a card change and after the dunning cure) for a failed payment, it revokes that mandate too, and
// a try charges no other (ruling R171). So before a team joins, that mandate is read at Mollie (mandates): gone for good
// (billing.MandateGoneForGood) and the team gets no try at all (database.SkipRenewalRetries), so no next try is shown or
// emailed that would never be made, and the reconciler stops asking; an answer that says nothing (no answer, a 5xx, a
// 401) leaves the team out for now, and the reconciler reads it again within the hour. A subscription with no fixed
// mandate is joined without a read: Mollie's cancellation leaves the customer's mandates alone, and each try reads the
// declined renewal's own mandate before it charges.
func JoinRenewalRetries(ctx context.Context, store RenewalRetryStarter, mandates MandateReader, ob *database.OrganizationBilling,
	sched billing.MollieSchedule, now time.Time, source string) (bool, error) {
	start := billing.StartRenewalRetries(ob, sched, now)
	if !start.Start {
		if start.DaysOver {
			// Mollie ended the subscription after the five days: no try of Pulse's is left, though none was made. The
			// team is told as after Pulse's own tries (ruled 11-12-2026), once per failure: the retries-ended email,
			// worded for retries Pulse did not make (jobs.ProduceRetriesEndedNotices).
			marked, err := store.MarkRenewalRetriesOver(ctx, ob.OrganizationID, start.FailedAt)
			if err != nil {
				return false, err
			}
			if marked {
				metrics.BillingRenewalRetries.WithLabelValues(metrics.RenewalRetryMollieGaveUp).Inc()
				slog.Info("renewal retries: Mollie ended the subscription after the five days; no try is left, the team is told",
					"component", "billing", "org_id", ob.OrganizationID, "source", source, "subscriptionID", sched.SubscriptionID,
					"failedAt", start.FailedAt)
			}
			return false, nil
		}
		if start.MollieRetries {
			metrics.BillingRenewalRetries.WithLabelValues(metrics.RenewalRetryMollieRetries).Inc()
			slog.Info("renewal retries: the renewal failed while Mollie's subscription is live; Mollie retries it, Pulse charges nothing",
				"component", "billing", "org_id", ob.OrganizationID, "source", source, "subscriptionID", sched.SubscriptionID, "mollieStatus", sched.Status)
		} else if ob != nil {
			slog.Debug("renewal retries: the team does not join", "component", "billing", "org_id", ob.OrganizationID,
				"source", source, "reason", start.Reason)
		}
		return false, nil
	}
	if sched.MandateID != "" {
		mandate, err := mandates.GetMandate(ctx, ob.BillingCustomerID, sched.MandateID)
		switch {
		case billing.MandateGoneForGood(mandate, err):
			skipped, werr := store.SkipRenewalRetries(ctx, database.RenewalRetrySkip{
				OrgID: ob.OrganizationID, FailedAt: start.FailedAt, MaxRetries: billing.RenewalRetryLimit,
			})
			if werr != nil {
				return false, werr
			}
			if skipped {
				metrics.BillingRenewalRetries.WithLabelValues(metrics.RenewalRetryNoMandate).Inc()
				slog.Warn("renewal retries: Mollie ended the subscription and the mandate it was fixed to is gone; no try, Pay now and the card-change checkout remain",
					"component", "billing", "org_id", ob.OrganizationID, "source", source, "subscriptionID", sched.SubscriptionID,
					"mandateID", sched.MandateID, "mandateStatus", mandate.Status, "mollieStatus", billing.MollieErrorStatus(err))
			}
			return false, nil
		case err != nil:
			outcome := metrics.RenewalRetryError
			if billing.IsMollieErrorPassing(err) {
				outcome = metrics.RenewalRetryDeferred
			}
			metrics.BillingRenewalRetries.WithLabelValues(outcome).Inc()
			slog.Warn("renewal retries: Mollie did not say whether the mandate the ended subscription was fixed to can be charged; the reconciler reads it again within the hour",
				"component", "billing", "org_id", ob.OrganizationID, "source", source, "subscriptionID", sched.SubscriptionID,
				"mandateID", sched.MandateID, "mollieStatus", billing.MollieErrorStatus(err), "error", err)
			return false, nil
		}
	}
	joined, err := store.StartRenewalRetries(ctx, database.RenewalRetryStart{
		OrgID: ob.OrganizationID, FailedAt: start.FailedAt, Retries: start.Retries, DueAt: start.DueAt,
	})
	if err != nil {
		return false, err
	}
	if joined {
		metrics.BillingRenewalRetries.WithLabelValues(metrics.RenewalRetryScheduled).Inc()
		slog.Info("renewal retries: the subscription of a past-due team has ended; Pulse tries the renewal itself",
			"component", "billing", "org_id", ob.OrganizationID, "source", source, "subscriptionID", sched.SubscriptionID,
			"mollieStatus", sched.Status, "failedAt", start.FailedAt, "triesUsed", start.Retries, "firstTryAt", start.DueAt)
	}
	return joined, nil
}

// reconcileRenewalRetries is the reconciler's part in the tries (ruling R163): a past-due team whose subscription
// Mollie has ended (sched, just read for the reconciler's schedule refresh) joins Pulse's tries of its renewal, the
// mandate that subscription was fixed to read at Mollie when it names one; a past-due team whose subscription Mollie
// leaves active is taken over once Mollie has made no charge of it for two days (takeOverRenewalLocked). Any other
// subject is left alone, and both are once per failure (database.StartRenewalRetries, database.SkipRenewalRetries, and
// a team on the tries is never taken over), so reading it every hour is safe.
func reconcileRenewalRetries(ctx context.Context, store renewalJoinStore, mollie renewalReconcileMollie, s database.ReconcileSubject,
	sched billing.MollieSchedule, now time.Time) {
	if s.SubscriptionStatus != billingstate.StatusPastDue {
		return
	}
	if sched.Ended() {
		joinRenewalRetriesLocked(ctx, store, mollie, s.OrganizationID, sched, now)
		return
	}
	takeOverRenewalLocked(ctx, store, mollie, s.OrganizationID, sched, now)
}

// joinRenewalRetriesLocked is the reconciler's JoinRenewalRetries: under the team's billing lock (the lock the payment
// webhook takes), the row read again. Never fails the reconciler: a team that could not join is read again at the next
// pass.
func joinRenewalRetriesLocked(ctx context.Context, store renewalJoinStore, mandates MandateReader, orgID string,
	sched billing.MollieSchedule, now time.Time) {
	err := store.WithBillingLock(ctx, orgID, func(ctx context.Context) error {
		ob, err := store.GetOrganizationBilling(ctx, orgID)
		if err != nil {
			return err
		}
		_, err = JoinRenewalRetries(ctx, store, mandates, ob, sched, now, "reconciler")
		return err
	})
	if err != nil {
		metrics.BillingRenewalRetries.WithLabelValues(metrics.RenewalRetryError).Inc()
		slog.Error("billing reconciler: a past-due team whose subscription Mollie ended could not join the renewal tries; read again at the next pass",
			"component", "billing", "orgID", orgID, "error", err)
	}
}

// takeOverRenewalLocked takes a past-due team's failed renewal over from Mollie when its time has come, under the
// team's billing lock (the lock the payment webhook and a Pay now take), the row read again (takeOverRenewal). A read
// of the row outside the lock first spares the lock to every team the takeover does not concern yet (inside its two
// days, on the tries already): the read under the lock decides. Never fails the reconciler: a team that could not be
// taken over is read again at the next pass.
func takeOverRenewalLocked(ctx context.Context, store renewalJoinStore, mollie renewalReconcileMollie, orgID string,
	sched billing.MollieSchedule, now time.Time) {
	ob, err := store.GetOrganizationBilling(ctx, orgID)
	if err == nil && !billing.RenewalTakeoverDue(ob, sched, now).Due {
		return
	}
	if err == nil {
		err = store.WithBillingLock(ctx, orgID, func(ctx context.Context) error {
			ob, err := store.GetOrganizationBilling(ctx, orgID)
			if err != nil {
				return err
			}
			return takeOverRenewal(ctx, store, mollie, ob, sched, now)
		})
	}
	if err != nil {
		metrics.BillingRenewalRetries.WithLabelValues(metrics.RenewalRetryError).Inc()
		slog.Error("billing reconciler: a past-due team's failed renewal could not be taken over from Mollie; read again at the next pass",
			"component", "billing", "org_id", orgID, "error", err)
	}
}

// takeOverRenewal takes ob's failed renewal over from Mollie (ob read under the team's billing lock): when Mollie has
// made no charge of the subscription for two days (since the failure, or since its own newest retry) and the
// subscription is still active, Pulse ends the subscription itself and the team joins its tries, five, counted from the
// takeover:
//   - decided again on the row (billing.RenewalTakeoverDue), then on the team's payments at Mollie: a charge Mollie made
//     of the subscription within the last two days (its own retry: billing.MollieQuietSince) leaves the renewal to
//     Mollie for two days from that retry, so each retry starts the two days again, and a payment of the team Mollie
//     holds in progress (billing.OpenAmountPaymentsHeld, the rule a Pay now applies before it cancels) holds the
//     takeover back to the next pass;
//   - claimed on the row BEFORE Mollie is asked (database.ClaimRenewalTakeover), so the takeover's moment survives a
//     pass that stops after the cancellation: the next pass reads the ended subscription, and the team joins counted
//     from the takeover;
//   - the subscription ended with Pay now's own cancellation (billing.EndMollieRetries). A cancellation Mollie refused
//     or did not answer joins nothing: the claim is given back (database.ReleaseRenewalTakeover), and the next pass
//     decides again;
//   - the team joins as for a subscription that has ended (JoinRenewalRetries): no try used, the first due at once. The
//     billing pass reads Mollie's payments again before that try, so a retry Mollie made in between is waited on.
//
// The failure and its day-14 move to the free plan stay as they are. Nobody is told here: the payment-failed email went
// at the failure, and the Billing page shows the next try from the row.
func takeOverRenewal(ctx context.Context, store renewalJoinStore, mollie renewalReconcileMollie, ob *database.OrganizationBilling,
	sched billing.MollieSchedule, now time.Time) error {
	take := billing.RenewalTakeoverDue(ob, sched, now)
	if !take.Due {
		if ob != nil {
			slog.Debug("renewal retries: no takeover", "component", "billing", "org_id", ob.OrganizationID, "reason", take.Reason)
		}
		return nil
	}
	orgID, subscriptionID := ob.OrganizationID, ob.BillingSubscriptionID
	payments, err := mollie.ListCustomerPayments(ctx, ob.BillingCustomerID, now.Add(-billing.OpenAmountPaymentsLookback))
	if err != nil {
		metrics.BillingRenewalRetries.WithLabelValues(renewalMollieOutcome(err)).Inc()
		slog.Warn("renewal retries: the team's payments could not be read at Mollie; the takeover waits for the next pass",
			"component", "billing", "org_id", orgID, "subscriptionID", subscriptionID, "mollieStatus", billing.MollieErrorStatus(err))
		return nil
	}
	if quietSince, retryID := billing.MollieQuietSince(payments, ob); now.Before(quietSince.Add(billing.RenewalTakeoverAfter)) {
		slog.Debug("renewal retries: Mollie retried the failed renewal within two days; it stays Mollie's for two days from its retry",
			"component", "billing", "org_id", orgID, "subscriptionID", subscriptionID, "paymentID", retryID)
		return nil
	}
	hold, err := billing.OpenAmountPaymentsHeld(ctx, store, payments, ob)
	if err != nil {
		return err
	}
	if hold.Held() {
		slog.Info("renewal retries: Mollie holds a payment of the team in progress; the takeover waits for the next pass",
			"component", "billing", "org_id", orgID, "subscriptionID", subscriptionID, "payments", hold.IDs)
		return nil
	}

	claimed, err := store.ClaimRenewalTakeover(ctx, database.RenewalTakeoverClaim{
		OrgID: orgID, FailedAt: take.FailedAt, SubscriptionID: subscriptionID, At: now,
	})
	if err != nil {
		return err
	}
	if !claimed {
		slog.Warn("renewal retries: the takeover was not claimed; the row changed since it was read, and Mollie was not asked",
			"component", "billing", "org_id", orgID, "subscriptionID", subscriptionID)
		return nil
	}
	if err := billing.EndMollieRetries(ctx, mollie, ob.BillingCustomerID, subscriptionID); err != nil {
		// What Mollie answered is written even if the pass is being stopped: a claim left behind is moved by the next.
		released, rerr := store.ReleaseRenewalTakeover(context.WithoutCancel(ctx), orgID, now)
		metrics.BillingRenewalRetries.WithLabelValues(renewalMollieOutcome(err)).Inc()
		slog.Warn("renewal retries: Mollie did not end the live subscription; nothing joined, the takeover is tried again at the next pass",
			"component", "billing", "org_id", orgID, "subscriptionID", subscriptionID, "mollieStatus", billing.MollieErrorStatus(err),
			"released", released)
		if rerr != nil {
			slog.Error("renewal retries: a takeover Mollie did not carry out could not be given back; the next pass claims it again",
				"component", "billing", "org_id", orgID, "error", rerr)
		}
		return nil
	}
	metrics.BillingRenewalRetries.WithLabelValues(metrics.RenewalRetryTakenOver).Inc()
	slog.Info("renewal retries: Mollie left the failed renewal unretried while its subscription stayed active; Pulse ended the subscription and tries the renewal itself",
		"component", "billing", "org_id", orgID, "subscriptionID", subscriptionID)

	// Pulse ended the subscription: the team joins as for one Mollie ended, its tries counted from the takeover.
	taken, ended := *ob, sched
	takenAt := now
	taken.RenewalTakeoverAt = &takenAt
	ended.Status = "canceled"
	_, err = JoinRenewalRetries(ctx, store, mollie, &taken, ended, now, "takeover")
	return err
}

// renewalMollieOutcome is how a Mollie call that settled nothing is counted: deferred when the answer can pass without
// anyone acting (Mollie unreachable, a 5xx, a 408 or a 429), error when it repeats until a person acts.
func renewalMollieOutcome(err error) string {
	if billing.IsMollieErrorPassing(err) {
		return metrics.RenewalRetryDeferred
	}
	return metrics.RenewalRetryError
}

// RetryRenewalCharges is the billing pass's step for the renewal tries: every renewal try due by now, each under its
// team's billing lock (the lock the payment webhook, the plan change and the cancel take), within
// renewalRetryPassBudget by clock. A try whose webhook has not settled it by its lease and which Mollie holds settled is
// handed to the payment webhook's own code (webhook) after the lock is released (settleLostRenewalTry). Never fails the
// pass: a team that could not be handled is handled at the next pass, its try still due. The billing lifecycle worker
// runs it hourly; it is exported so the payment webhook's tests (internal/api) run it against the webhook's own code.
func RetryRenewalCharges(ctx context.Context, store renewalRetryStore, mollie renewalRetryMollie, webhook PaymentWebhook,
	cfg *config.Config, now time.Time, clock func() time.Time) {
	started := clock()
	due, err := store.ListRenewalRetriesDue(ctx, now, renewalRetriesPerPass)
	if err != nil {
		metrics.BillingRenewalRetries.WithLabelValues(metrics.RenewalRetryError).Inc()
		slog.Error("billing lifecycle: list due renewal tries failed", "component", "billing", "error", err)
		return
	}
	for i, orgID := range due {
		if ctx.Err() != nil {
			return
		}
		if spent := clock().Sub(started); spent >= renewalRetryPassBudget {
			slog.Info("billing lifecycle: renewal tries stopped at their time budget; the rest wait for the next pass",
				"component", "billing", "done", i, "left", len(due)-i, "spent", spent.Round(time.Second))
			return
		}
		var lost *billing.MolliePaymentAccessor
		if err := store.WithBillingLock(ctx, orgID, func(ctx context.Context) error {
			var err error
			lost, err = retryRenewalCharge(ctx, store, mollie, cfg, orgID, now)
			return err
		}); err != nil {
			metrics.BillingRenewalRetries.WithLabelValues(metrics.RenewalRetryError).Inc()
			slog.Error("billing lifecycle: renewal try failed; tried again at the next pass", "component", "billing",
				"org_id", orgID, "error", err)
			continue
		}
		if lost != nil {
			settleLostRenewalTry(ctx, store, webhook, orgID, lost)
		}
	}
}

// settleLostRenewalTry hands a try whose webhook has not settled it by its lease, and which Mollie holds settled, to the
// payment webhook's own code (webhook). Outside the team's billing lock: that code takes the lock itself (dispatch), and
// the lock is a Postgres session lock, which the same caller cannot take again on another connection while it holds
// it. The webhook's claim ledger makes this the one processing of the payment whichever comes first: the webhook
// arriving later, or twice, finds its claim done and changes nothing. The row is read again after: a team still waiting
// on the payment is counted an error for a person to look at, and the next pass reads the try back again.
func settleLostRenewalTry(ctx context.Context, store renewalRetryStore, webhook PaymentWebhook, orgID string, payment *billing.MolliePaymentAccessor) {
	if webhook == nil {
		metrics.BillingRenewalRetries.WithLabelValues(metrics.RenewalRetryError).Inc()
		slog.Error("billing lifecycle: a renewal try whose webhook never came is settled at Mollie, and no payment webhook is wired to apply it; read back again at the next pass",
			"component", "billing", "org_id", orgID, "paymentID", payment.ID, "mollieStatus", payment.Status)
		return
	}
	ignoreReason, err := webhook.ProcessMolliePayment(ctx, payment)
	if err != nil {
		metrics.BillingRenewalRetries.WithLabelValues(metrics.RenewalRetryError).Inc()
		slog.Error("billing lifecycle: the payment webhook's code could not apply a renewal try whose webhook never came; read back again at the next pass",
			"component", "billing", "org_id", orgID, "paymentID", payment.ID, "mollieStatus", payment.Status, "error", err)
		return
	}
	ob, err := store.GetOrganizationBilling(ctx, orgID)
	if err != nil {
		metrics.BillingRenewalRetries.WithLabelValues(metrics.RenewalRetryError).Inc()
		slog.Error("billing lifecycle: a renewal try was applied from Mollie's record, and the billing row could not be read after",
			"component", "billing", "org_id", orgID, "paymentID", payment.ID, "error", err)
		return
	}
	if ob != nil && ob.RenewalRetryPaymentID == payment.ID {
		metrics.BillingRenewalRetries.WithLabelValues(metrics.RenewalRetryError).Inc()
		slog.Error("billing lifecycle: the payment webhook's code processed a renewal try whose webhook never came, and the team still waits on it; a person should look",
			"component", "billing", "org_id", orgID, "paymentID", payment.ID, "mollieStatus", payment.Status, "ignoreReason", ignoreReason)
		return
	}
	slog.Info("billing lifecycle: a renewal try whose webhook never came was applied from Mollie's record",
		"component", "billing", "org_id", orgID, "paymentID", payment.ID, "mollieStatus", payment.Status)
}

// renewalRetryAction is what the pass does with one team's due try.
type renewalRetryAction int

const (
	// renewalRetryWait: nothing now (no try scheduled, or not due); the state stays as it is.
	renewalRetryWait renewalRetryAction = iota
	// renewalRetryClear: tries on a team whose failure is over; reset them to none.
	renewalRetryClear
	// renewalRetryEnd: a past-due team the pass may not charge; end its tries (stopped).
	renewalRetryEnd
	// renewalRetryTry: try the renewal (chargeRenewalRetry decides the rest with Mollie).
	renewalRetryTry
	// renewalRetryReadBack: a try at Mollie whose webhook has not settled it by its lease; read it back there
	// (readBackRenewalTry).
	renewalRetryReadBack
)

// renewalRetryDecision is what screenRenewalRetry decided, with why.
type renewalRetryDecision struct {
	action renewalRetryAction
	reason string
	// quiet: an end that tells nobody (a team cancelling at the period's end is leaving); every other end is recorded
	// for the retries-ended email.
	quiet bool
}

// screenRenewalRetry decides, from the team's billing row alone, what the pass does at now. A try at Mollie whose lease
// is over (its payment named, its webhook not come) is read back there, whatever else the row says of the tries: its
// payment exists, and its outcome is applied before anything ends or follows it. A Pay now of the team at Mollie, or
// claimed inside its lease (billing.PayNowInFlight), holds the try back: it pays the open amount itself. Otherwise a try
// may be made when it is due, the team still past due with its failure recorded, not cancelling, with a Mollie customer
// and subscription, inside the days for the tries (billing.RenewalRetryWindow), tries left. The conditions on the team
// are the ones database.ClaimRenewalRetry requires again in its statement.
func screenRenewalRetry(ob *database.OrganizationBilling, now time.Time) renewalRetryDecision {
	switch {
	case ob == nil || ob.RenewalRetryAt == nil:
		return renewalRetryDecision{action: renewalRetryWait, reason: "no try scheduled"}
	case ob.RenewalRetryAt.After(now):
		return renewalRetryDecision{action: renewalRetryWait, reason: "not due"}
	case ob.SubscriptionStatus != billingstate.StatusPastDue || ob.PaymentFailedAt == nil:
		return renewalRetryDecision{action: renewalRetryClear, reason: "the failure is over (" + ob.SubscriptionStatus + ")"}
	case ob.RenewalRetryPaymentID != "":
		return renewalRetryDecision{action: renewalRetryReadBack, reason: "a try at Mollie whose webhook has not settled it by its lease"}
	case billing.PayNowInFlight(ob, now):
		// The owner's Pay now (migration 321) is at Mollie or may be: it pays the open amount itself. The try stays due
		// and is looked at again at the next pass, when the Pay now has settled: paid ends the failure, failed leaves the
		// try to be made.
		return renewalRetryDecision{action: renewalRetryWait, reason: "a Pay now of the team is at Mollie or may be"}
	case ob.CancelAtPeriodEnd:
		// The team is leaving: its tries end and nobody is told (quiet).
		return renewalRetryDecision{action: renewalRetryEnd, reason: "cancelling at the period's end", quiet: true}
	case !billing.IsMollieCustomerID(ob.BillingCustomerID) || ob.BillingSubscriptionID == "":
		return renewalRetryDecision{action: renewalRetryEnd, reason: "no Mollie customer or subscription"}
	case renewalRetryDaysOver(ob, now):
		return renewalRetryDecision{action: renewalRetryEnd, reason: "the days for the tries are over"}
	case ob.RenewalRetries >= billing.RenewalRetryLimit:
		return renewalRetryDecision{action: renewalRetryEnd, reason: "no tries left"}
	}
	return renewalRetryDecision{action: renewalRetryTry}
}

// renewalRetryDaysOver reports whether the days for ob's tries are over at now: billing.RenewalRetryWindow from the
// failure, or from the takeover for a team taken over from Mollie (billing.RenewalRetriesFrom).
func renewalRetryDaysOver(ob *database.OrganizationBilling, now time.Time) bool {
	from, ok := billing.RenewalRetriesFrom(ob)
	return !ok || now.After(from.Add(billing.RenewalRetryWindow))
}

// retryRenewalCharge acts on one team's due try, under its billing lock: it re-reads the row, decides, and tries,
// ends, resets, reads a try back or waits. It returns a try's payment when its webhook has not settled it by its lease
// and Mollie holds it settled: the caller hands it to the payment webhook's code once the lock is released. An error
// leaves the row as it was (or as its last compare-and-set left it) for the next pass.
func retryRenewalCharge(ctx context.Context, store renewalRetryStore, mollie renewalRetryMollie, cfg *config.Config, orgID string,
	now time.Time) (*billing.MolliePaymentAccessor, error) {
	ob, err := store.GetOrganizationBilling(ctx, orgID)
	if err != nil {
		return nil, err
	}
	decision := screenRenewalRetry(ob, now)
	switch decision.action {
	case renewalRetryWait:
		slog.Debug("billing lifecycle: renewal try waits", "component", "billing", "org_id", orgID, "reason", decision.reason)
		return nil, nil
	case renewalRetryClear:
		metrics.BillingRenewalRetries.WithLabelValues(metrics.RenewalRetryStopped).Inc()
		slog.Warn("billing lifecycle: renewal tries on a team whose failure is over; reset", "component", "billing",
			"org_id", orgID, "reason", decision.reason)
		return nil, store.ClearRenewalRetries(ctx, orgID)
	case renewalRetryEnd:
		return nil, endRenewalRetries(ctx, store, ob, metrics.RenewalRetryStopped, decision.reason, !decision.quiet)
	case renewalRetryReadBack:
		return readBackRenewalTry(ctx, store, mollie, ob, now)
	}
	return nil, chargeRenewalRetry(ctx, store, mollie, cfg, ob, now)
}

// readBackRenewalTry reads back at Mollie the try ob names, whose webhook has not settled it by its lease (Mollie never
// delivered it, or the webhook failed every time it came). One Mollie holds settled (paid, failed, expired or canceled)
// is returned, to be applied through the payment webhook's own code (settleLostRenewalTry); one still open, pending or
// authorized (a direct debit takes days) is read again renewalRetryLookAgain later, the checkout's plain card change kept
// meanwhile. A read Mollie does not answer leaves the try as it is, due, for the next pass; a payment that is not this
// team's try is left for a person.
func readBackRenewalTry(ctx context.Context, store renewalRetryStore, mollie renewalRetryMollie, ob *database.OrganizationBilling,
	now time.Time) (*billing.MolliePaymentAccessor, error) {
	orgID, paymentID := ob.OrganizationID, ob.RenewalRetryPaymentID
	payment, err := mollie.GetPayment(ctx, paymentID)
	if err != nil {
		return nil, deferRenewalTry(orgID, "read the try back", err)
	}
	if payment == nil || payment.ID != paymentID {
		metrics.BillingRenewalRetries.WithLabelValues(metrics.RenewalRetryError).Inc()
		slog.Error("billing lifecycle: Mollie answered the read of a renewal try with another payment, or none; a person should look",
			"component", "billing", "org_id", orgID, "paymentID", paymentID)
		return nil, nil
	}
	if md := billing.MetadataStrings(payment.Metadata); md["org_id"] != orgID || md["type"] != billing.PaymentTypeRenewalRetry {
		metrics.BillingRenewalRetries.WithLabelValues(metrics.RenewalRetryError).Inc()
		slog.Error("billing lifecycle: the payment a team's renewal try names is not a try of that team; a person should look",
			"component", "billing", "org_id", orgID, "paymentID", paymentID, "metadataOrgID", md["org_id"], "metadataType", md["type"])
		return nil, nil
	}
	switch payment.Status {
	case "paid", "failed", "expired", "canceled":
		metrics.BillingRenewalRetries.WithLabelValues(metrics.RenewalRetryWebhookMissed).Inc()
		slog.Warn("billing lifecycle: a renewal try's webhook has not settled it by its lease; Mollie's own record of it is applied through the payment webhook's code",
			"component", "billing", "org_id", orgID, "paymentID", paymentID, "mollieStatus", payment.Status, "try", ob.RenewalRetries)
		return payment, nil
	}
	moved, err := store.WaitOnRenewalRetryPayment(ctx, orgID, ob.RenewalRetries, paymentID, now.Add(renewalRetryLookAgain))
	if err != nil {
		return nil, err
	}
	metrics.BillingRenewalRetries.WithLabelValues(metrics.RenewalRetryDeferred).Inc()
	slog.Info("billing lifecycle: a renewal try is still open at Mollie after its lease; read back again later",
		"component", "billing", "org_id", orgID, "paymentID", paymentID, "mollieStatus", payment.Status,
		"next", now.Add(renewalRetryLookAgain), "moved", moved)
	return nil, nil
}

// chargeRenewalRetry makes ob's next try: Mollie is asked first (its subscription ended, no payment of the team held,
// the failed renewal and its mandate), then the try is claimed, then the payment is created and recorded.
func chargeRenewalRetry(ctx context.Context, store renewalRetryStore, mollie renewalRetryMollie, cfg *config.Config,
	ob *database.OrganizationBilling, now time.Time) error {
	orgID, customerID := ob.OrganizationID, ob.BillingCustomerID

	// 🔴 Never two parties charging one period: a live subscription is Mollie's to charge.
	sched, err := mollie.GetSubscription(ctx, customerID, ob.BillingSubscriptionID)
	switch {
	case err != nil && billing.IsMollieFinalAnswer(err):
		// Mollie does not know the subscription, or will not show it: nothing tells whether it charges, and asking again
		// will not change the answer.
		slog.Error("billing lifecycle: Mollie refused to show the team's subscription; no renewal try",
			"component", "billing", "org_id", orgID, "subscriptionID", ob.BillingSubscriptionID, "error", err)
		return endRenewalRetries(ctx, store, ob, metrics.RenewalRetryError, "Mollie refused to show the subscription", true)
	case err != nil:
		return deferRenewalTry(orgID, "read the team's subscription", err)
	}
	if !sched.Ended() {
		slog.Error("billing lifecycle: a renewal try is due while Mollie's subscription is live; Mollie charges it, so Pulse's tries end",
			"component", "billing", "org_id", orgID, "subscriptionID", ob.BillingSubscriptionID, "mollieStatus", sched.Status)
		// Nothing is over for the team: Mollie charges the subscription. Nobody is told.
		return endRenewalRetries(ctx, store, ob, metrics.RenewalRetryStopped, "Mollie's subscription is live ("+sched.Status+")", false)
	}
	amountCents, currency, ok := billing.OpenAmount(sched)
	if !ok || currency != "EUR" {
		slog.Error("billing lifecycle: the ended subscription states no EUR amount; no renewal try",
			"component", "billing", "org_id", orgID, "subscriptionID", ob.BillingSubscriptionID, "amountCents", sched.AmountCents, "currency", sched.Currency)
		return endRenewalRetries(ctx, store, ob, metrics.RenewalRetryError, "the ended subscription states no EUR amount", true)
	}

	// The plan the try is named for, as the renewal is named. A pending upgrade holds no try by itself: only its charge
	// at Mollie does, while it is open or paid and not booked (billing.OpenAmountPaymentsHeld, below).
	planID, interval, err := renewalRetryPlan(ctx, store, ob)
	if err != nil {
		return err
	}

	// Never twice: a try, a card-change payment, a Pay now or an upgrade charge of the team that is open, or paid and not
	// booked yet, may settle the open amount already or pay a period of its own, and so may a retry of Mollie's own that
	// a payment of the subscription made before it ended (a Pay now cancels a live subscription, and a retry Mollie made
	// just before is still settling). An upgrade whose charge failed holds nothing: its retries wait while the team is
	// past due (screenUpgradeRetry), so waiting on it as well would hold both until day 14. A paid try leaves it pending,
	// and its retries are then priced against the period the try paid.
	payments, err := mollie.ListCustomerPayments(ctx, customerID, now.Add(-reconcileWindow))
	if err != nil {
		return deferRenewalTry(orgID, "read the team's payments", err)
	}
	hold, err := billing.OpenAmountPaymentsHeld(ctx, store, payments, ob)
	if err != nil {
		metrics.BillingRenewalRetries.WithLabelValues(metrics.RenewalRetryDeferred).Inc()
		slog.Warn("billing lifecycle: could not tell whether the team's payments are booked; renewal try made at the next pass",
			"component", "billing", "org_id", orgID, "error", err)
		return nil
	}
	if hold.Held() {
		metrics.BillingRenewalRetries.WithLabelValues(metrics.RenewalRetryDeferred).Inc()
		slog.Warn("billing lifecycle: Mollie holds a payment of the team that is open, or paid and not booked; no try",
			"component", "billing", "org_id", orgID, "payments", hold.IDs, "mollieRetry", hold.MollieRetry)
		return nil
	}

	// What the try pays: the failed renewal, with the mandate it was charged on, its method and its day.
	failed, ok := billing.FailedRenewalOf(payments, ob.BillingSubscriptionID, *ob.PaymentFailedAt)
	if !ok {
		slog.Error("billing lifecycle: the failed renewal is not among the customer's payments at Mollie; no renewal try",
			"component", "billing", "org_id", orgID, "subscriptionID", ob.BillingSubscriptionID, "failedAt", ob.PaymentFailedAt)
		return endRenewalRetries(ctx, store, ob, metrics.RenewalRetryError, "the failed renewal is not listed at Mollie", true)
	}
	mandateID, method, noMandate, gone, err := renewalRetryMandate(ctx, mollie, ob, failed)
	if err != nil {
		return deferRenewalTry(orgID, "read the failed renewal's mandate", err)
	}
	// A direct debit takes days to settle: one started too close to the end of the dunning window could be paid after
	// the team moved to the free plan. The days for the tries end before that for a team whose days count from the
	// failure; a team taken over from Mollie counts them from the takeover, so the margin is kept here. Decided by the
	// method the try would charge (renewalRetryMandate: a method the team saved after the failure, or the declined
	// renewal's own), never by the declined renewal's alone: a SEPA mandate saved after a declined card is a direct
	// debit, and a card saved after a refused debit is not.
	// With no mandate to charge now (gone, or pending), the declined renewal's own method decides, as it always did.
	if mandateID == "" {
		method = failed.Method
	}
	if billing.RenewalTryDirectDebitTooLate(method, *ob.PaymentFailedAt, cfg.BillingDunningDays, now) {
		return endRenewalRetries(ctx, store, ob, metrics.RenewalRetryStopped,
			"a direct debit started now could still be settling when the team moves to the free plan", true)
	}
	if gone {
		// The declined renewal's mandate can never be charged again (revoked, unknown or invalid, or the renewal named
		// none), and no other is ever charged in its place (ruling R171): no try is left to make. The tries end now,
		// claiming nothing, so no next try is shown that would never be made. A team that joined before its subscription's
		// fixed mandate was read when joining (JoinRenewalRetries) ends here at its next try.
		slog.Warn("billing lifecycle: the failed renewal's mandate is gone for good; the renewal tries end, nothing charged",
			"component", "billing", "org_id", orgID, "renewalMandateID", failed.MandateID, "method", failed.Method,
			"reason", noMandate, "triesUsed", ob.RenewalRetries)
		return endRenewalRetries(ctx, store, ob, metrics.RenewalRetryNoMandate, "the failed renewal's mandate is gone for good ("+noMandate+")", true)
	}

	// When the try was due, which a claim given back returns to (screenRenewalRetry let only a due try through).
	dueAt := now
	if ob.RenewalRetryAt != nil {
		dueAt = *ob.RenewalRetryAt
	}
	claimed, err := store.ClaimRenewalRetry(ctx, database.RenewalRetryClaim{
		OrgID:      orgID,
		Retries:    ob.RenewalRetries,
		MaxRetries: billing.RenewalRetryLimit,
		Now:        now,
		LeaseUntil: now.Add(renewalRetryClaimLease),
		// A Pay now claimed with no payment named holds the claim back for its lease, as screenRenewalRetry did; one
		// named holds it until it settles.
		PayNowStaleBefore: now.Add(-billing.PayNowClaimLease),
	})
	if err != nil {
		return err
	}
	if !claimed {
		slog.Warn("billing lifecycle: renewal try not claimed; the row changed since it was read, nothing charged",
			"component", "billing", "org_id", orgID)
		return nil
	}
	try := ob.RenewalRetries + 1

	if mandateID == "" {
		// The declined renewal's mandate cannot be charged yet (pending), and no other is ever charged in its place
		// (ruling R171). The try counts as used, so the next day's try still finds a mandate that turned valid, and the
		// tries still end after the fifth. A mandate gone for good ended the tries above.
		metrics.BillingRenewalRetries.WithLabelValues(metrics.RenewalRetryNoMandate).Inc()
		slog.Warn("billing lifecycle: the failed renewal's mandate cannot be charged; no try, the try counts as made",
			"component", "billing", "org_id", orgID, "try", try, "renewalMandateID", failed.MandateID, "method", failed.Method,
			"reason", noMandate)
		return failRenewalTry(ctx, store, orgID, try, now, "the failed renewal's mandate cannot be charged ("+noMandate+")")
	}

	// The metadata names the payment method the team has stored now, under the lock the card change takes too: a paid
	// try whose team stored another since (a card changed while the try was at Mollie) keeps that newer one.
	paymentID, err := mollie.CreateRecurringPayment(ctx, customerID, mandateID, amountCents,
		billing.RenewalRetryDescription(planID, interval), cfg.MollieWebhookURL(),
		billing.RenewalRetryMetadata(orgID, try, failed, ob.BillingMandateID))
	// What Mollie answered is written even if the pass is being stopped: a write lost here leaves only the lease.
	ctx = context.WithoutCancel(ctx)
	switch {
	case err == nil:
		metrics.BillingRenewalRetries.WithLabelValues(metrics.RenewalRetryCharged).Inc()
		recorded, rerr := store.RecordRenewalRetryPayment(ctx, orgID, try, paymentID)
		if rerr != nil || !recorded {
			// The try exists either way: its webhook applies a paid one, and the open claim's lease lets the next passes
			// ask Mollie about it before they charge again.
			metrics.BillingRenewalRetries.WithLabelValues(metrics.RenewalRetryError).Inc()
			slog.Error("billing lifecycle: renewal try charged but its payment was not recorded",
				"component", "billing", "org_id", orgID, "paymentID", paymentID, "recorded", recorded, "error", rerr)
		}
		slog.Info("billing lifecycle: renewal try charged", "component", "billing", "org_id", orgID, "paymentID", paymentID,
			"try", try, "amountCents", amountCents, "mandateID", mandateID, "renewalPaymentID", failed.PaymentID, "renewalDueOn", failed.DueOn.String())
		return nil
	case billing.IsMollieFinalAnswer(err):
		// Mollie refused the try for good (a mandate no longer valid, an amount it will not take): a definite answer for
		// this try, which counts as failed, as a payment that failed would.
		slog.Warn("billing lifecycle: Mollie refused a renewal try; counted as a failed try",
			"component", "billing", "org_id", orgID, "try", try, "error", err)
		return failRenewalTry(ctx, store, orgID, try, now, "Mollie refused the try")
	case billing.MollieMayHaveActed(err):
		// No clear answer (a timeout, a 5xx): Mollie may have created the try. The claim stays open and counted, its lease
		// running: if the try exists its webhook settles it (a failure schedules the next try a day later), and after the
		// lease the pass reads the team's payments at Mollie first, where an open try is found by its metadata and waited
		// on. Giving the claim back here could make a second payment of the same try, and a sixth try in all.
		metrics.BillingRenewalRetries.WithLabelValues(metrics.RenewalRetryDeferred).Inc()
		slog.Warn("billing lifecycle: Mollie gave no clear answer to a renewal try; the claim is kept and counted, the try looked for at Mollie after its lease",
			"component", "billing", "org_id", orgID, "try", try, "leaseUntil", now.Add(renewalRetryClaimLease), "error", err)
		return nil
	default:
		// Mollie refused the request for a reason that says nothing of the team (a 401 or 403: a key it no longer takes; a
		// 429; another 4xx): it created nothing, so the claim is given back, the try not counted and due as it was.
		released, rerr := store.ReleaseRenewalRetry(ctx, orgID, try, dueAt)
		deferRenewalTry(orgID, "create the renewal try", err)
		if rerr != nil || !released {
			slog.Error("billing lifecycle: a renewal try Mollie did not create could not be given back; its lease runs out within the hour",
				"component", "billing", "org_id", orgID, "try", try, "released", released, "error", rerr)
		}
		return rerr
	}
}

// renewalRetryMandate is the mandate ob's try charges. First the payment method the team saved after its renewal failed,
// when it stored one (its billing_mandate_id is not the declined one, and Mollie created it after the failure) and Mollie
// states it valid (billing.RenewalRetrySavedMandateUsable, ruled 11-12-2026): the team chose it after the failure. Else
// (ruling R171) the one the failed renewal was charged on, read back from Mollie, and only while it is valid
// (billing.RenewalRetryMandateUsable). An empty id with no error means no try can be made now, and noMandate says why:
// the renewal named no mandate, Mollie states it pending or invalid, or answers that it is gone (410 for a mandate it
// revoked with the subscription, 404). gone says the mandate can never be charged again (billing.MandateGoneForGood, or
// no mandate named), so no later try could be made either; only a pending one may still turn valid. An error means
// Mollie did not say, and the try waits. method is the chosen mandate's method as Mollie states it (the failed renewal's
// own method when Mollie states none), which decides whether a direct debit would start too late.
func renewalRetryMandate(ctx context.Context, mollie renewalRetryMollie, ob *database.OrganizationBilling, failed billing.FailedRenewal) (mandateID, method, noMandate string, gone bool, err error) {
	customerID := ob.BillingCustomerID
	if saved := ob.BillingMandateID; saved != "" && saved != failed.MandateID {
		mandate, err := mollie.GetMandate(ctx, customerID, saved)
		switch {
		case err == nil && billing.RenewalRetrySavedMandateUsable(ob, mandate):
			return saved, mandate.Method, "", false, nil
		case err != nil && !billing.IsMollieFinalAnswer(err):
			// Mollie did not say whether the team's own method can be charged: the try waits rather than charge the
			// declined one in its place.
			return "", "", "", false, err
		}
		// Saved before the failure, not valid, or gone: the declined renewal's own mandate, as before.
	}
	if failed.MandateID == "" {
		return "", "", "the renewal names no mandate", true, nil
	}
	mandate, err := mollie.GetMandate(ctx, customerID, failed.MandateID)
	switch {
	case err == nil && billing.RenewalRetryMandateUsable(failed.MandateID, mandate):
		method := mandate.Method
		if method == "" {
			method = failed.Method
		}
		return failed.MandateID, method, "", false, nil
	case err == nil:
		return "", "", "the mandate is " + mandate.Status, billing.MandateGoneForGood(mandate, nil), nil
	case billing.IsMollieFinalAnswer(err):
		return "", "", fmt.Sprintf("Mollie answered %d for the mandate", billing.MollieErrorStatus(err)), true, nil
	}
	return "", "", "", false, err
}

// deferRenewalTry leaves a team's try as it is for the next pass after a Mollie call that settled nothing (what names
// the call), and counts it: deferred when the answer can pass without anyone acting (Mollie unreachable, a 5xx, a 408 or
// a 429), error when it repeats until a person acts (a 401 or 403, an API key Mollie no longer takes, or another 4xx).
// It never ends the tries nor uses one: a team is charged no less for a key or an outage on Pulse's side.
func deferRenewalTry(orgID, what string, err error) error {
	if billing.IsMollieErrorPassing(err) {
		metrics.BillingRenewalRetries.WithLabelValues(metrics.RenewalRetryDeferred).Inc()
		slog.Warn("billing lifecycle: could not "+what+" at Mollie; the renewal try waits for the next pass",
			"component", "billing", "org_id", orgID, "error", err)
		return nil
	}
	metrics.BillingRenewalRetries.WithLabelValues(metrics.RenewalRetryError).Inc()
	slog.Error("billing lifecycle: Mollie refused to "+what+" for a reason that says nothing of the team; the renewal try waits, a person should look",
		"component", "billing", "org_id", orgID, "mollieStatus", billing.MollieErrorStatus(err), "error", err)
	return nil
}

// failRenewalTry settles a claimed try that did not reach Mollie as a payment (no valid mandate, or Mollie refused it):
// the next try is due a day later, or, after the last, the tries end (given up), recorded for the retries-ended email.
func failRenewalTry(ctx context.Context, store renewalRetryStore, orgID string, try int, now time.Time, reason string) error {
	if try >= billing.RenewalRetryLimit {
		ended, err := store.EndRenewalRetries(ctx, database.RenewalRetryEnd{OrgID: orgID, Retries: try, MaxRetries: billing.RenewalRetryLimit,
			Notify: true})
		if err != nil {
			return err
		}
		if ended {
			metrics.BillingRenewalRetries.WithLabelValues(metrics.RenewalRetryGivenUp).Inc()
			slog.Warn("billing lifecycle: the last renewal try did not go through; nothing more is charged, the team stays past due",
				"component", "billing", "org_id", orgID, "reason", reason)
		}
		return nil
	}
	scheduled, err := store.ScheduleNextRenewalRetry(ctx, database.RenewalRetryNext{
		OrgID: orgID, Retries: try, DueAt: now.Add(billing.RenewalRetryEvery),
	})
	if err != nil {
		return err
	}
	if scheduled {
		metrics.BillingRenewalRetries.WithLabelValues(metrics.RenewalRetryScheduled).Inc()
	}
	return nil
}

// endRenewalRetries ends ob's tries while the team stays past due (stopped, or error: a try the pass cannot make), and
// counts it under outcome once. notify records the end for the retries-ended email (database.RenewalRetryEnd.Notify):
// false only for a team cancelling at the period's end and a subscription found live, for which nothing is over.
func endRenewalRetries(ctx context.Context, store renewalRetryStore, ob *database.OrganizationBilling, outcome, reason string, notify bool) error {
	ended, err := store.EndRenewalRetries(ctx, database.RenewalRetryEnd{
		OrgID: ob.OrganizationID, Retries: ob.RenewalRetries, PaymentID: ob.RenewalRetryPaymentID, MaxRetries: billing.RenewalRetryLimit,
		Notify: notify,
	})
	if err != nil {
		return err
	}
	if ended {
		metrics.BillingRenewalRetries.WithLabelValues(outcome).Inc()
		slog.Warn("billing lifecycle: renewal tries ended; nothing more is charged", "component", "billing",
			"org_id", ob.OrganizationID, "reason", reason, "triesUsed", ob.RenewalRetries, "teamTold", notify)
	}
	return nil
}

// renewalRetryPlan is the plan the failed renewal billed for, as the renewal and the dunning cure decide it: a change
// scheduled for the renewal (a downgrade) applies with it, and an upgrade waiting on its prorated charge does not (it
// stays pending through the renewal: renewalPlanChange in the payment webhook). It names the try, as the renewal's
// subscription is named. The pending upgrade holds no try by itself: only its charge does, while Mollie holds it open
// or paid and not booked (billing.OpenAmountPaymentsHeld).
func renewalRetryPlan(ctx context.Context, offers billing.OfferReader, ob *database.OrganizationBilling) (planID, interval string, err error) {
	if ob.PendingPlanID == "" {
		return ob.PlanID, ob.BillingInterval, nil
	}
	timing, err := billing.PendingChangeTimingOf(ctx, offers, ob)
	if err != nil {
		return "", "", err
	}
	if timing == billing.PendingChangeOnPayment {
		return ob.PlanID, ob.BillingInterval, nil
	}
	return ob.PendingPlanID, ob.PendingInterval, nil
}
