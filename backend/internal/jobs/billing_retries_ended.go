//go:build !community

package jobs

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"strconv"
	"strings"
	"time"

	"github.com/ciphera/pulse-backend/internal/billing"
	"github.com/ciphera/pulse-backend/internal/billingstate"
	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/features"
	"github.com/ciphera/pulse-backend/internal/messaging"
	"github.com/ciphera/pulse-backend/internal/metrics"
	"github.com/ciphera/pulse-backend/internal/notifications"
)

// The retries-ended email (billing_retries_ended, iris migration 068, pulse-backend migration 331; design
// an internal note, change 1, ruled 11-12-2026). A team told "We'll try the charge
// again on ..." heard nothing when the tries ended. Now its owner gets one email per failed payment when no automatic
// try is left:
//
//   - a renewal: Pulse's tries ended without a payment (database.EndRenewalRetries with Notify, from the payment webhook
//     or the billing pass), or Mollie ended the subscription after the five days and none of Pulse's tries was left
//     (database.MarkRenewalRetriesOver, from JoinRenewalRetries). Each records renewal_retries_ended_at once per failure;
//   - an upgrade dropped after its retries (its last retry failed or was refused, no retry left, no mandate, the period
//     ended): ApplyProrationFailure and DropPendingUpgrade record upgrade_retries_ended_at with the amount.
//
// A renewal's email opens with who charged the failed payment again, read from Mollie's payments when it is decided
// (renewalRetriesCharged): Pulse's tries ("We tried the charge again", pulse_tried true), Mollie's own retries alone
// ("The charge was tried again", pulse_tried false), or nobody (nobody_tried true: the mandate was gone or pending at
// every try, the renewal was not listed, a direct debit was taken over too late to start one; "We could not charge
// your payment method again after {failed_on}, so we will not try again.", ruled 11-12-2026, the design's question
// 11). nobody_tried is never sent together with pulse_tried.
//
// 🔑 LEVEL-TRIGGERED, ONE READER. The tries end in many places, in the webhook and in the pass; an email sent from each
// would be that many chances to miss one or send two. Each place records the moment on the row, and this step, after the
// tries and the upgrade retries in every billing pass, reads the rows that hold one and decides each again under the
// team's billing lock. Its dedup key is built from the recorded moment, which is written once and never moves, so an
// hourly pass, a second replica and a restart all produce the same key, and Iris sends one.
//
//   - Held, never dropped, while a payment of the open amount is in flight (billing.OpenAmountPaymentInFlight: one of
//     Pulse's tries, a Pay now, Mollie's own retry; a direct debit can be there for days): "We will not try it again"
//     must not be read while a payment may still go through. Paid: the failure ends, the record is reset with it, no
//     email. Failed: the next pass sends it.
//   - Never after the dunning deadline: the plan-ended email speaks then.
//   - A renewal's email, once produced, is stamped on the row (renewal_retries_ended_notified_at) so later passes leave
//     it; both are reset when the failure ends. An upgrade's record is cleared once produced, or after 7 days unsent.
//   - No NOT_BEFORE floor is needed: only this change writes the records (migration 331 starts every row at NULL), so
//     the first pass after the deploy finds no back catalogue, and the dunning deadline bounds each one.
//   - The umbrella kill switch customer-email-disabled stops the step: every email it would produce is counted stopped,
//     nothing is produced or cleared, and it goes once the switch is released, if it is still due. The payment-failed
//     email has no switch of its own, so neither does this one.
//
// To the team's owner by user id (database.BillingRecipient), as the payment-failed email it follows (R141).

const (
	// retriesEndedBatch bounds one pass's reads; a team left over is read at the next pass.
	retriesEndedBatch = 200
	// upgradeRetriesEndedKeep is how long a dropped upgrade's record waits to be produced before it is cleared unsent.
	upgradeRetriesEndedKeep = 7 * 24 * time.Hour
)

// retriesEndedStore is what the step reads and writes (*database.Client).
type retriesEndedStore interface {
	ListRetriesEndedNotices(ctx context.Context, limit int) ([]string, error)
	WithBillingLock(ctx context.Context, orgID string, fn func(ctx context.Context) error) error
	GetOrganizationBilling(ctx context.Context, orgID string) (*database.OrganizationBilling, error)
	ClearUpgradeRetriesEnded(ctx context.Context, orgID string, at time.Time) (bool, error)
	MarkRenewalRetriesEndedNotified(ctx context.Context, orgID string, at time.Time) (bool, error)
	billing.PaymentBookings
	database.TeamOwnerReader
	CreateAndFanoutEvent(ctx context.Context, organizationID string, typ notifications.NotificationType, payload json.RawMessage,
		linkURL, linkLabelKey *string, opts messaging.ProduceOpts) (string, int, error)
}

var _ retriesEndedStore = (*database.Client)(nil)

// retriesEndedMollie is what the step asks Mollie: the team's payments, which say who charged the failed renewal again
// and whether a payment of it is still in progress.
type retriesEndedMollie interface {
	ListCustomerPayments(ctx context.Context, customerID string, since time.Time) ([]billing.MolliePaymentSummary, error)
}

// retriesEndedNotice is one email the step decided to produce, built under the billing lock and produced after it.
type retriesEndedNotice struct {
	kind     string
	payload  notifications.BillingRetriesEndedPayload
	dedupKey string
	// endedAt is the record the email is for: renewal_retries_ended_at, stamped once produced, or upgrade_retries_ended_at,
	// cleared once produced.
	endedAt time.Time
}

// ProduceRetriesEndedNotices is the billing pass's retries-ended step (see the file comment).
func ProduceRetriesEndedNotices(ctx context.Context, store retriesEndedStore, mollie retriesEndedMollie, flags features.Flags, dunningDays int,
	now time.Time) {
	// Fails closed: until the switches have loaded (or with none), nothing is sent.
	live := flags != nil && !flags.Disabled(features.CustomerEmailDisabled, features.FailClosed)
	ids, err := store.ListRetriesEndedNotices(ctx, retriesEndedBatch)
	if err != nil {
		metrics.BillingRetriesEndedNotices.WithLabelValues(notifications.RetriesEndedRenewal, metrics.RetriesEndedError).Inc()
		slog.Error("billing lifecycle: list the retries-ended emails failed", "component", "billing", "error", err)
		return
	}
	for _, orgID := range ids {
		if ctx.Err() != nil {
			return
		}
		var notices []retriesEndedNotice
		err := store.WithBillingLock(ctx, orgID, func(ctx context.Context) error {
			var derr error
			notices, derr = decideRetriesEnded(ctx, store, mollie, orgID, dunningDays, now, live)
			return derr
		})
		if err != nil {
			metrics.BillingRetriesEndedNotices.WithLabelValues(notifications.RetriesEndedRenewal, metrics.RetriesEndedError).Inc()
			slog.Error("billing lifecycle: deciding a retries-ended email failed; the next pass decides again", "component", "billing",
				"org_id", orgID, "error", err)
			continue
		}
		for _, n := range notices {
			if !live {
				metrics.BillingRetriesEndedNotices.WithLabelValues(n.kind, metrics.RetriesEndedStopped).Inc()
				slog.Warn("billing lifecycle: a retries-ended email waits; customer-email-disabled is engaged", "component", "billing",
					"org_id", orgID, "kind", n.kind)
				continue
			}
			produceRetriesEnded(ctx, store, orgID, n)
		}
	}
}

// decideRetriesEnded reads the team's row under its billing lock and returns the emails due now: one per kind whose
// record is set and whose moment holds. While live it clears a dropped upgrade's record that can never be sent (too old,
// no amount, its team no longer active or cancelling); with the umbrella switch engaged it changes nothing.
func decideRetriesEnded(ctx context.Context, store retriesEndedStore, mollie retriesEndedMollie, orgID string, dunningDays int, now time.Time,
	live bool) ([]retriesEndedNotice, error) {
	ob, err := store.GetOrganizationBilling(ctx, orgID)
	if err != nil {
		return nil, err
	}
	if ob == nil {
		return nil, nil
	}
	var notices []retriesEndedNotice
	if ob.RenewalRetriesEndedAt != nil && ob.RenewalRetriesEndedNotifiedAt == nil {
		if n, ok := renewalRetriesEndedNotice(ob, dunningDays, now); ok {
			// Who charged the failed renewal again, and whether a payment of it is still in progress, as Mollie lists it.
			tried, err := renewalRetriesCharged(ctx, store, mollie, ob, now)
			if err != nil {
				return nil, err
			}
			switch tried {
			case retriedByPulse, retriedByMollie:
				pulseTried := tried == retriedByPulse
				n.payload.PulseTried = &pulseTried
				notices = append(notices, n)
			case retriedByNobody:
				// Nobody charged the renewal again after it failed (the mandate was gone or pending at every try, the renewal
				// was not listed, a direct debit taken over too late to start one): neither "We tried the charge again" nor
				// "The charge was tried again" is true, so the email says "We could not charge your payment method again"
				// instead (nobody_tried). pulse_tried stays out: the two never travel together.
				nobodyTried := true
				n.payload.NobodyTried = &nobodyTried
				notices = append(notices, n)
				slog.Info("billing lifecycle: nobody charged the failed renewal again; its retries-ended email says so",
					"component", "billing", "org_id", orgID)
			case retriedInProgress:
				metrics.BillingRetriesEndedNotices.WithLabelValues(n.kind, metrics.RetriesEndedHeld).Inc()
			default:
				return nil, fmt.Errorf("who charged the failed renewal again: unknown answer %d", tried)
			}
		}
	}
	if ob.UpgradeRetriesEndedAt != nil {
		n, ok, clear := upgradeRetriesEndedNotice(ob, now)
		if clear && live {
			if _, err := store.ClearUpgradeRetriesEnded(ctx, orgID, *ob.UpgradeRetriesEndedAt); err != nil {
				return notices, err
			}
		}
		if ok {
			notices = append(notices, n)
		}
	}
	if err := checkRetriesEndedNotices(notices); err != nil {
		return nil, err
	}
	return notices, nil
}

// checkRetriesEndedNotices refuses a decided email that must never be produced: one without a dedup key, or one that says
// both that nobody charged the renewal again and who did (nobody_tried with pulse_tried). Either is a fault of this file,
// reported as an error every pass rather than sent.
func checkRetriesEndedNotices(notices []retriesEndedNotice) error {
	for _, n := range notices {
		if n.dedupKey == "" {
			return fmt.Errorf("retries-ended email without a dedup key")
		}
		if n.payload.NobodyTried != nil && n.payload.PulseTried != nil {
			return fmt.Errorf("retries-ended email says both that nobody charged the renewal again and who did")
		}
	}
	return nil
}

// renewalRetriesEndedNotice decides a renewal's email from the row (the moment, as a predicate): past due with its
// failure recorded, not cancelling, the end of its tries recorded and no try running, no payment of the open amount in
// flight, before the dunning deadline, its open amount stored. ok false holds or skips it, counted.
func renewalRetriesEndedNotice(ob *database.OrganizationBilling, dunningDays int, now time.Time) (retriesEndedNotice, bool) {
	kind := notifications.RetriesEndedRenewal
	count := func(outcome, why string) {
		metrics.BillingRetriesEndedNotices.WithLabelValues(kind, outcome).Inc()
		slog.Debug("billing lifecycle: no retries-ended email now", "component", "billing", "org_id", ob.OrganizationID,
			"kind", kind, "outcome", outcome, "reason", why)
	}
	switch {
	case ob.SubscriptionStatus != billingstate.StatusPastDue || ob.PaymentFailedAt == nil:
		count(metrics.RetriesEndedNotDue, "the failure is over")
		return retriesEndedNotice{}, false
	case ob.CancelAtPeriodEnd:
		count(metrics.RetriesEndedNotDue, "cancelling at the period's end")
		return retriesEndedNotice{}, false
	case ob.RenewalRetryAt != nil || ob.RenewalRetryPaymentID != "" || ob.RenewalRetryClaimedAt != nil:
		count(metrics.RetriesEndedHeld, "a try is due or running")
		return retriesEndedNotice{}, false
	case billing.OpenAmountPaymentInFlight(ob, now):
		count(metrics.RetriesEndedHeld, "a payment of the open amount is in flight")
		return retriesEndedNotice{}, false
	}
	deadline := billing.DunningDeadline(*ob.PaymentFailedAt, dunningDays)
	if !now.Before(deadline) {
		count(metrics.RetriesEndedNotDue, "past the dunning deadline")
		return retriesEndedNotice{}, false
	}
	if ob.OpenAmountCents == nil || *ob.OpenAmountCents <= 0 || ob.OpenAmountCurrency == "" {
		// The webhook stores it with the failure, the reconciler within the hour when it could not.
		count(metrics.RetriesEndedHeld, "the open amount is not stored yet")
		return retriesEndedNotice{}, false
	}
	// Who charged the renewal again (pulse_tried) is read from Mollie's payments by the caller (renewalRetriesCharged).
	return retriesEndedNotice{
		kind: kind,
		payload: notifications.BillingRetriesEndedPayload{
			Kind:        kind,
			AmountCents: *ob.OpenAmountCents,
			Currency:    ob.OpenAmountCurrency,
			FailedOn:    ob.PaymentFailedAt.UTC().Format(time.DateOnly),
			Deadline:    deadline.UTC().Format(time.DateOnly),
		},
		dedupKey: retriesEndedDedupKey(ob.OrganizationID, kind, *ob.RenewalRetriesEndedAt),
		endedAt:  *ob.RenewalRetriesEndedAt,
	}, true
}

// upgradeRetriesEndedNotice decides a dropped upgrade's email from the row. clear: the record can never be sent and is
// cleared now (older than upgradeRetriesEndedKeep, no amount known, or the team no longer active or cancelling).
func upgradeRetriesEndedNotice(ob *database.OrganizationBilling, now time.Time) (n retriesEndedNotice, ok, clear bool) {
	kind := notifications.RetriesEndedUpgrade
	count := func(outcome, why string) {
		metrics.BillingRetriesEndedNotices.WithLabelValues(kind, outcome).Inc()
		slog.Info("billing lifecycle: a dropped upgrade's retries-ended email is not sent", "component", "billing",
			"org_id", ob.OrganizationID, "outcome", outcome, "reason", why, "droppedAt", ob.UpgradeRetriesEndedAt)
	}
	switch {
	case now.Sub(*ob.UpgradeRetriesEndedAt) > upgradeRetriesEndedKeep:
		count(metrics.RetriesEndedStale, "recorded more than 7 days ago")
		return retriesEndedNotice{}, false, true
	case ob.UpgradeRetriesEndedAmountCents == nil || *ob.UpgradeRetriesEndedAmountCents <= 0:
		count(metrics.RetriesEndedNoAmount, "the amount of the upgrade's charge is not known")
		return retriesEndedNotice{}, false, true
	case ob.SubscriptionStatus != billingstate.StatusActive || ob.CancelAtPeriodEnd:
		count(metrics.RetriesEndedNotDue, "the team is no longer active, or is cancelling")
		return retriesEndedNotice{}, false, true
	}
	return retriesEndedNotice{
		kind: kind,
		payload: notifications.BillingRetriesEndedPayload{
			Kind:        kind,
			AmountCents: *ob.UpgradeRetriesEndedAmountCents,
			// Pulse charges an upgrade in euros only (CreateRecurringPayment takes no currency).
			Currency: "EUR",
		},
		dedupKey: retriesEndedDedupKey(ob.OrganizationID, kind, *ob.UpgradeRetriesEndedAt),
		endedAt:  *ob.UpgradeRetriesEndedAt,
	}, true, false
}

// produceRetriesEnded produces one decided email to the team's owner, then stamps a renewal's record as produced or
// clears a dropped upgrade's. A failure leaves the record for the next pass, which produces the same key.
func produceRetriesEnded(ctx context.Context, store retriesEndedStore, orgID string, n retriesEndedNotice) {
	ownerID, err := database.BillingRecipient(ctx, store, orgID)
	if err != nil {
		metrics.BillingRetriesEndedNotices.WithLabelValues(n.kind, metrics.RetriesEndedError).Inc()
		slog.Error("billing lifecycle: read the team's owner for the retries-ended email failed", "component", "billing",
			"org_id", orgID, "kind", n.kind, "error", err)
		return
	}
	if ownerID == "" {
		metrics.BillingRetriesEndedNotices.WithLabelValues(n.kind, metrics.RetriesEndedNoOwner).Inc()
		slog.Error("billing lifecycle: the team has no owner, so the retries-ended email is not sent", "component", "billing",
			"org_id", orgID, "kind", n.kind)
		return
	}
	payload, err := json.Marshal(n.payload)
	if err != nil {
		metrics.BillingRetriesEndedNotices.WithLabelValues(n.kind, metrics.RetriesEndedError).Inc()
		slog.Error("billing lifecycle: marshal the retries-ended email failed", "component", "billing", "org_id", orgID, "error", err)
		return
	}
	linkURL, linkLabel := billingSettingsPath, "view_billing"
	if _, _, err := store.CreateAndFanoutEvent(ctx, orgID, notifications.BillingRetriesEnded, payload, &linkURL, &linkLabel,
		messaging.ProduceOpts{
			DedupKey:   n.dedupKey,
			Recipients: []messaging.Subject{{SubjectType: messaging.SubjectTypeUser, SubjectRef: ownerID}},
		}); err != nil {
		metrics.BillingRetriesEndedNotices.WithLabelValues(n.kind, metrics.RetriesEndedError).Inc()
		slog.Error("billing lifecycle: produce the retries-ended email failed; the next pass produces it again", "component", "billing",
			"org_id", orgID, "kind", n.kind, "error", err)
		return
	}
	metrics.BillingRetriesEndedNotices.WithLabelValues(n.kind, metrics.RetriesEndedProduced).Inc()
	slog.Info("billing lifecycle: retries-ended email produced", "component", "billing", "org_id", orgID, "kind", n.kind,
		"dedupKey", n.dedupKey)
	// Written after the produce: a write lost here makes the next pass produce the same key, which Iris holds already.
	var werr error
	if n.kind == notifications.RetriesEndedUpgrade {
		_, werr = store.ClearUpgradeRetriesEnded(ctx, orgID, n.endedAt)
	} else {
		_, werr = store.MarkRenewalRetriesEndedNotified(ctx, orgID, n.endedAt)
	}
	if werr != nil {
		slog.Error("billing lifecycle: a produced retries-ended email could not be recorded; the next pass produces the same key",
			"component", "billing", "org_id", orgID, "kind", n.kind, "error", werr)
	}
}

// retriesEndedDedupKey is one email per failed payment: the team, the kind and the moment its tries ended, which is
// written once and never moves (never anything that changes between passes).
func retriesEndedDedupKey(orgID, kind string, endedAt time.Time) string {
	return "billing_retries_ended:" + orgID + ":" + kind + ":" + strconv.FormatInt(endedAt.Unix(), 10)
}

// Who charged a failed renewal again after it failed (renewalRetriesCharged).
type renewalRetried int

const (
	// retriedByNobody: no charge of the renewal after the failure, by Pulse or by Mollie ("We could not charge your
	// payment method again", nobody_tried true).
	retriedByNobody renewalRetried = iota
	// retriedByPulse: at least one of Pulse's tries reached Mollie as a payment and did not go through ("We tried").
	retriedByPulse
	// retriedByMollie: Mollie retried the renewal itself and none of Pulse's tries reached it ("The charge was tried").
	retriedByMollie
	// retriedInProgress: a payment of the open amount is still in progress at Mollie, or paid and not booked
	// (billing.OpenAmountPaymentsHeld): the email waits, as for a payment the row records in flight.
	retriedInProgress
)

// renewalRetriesCharged reads the team's payments at Mollie and says who charged its failed renewal again
// (billing.RetriedAfterFailure: Pulse's tries, Mollie's own retries, never the declined renewal itself). The row alone cannot tell: the end
// of the tries leaves their count at the limit, and a team that joins late counts the days already passed as used. A
// list Mollie does not answer is an error, and the next pass decides again.
func renewalRetriesCharged(ctx context.Context, store billing.PaymentBookings, mollie retriesEndedMollie, ob *database.OrganizationBilling,
	now time.Time) (renewalRetried, error) {
	payments, err := mollie.ListCustomerPayments(ctx, ob.BillingCustomerID, now.Add(-billing.OpenAmountPaymentsLookback))
	if err != nil {
		return retriedByNobody, fmt.Errorf("list the team's payments: %w", err)
	}
	hold, err := billing.OpenAmountPaymentsHeld(ctx, store, payments, ob)
	if err != nil {
		return retriedByNobody, fmt.Errorf("tell whether the team's payments are booked: %w", err)
	}
	if hold.Held() {
		return retriedInProgress, nil
	}
	byPulse, byMollie := billing.RetriedAfterFailure(payments, ob)
	switch {
	case byPulse:
		return retriedByPulse, nil
	case byMollie:
		return retriedByMollie, nil
	}
	return retriedByNobody, nil
}

// retriesEndedStillTrue checks a routed retries-ended email again when Dittofeed hands it back (messageRechecks): the
// producer decided under the team's billing lock, and the email is delivered later. Read from the team's billing row
// now; the email's dedup key names its kind and the end of the tries it is about.
//
//   - a renewal: still past due with its failure recorded (paid means the failure ended), not cancelling, the same end of
//     the tries recorded (reset means the failure ended, or a new one began), and no payment of the open amount in flight
//     (billing.OpenAmountPaymentInFlight): "We will not try it again" is never delivered while a payment may go through;
//   - an upgrade: the team still active and not cancelling, as the producer requires.
//
// A key that does not parse is delivered as stored (a producer fault is never turned into a silent drop here).
func retriesEndedStillTrue(ctx context.Context, store routedStore, msg *database.DittofeedMessage, now time.Time) (bool, string, error) {
	kind, endedUnix, ok := parseRetriesEndedKey(msg.MessageID)
	if !ok {
		slog.Error("routed message: a retries-ended email whose key does not parse is delivered as stored", "message_id", msg.MessageID)
		return true, "", nil
	}
	ob, err := store.GetOrganizationBilling(ctx, msg.OrgID)
	if err != nil {
		return false, "", fmt.Errorf("read the team's billing row: %w", err)
	}
	if ob == nil {
		return false, "the team has no billing row", nil
	}
	if kind == notifications.RetriesEndedUpgrade {
		if ob.SubscriptionStatus != billingstate.StatusActive || ob.CancelAtPeriodEnd {
			return false, "the team is no longer active, or is cancelling", nil
		}
		return true, "", nil
	}
	switch {
	case ob.SubscriptionStatus != billingstate.StatusPastDue || ob.PaymentFailedAt == nil:
		return false, "the failure has ended", nil
	case ob.RenewalRetriesEndedAt == nil || ob.RenewalRetriesEndedAt.Unix() != endedUnix:
		return false, "the end of the tries was reset", nil
	case ob.CancelAtPeriodEnd:
		return false, "the team is cancelling", nil
	case billing.OpenAmountPaymentInFlight(ob, now):
		return false, "a payment of the open amount is in flight", nil
	}
	return true, "", nil
}

// parseRetriesEndedKey reads retriesEndedDedupKey's kind and moment back.
func parseRetriesEndedKey(key string) (kind string, endedUnix int64, ok bool) {
	parts := strings.Split(key, ":")
	if len(parts) != 4 || parts[0] != "billing_retries_ended" {
		return "", 0, false
	}
	if parts[2] != notifications.RetriesEndedRenewal && parts[2] != notifications.RetriesEndedUpgrade {
		return "", 0, false
	}
	n, err := strconv.ParseInt(parts[3], 10, 64)
	if err != nil {
		return "", 0, false
	}
	return parts[2], n, true
}
