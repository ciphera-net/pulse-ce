//go:build !community

package database

import (
	"context"
	"database/sql"
	"fmt"
	"time"

	"github.com/ciphera/pulse-backend/internal/billingstate"
)

// Pulse's tries of a failed renewal (migration 308, ruling R163). Mollie ends a card subscription at its first declined
// renewal, so once it has ended the subscription of a past-due team, Pulse tries the open amount itself, once a day, up
// to five times: the payment webhook and the reconciler let a team join (StartRenewalRetries, or SkipRenewalRetries when
// the mandate its subscription was fixed to is gone and no try can be made), the billing pass makes
// each try (internal/jobs/billing_renewal_retry.go), and the payment webhook schedules the next try when one fails. The
// state lives on the billing row beside payment_failed_at, the failure it belongs to: renewal_retries,
// renewal_retry_at, renewal_retry_payment_id and renewal_retry_claimed_at (see OrganizationBilling). A claim stays open
// (renewal_retry_claimed_at set) from the claim until Mollie names the try's payment, the claim is given back or the try
// is settled: while it is open the try may exist at Mollie. Once Mollie names the payment, renewal_retry_at keeps the
// claim's lease: if the try's webhook has not settled it by then (a webhook Mollie never delivered), the billing pass
// reads the payment back at Mollie and applies it through the webhook's own code, and while Mollie still holds it open
// (a direct debit takes days) the pass looks again an hour later (WaitOnRenewalRetryPayment). When Mollie leaves a
// failed renewal unretried for two days while the subscription stays active, the reconciler takes it over
// (ClaimRenewalTakeover before it asks Mollie to end the subscription, ReleaseRenewalTakeover when Mollie did not) and
// the tries count from that takeover (renewal_takeover_at, migration 330).
//
// Every write below is a compare-and-set on the state its caller read under the team's billing lock, so a writer that
// changed the row in between (a paid open amount, a cancel, the move to the free plan, a second billing pass) makes it
// a no-op that reports false, never a write over a change it did not see. A try is charged only for a team that is
// still past due, has a failure recorded and is not cancelling: the claim requires all three again.

// RenewalRetryStart lets a past-due team join the tries of its failed renewal (billing.StartRenewalRetries decided it).
type RenewalRetryStart struct {
	OrgID string
	// FailedAt is payment_failed_at as read: the failure the tries belong to.
	FailedAt time.Time
	// Retries is how many tries count as used when the team joins: the days already passed since the failure.
	Retries int
	// DueAt is when the first try left is due.
	DueAt time.Time
}

// StartRenewalRetries schedules a past-due team's first try, once per failure: only while the team is still past due
// with that failure, not cancelling, and holds no tries yet. Reports whether it scheduled; false means the team joined
// already (a second webhook, the reconciler after the webhook) or its failure ended, and nothing changed.
func (c *Client) StartRenewalRetries(ctx context.Context, s RenewalRetryStart) (bool, error) {
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()
	return execAffectedOne(ctx, c.getDB(), "start renewal retries", `
		UPDATE organization_billing
		   SET renewal_retries = $3, renewal_retry_at = $4, renewal_retry_payment_id = '', updated_at = NOW()
		 WHERE organization_id = $1
		   AND subscription_status = $5
		   AND payment_failed_at = $2
		   AND NOT COALESCE(cancel_at_period_end, FALSE)
		   AND renewal_retries = 0
		   AND renewal_retry_at IS NULL
		   AND renewal_retry_payment_id = ''`,
		s.OrgID, s.FailedAt, s.Retries, s.DueAt, billingstate.StatusPastDue)
}

// RenewalRetrySkip records that a past-due team gets no try of its failed renewal (billing.MandateGoneForGood: the
// mandate its ended subscription was fixed to is gone, and a try charges no other).
type RenewalRetrySkip struct {
	OrgID string
	// FailedAt is payment_failed_at as read: the failure the decision belongs to.
	FailedAt time.Time
	// MaxRetries is what renewal_retries is set to (billing.RenewalRetryLimit), as EndRenewalRetries leaves a team whose
	// tries are over.
	MaxRetries int
}

// SkipRenewalRetries records, once per failure, that a past-due team gets no try: no try left and none due, the state
// EndRenewalRetries leaves, so no next try is ever shown for it (billing.NextRenewalTry), the billing pass lists nothing,
// and neither the reconciler nor a later webhook lets the team join. The same conditions as StartRenewalRetries: still
// past due with that failure, not cancelling, no tries yet. The team's plan and failure are left as they are: Pay now,
// the card-change checkout and the day-14 move to the free plan work as before. Reports whether it wrote.
func (c *Client) SkipRenewalRetries(ctx context.Context, s RenewalRetrySkip) (bool, error) {
	if s.MaxRetries <= 0 {
		return false, fmt.Errorf("skip renewal retries: no try limit given")
	}
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()
	return execAffectedOne(ctx, c.getDB(), "skip renewal retries", `
		UPDATE organization_billing
		   SET renewal_retries = $3, renewal_retry_at = NULL, renewal_retry_payment_id = '', renewal_retry_claimed_at = NULL,
		       updated_at = NOW()
		 WHERE organization_id = $1
		   AND subscription_status = $4
		   AND payment_failed_at = $2
		   AND NOT COALESCE(cancel_at_period_end, FALSE)
		   AND renewal_retries = 0
		   AND renewal_retry_at IS NULL
		   AND renewal_retry_payment_id = ''`,
		s.OrgID, s.FailedAt, s.MaxRetries, billingstate.StatusPastDue)
}

// RenewalTakeoverClaim is the reconciler's claim on taking a failed renewal over from Mollie (migration 330), made under
// the team's billing lock BEFORE Mollie is asked to end the subscription: the state the reconciler read, which the claim
// requires unchanged.
type RenewalTakeoverClaim struct {
	OrgID string
	// FailedAt is payment_failed_at as read: the failure the takeover belongs to.
	FailedAt time.Time
	// SubscriptionID is billing_subscription_id as read: the subscription Mollie is asked to end.
	SubscriptionID string
	// At is the takeover's moment, which the tries then count from.
	At time.Time
}

// ClaimRenewalTakeover records that the reconciler is taking the team's failed renewal over from Mollie
// (renewal_takeover_at = c.At), under the conditions StartRenewalRetries requires (past due with that failure, not
// cancelling, no tries yet) and on the subscription read. A claim left from an earlier attempt whose give-back was lost
// is moved to c.At. Reports whether it claimed: false means the row changed since it was read, and Mollie must not be
// asked.
func (c *Client) ClaimRenewalTakeover(ctx context.Context, claim RenewalTakeoverClaim) (bool, error) {
	if claim.SubscriptionID == "" {
		return false, fmt.Errorf("claim renewal takeover: no subscription given")
	}
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()
	return execAffectedOne(ctx, c.getDB(), "claim renewal takeover", `
		UPDATE organization_billing
		   SET renewal_takeover_at = $4, updated_at = NOW()
		 WHERE organization_id = $1
		   AND subscription_status = $5
		   AND payment_failed_at = $2
		   AND billing_subscription_id = $3
		   AND NOT COALESCE(cancel_at_period_end, FALSE)
		   AND renewal_retries = 0
		   AND renewal_retry_at IS NULL
		   AND renewal_retry_payment_id = ''`,
		claim.OrgID, claim.FailedAt, claim.SubscriptionID, claim.At, billingstate.StatusPastDue)
}

// ReleaseRenewalTakeover gives back a takeover claimed at at whose cancellation Mollie refused or did not answer: the
// subscription may still be live, so the team joins nothing and the next pass decides again. Only while the row holds
// that claim and the team holds no tries; reports whether it gave it back.
func (c *Client) ReleaseRenewalTakeover(ctx context.Context, orgID string, at time.Time) (bool, error) {
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()
	return execAffectedOne(ctx, c.getDB(), "release renewal takeover", `
		UPDATE organization_billing
		   SET renewal_takeover_at = NULL, updated_at = NOW()
		 WHERE organization_id = $1
		   AND renewal_takeover_at = $2
		   AND renewal_retries = 0
		   AND renewal_retry_at IS NULL
		   AND renewal_retry_payment_id = ''`,
		orgID, at)
}

// ListRenewalRetriesDue returns the teams whose billing pass should act on a renewal try by now (renewal_retry_at due: a
// scheduled try, a claimed try whose lease ran out, or a try at Mollie whose webhook has not settled it by its lease),
// oldest first, at most limit. Only past-due teams: every statement that ends a failure resets the tries with it.
func (c *Client) ListRenewalRetriesDue(ctx context.Context, now time.Time, limit int) ([]string, error) {
	ctx, cancel := withTimeout(ctx, MediumQueryTimeout)
	defer cancel()
	rows, err := c.getDB().QueryContext(ctx, `
		SELECT organization_id
		  FROM organization_billing
		 WHERE renewal_retry_at IS NOT NULL
		   AND renewal_retry_at <= $1
		   AND subscription_status = $2
		 ORDER BY renewal_retry_at, organization_id
		 LIMIT $3`, now, billingstate.StatusPastDue, limit)
	if err != nil {
		return nil, fmt.Errorf("list renewal retries due: %w", err)
	}
	defer rows.Close()
	return scanOrgIDs(rows)
}

// RenewalRetryClaim is the billing pass's claim on a team's next try, made BEFORE the payment is created at Mollie: the
// state the pass read, which the claim requires to be unchanged.
type RenewalRetryClaim struct {
	OrgID string
	// Retries is renewal_retries as read: the tries used before this one.
	Retries int
	// MaxRetries is how many tries a failure gets (billing.RenewalRetryLimit).
	MaxRetries int
	// Now is the claim's moment: the try must be due by then.
	Now time.Time
	// LeaseUntil is when the pass may act on this try again if it never names the try's payment (a crash between the
	// claim and the record).
	LeaseUntil time.Time
	// PayNowStaleBefore is when a Pay now claimed with no payment named stops holding the claim back
	// (billing.PayNowClaimLease before Now; migration 321). A Pay now whose payment is named always holds it. The zero
	// time lets no Pay now claim through at all.
	PayNowStaleBefore time.Time
}

// ClaimRenewalRetry counts the team's next try as made, leases it until c.LeaseUntil and opens the claim (claimed at
// c.Now), in one statement that only matches while the try is due, no try is at Mollie (renewal_retry_payment_id empty:
// a try whose webhook has not come by its lease is due too, and is read back, never tried over), no Pay now of the team
// is at Mollie or claimed inside its lease (migration 321), tries are left, and the team is past due with a failure
// recorded and not cancelling. Reports whether it claimed: false means another writer got there first, and nothing may
// be charged.
func (c *Client) ClaimRenewalRetry(ctx context.Context, claim RenewalRetryClaim) (bool, error) {
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()
	return execAffectedOne(ctx, c.getDB(), "claim renewal retry", `
		UPDATE organization_billing
		   SET renewal_retries = renewal_retries + 1,
		       renewal_retry_at = $3,
		       renewal_retry_payment_id = '',
		       renewal_retry_claimed_at = $2,
		       updated_at = NOW()
		 WHERE organization_id = $1
		   AND renewal_retry_at IS NOT NULL
		   AND renewal_retry_at <= $2
		   AND renewal_retry_payment_id = ''
		   AND renewal_retries = $4
		   AND renewal_retries < $5
		   AND subscription_status = $6
		   AND payment_failed_at IS NOT NULL
		   AND NOT COALESCE(cancel_at_period_end, FALSE)
		   AND pay_now_payment_id = ''
		   AND (pay_now_started_at IS NULL OR pay_now_started_at <= $7)`,
		claim.OrgID, claim.Now, claim.LeaseUntil, claim.Retries, claim.MaxRetries, billingstate.StatusPastDue, claim.PayNowStaleBefore)
}

// RecordRenewalRetryPayment records the Mollie payment of the try the billing pass just claimed (try n), which closes
// the claim. Its outcome comes from the payment webhook; renewal_retry_at keeps the claim's lease, after which the
// billing pass reads the payment back at Mollie if its webhook has not settled it (a webhook Mollie never delivered)
// rather than wait on it until day 14. Only while the row is still at that try with no payment named; reports whether
// it recorded.
func (c *Client) RecordRenewalRetryPayment(ctx context.Context, orgID string, retries int, paymentID string) (bool, error) {
	if paymentID == "" {
		return false, fmt.Errorf("record renewal retry payment: empty payment id")
	}
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()
	return execAffectedOne(ctx, c.getDB(), "record renewal retry payment", `
		UPDATE organization_billing
		   SET renewal_retry_payment_id = $3, renewal_retry_claimed_at = NULL, updated_at = NOW()
		 WHERE organization_id = $1
		   AND renewal_retries = $2
		   AND renewal_retry_payment_id = ''`, orgID, retries, paymentID)
}

// WaitOnRenewalRetryPayment sets when the billing pass reads a try at Mollie back again (renewal_retry_at = until): the
// try's webhook has not settled it by its lease and Mollie still holds it open (a direct debit takes days), so the pass
// looks again later. Only while the row is still at that try and names that payment; reports whether it moved.
func (c *Client) WaitOnRenewalRetryPayment(ctx context.Context, orgID string, retries int, paymentID string, until time.Time) (bool, error) {
	if paymentID == "" {
		return false, fmt.Errorf("wait on renewal retry payment: empty payment id")
	}
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()
	return execAffectedOne(ctx, c.getDB(), "wait on renewal retry payment", `
		UPDATE organization_billing
		   SET renewal_retry_at = $4, updated_at = NOW()
		 WHERE organization_id = $1
		   AND renewal_retries = $2
		   AND renewal_retry_payment_id = $3`, orgID, retries, paymentID, until)
}

// ReleaseRenewalRetry undoes a claim whose payment Mollie certainly did not create (it refused the request for a reason
// that says nothing of the team, such as a 401, 403 or 429): the try is not counted, the claim is closed, and the try is
// due again at dueAt. Only while the row is still at that claim (renewal_retries = retries, no payment named). Never for
// an answer that leaves the payment possible (a timeout, a 5xx): that claim is kept, its lease running.
func (c *Client) ReleaseRenewalRetry(ctx context.Context, orgID string, retries int, dueAt time.Time) (bool, error) {
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()
	return execAffectedOne(ctx, c.getDB(), "release renewal retry", `
		UPDATE organization_billing
		   SET renewal_retries = renewal_retries - 1, renewal_retry_at = $3, renewal_retry_claimed_at = NULL, updated_at = NOW()
		 WHERE organization_id = $1
		   AND renewal_retries = $2
		   AND renewal_retries > 0
		   AND renewal_retry_payment_id = ''
		   AND renewal_retry_at IS NOT NULL`, orgID, retries, dueAt)
}

// RenewalRetryNext schedules the next try after one that did not go through: its payment failed (the webhook), Mollie
// refused to create it, or no valid mandate was left to charge (the billing pass).
type RenewalRetryNext struct {
	OrgID string
	// Retries is renewal_retries as read: the tries used so far, the failed one's included.
	Retries int
	// PaymentID is the try that failed; "" when Mollie never named one.
	PaymentID string
	// DueAt is when the next try is due: a day after the failure.
	DueAt time.Time
	// ClaimPaymentID and ClaimEventType name the webhook claim completed in the same transaction ("" for none).
	ClaimPaymentID string
	ClaimEventType string
}

// ScheduleNextRenewalRetry records that the try a team waited on failed and schedules the next one, in one transaction
// with the webhook claim when one is named. Only while the team is past due and still at that try (renewal_retries =
// retries, waiting on that payment or on none); reports whether it scheduled. The claim is completed either way: a
// failure that no longer matches is processed by being left alone.
func (c *Client) ScheduleNextRenewalRetry(ctx context.Context, s RenewalRetryNext) (bool, error) {
	ctx, cancel := withTimeout(ctx, MediumQueryTimeout)
	defer cancel()
	var scheduled bool
	err := c.withTx(ctx, func(tx *sql.Tx) error {
		var err error
		scheduled, err = execAffectedOne(ctx, tx, "schedule next renewal retry", `
			UPDATE organization_billing
			   SET renewal_retry_at = $3, renewal_retry_payment_id = '', renewal_retry_claimed_at = NULL, updated_at = NOW()
			 WHERE organization_id = $1
			   AND renewal_retries = $2
			   AND renewal_retries > 0
			   AND (renewal_retry_payment_id = '' OR renewal_retry_payment_id = $4)
			   AND subscription_status = $5
			   AND payment_failed_at IS NOT NULL`,
			s.OrgID, s.Retries, s.DueAt, s.PaymentID, billingstate.StatusPastDue)
		if err != nil {
			return err
		}
		if s.ClaimPaymentID == "" {
			return nil
		}
		return completeWebhookEventTx(ctx, tx, s.ClaimPaymentID, s.ClaimEventType)
	})
	if err != nil {
		return false, err
	}
	return scheduled, nil
}

// RenewalRetryEnd ends a team's tries while it stays past due: its last try did not go through (given up), or the billing
// pass may not charge it any more (stopped).
type RenewalRetryEnd struct {
	OrgID string
	// Retries is renewal_retries as read.
	Retries int
	// PaymentID is the try that failed; "" when none was named.
	PaymentID string
	// MaxRetries is what renewal_retries is set to (billing.RenewalRetryLimit): no try left, so neither the reconciler
	// nor a later webhook lets the team join again before its failure ends.
	MaxRetries int
	// ClaimPaymentID and ClaimEventType name the webhook claim completed in the same transaction ("" for none).
	ClaimPaymentID string
	ClaimEventType string
	// Notify records the end of the tries for the retries-ended email (renewal_retries_ended_at, migration 331): every
	// ending but two, which tell nobody because nothing is over for the team: a team cancelling at the period's end (it
	// is leaving), and a subscription found live before a try (Mollie charges it).
	Notify bool
}

// EndRenewalRetries ends a team's tries: none left, none due, none waited on, in one transaction with the webhook claim
// when one is named. Only while the row is at the tries read (renewal_retries = retries, waiting on that payment or on
// none) with something still to end (a try due or in flight); reports whether it ended them, so an ending is counted
// once. The team's plan and failure are left as they are: the day-14 move to the free plan runs as before. With
// e.Notify it records when the tries ended (renewal_retries_ended_at), in the same statement and only when no end is
// recorded for the failure yet, so the moment the retries-ended email is keyed on never moves.
func (c *Client) EndRenewalRetries(ctx context.Context, e RenewalRetryEnd) (bool, error) {
	ctx, cancel := withTimeout(ctx, MediumQueryTimeout)
	defer cancel()
	var ended bool
	err := c.withTx(ctx, func(tx *sql.Tx) error {
		var err error
		ended, err = execAffectedOne(ctx, tx, "end renewal retries", `
			UPDATE organization_billing
			   SET renewal_retries = $4, renewal_retry_at = NULL, renewal_retry_payment_id = '', renewal_retry_claimed_at = NULL,
			       renewal_retries_ended_at = CASE WHEN $5 THEN COALESCE(renewal_retries_ended_at, NOW()) ELSE renewal_retries_ended_at END,
			       updated_at = NOW()
			 WHERE organization_id = $1
			   AND renewal_retries = $2
			   AND (renewal_retry_payment_id = '' OR renewal_retry_payment_id = $3)
			   AND (renewal_retry_at IS NOT NULL OR renewal_retry_payment_id <> '')`,
			e.OrgID, e.Retries, e.PaymentID, e.MaxRetries, e.Notify)
		if err != nil {
			return err
		}
		if e.ClaimPaymentID == "" {
			return nil
		}
		return completeWebhookEventTx(ctx, tx, e.ClaimPaymentID, e.ClaimEventType)
	})
	if err != nil {
		return false, err
	}
	return ended, nil
}

// ClearRenewalRetries resets a team's renewal tries to none: for state found on a row whose failure is over (not past
// due, or no failure recorded), which every statement that ends a failure should already have reset. A team that is
// past due with its failure recorded is left alone.
func (c *Client) ClearRenewalRetries(ctx context.Context, orgID string) error {
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()
	if _, err := c.getDB().ExecContext(ctx, `
		UPDATE organization_billing SET `+renewalRetryResetSet+` updated_at = NOW()
		 WHERE organization_id = $1
		   AND (subscription_status IS DISTINCT FROM $2 OR payment_failed_at IS NULL)`, orgID, billingstate.StatusPastDue); err != nil {
		return fmt.Errorf("clear renewal retries: %w", err)
	}
	return nil
}

// MarkRenewalRetriesOver records, once per failure, that no automatic try of a past-due team's failed renewal is left
// although Pulse never tried it: Mollie ended the subscription after retrying it itself, and the five days after the
// failure were over when the team could have joined (billing.StartRenewalRetries' DaysOver). The retries-ended email then
// goes as it does after Pulse's own tries (renewal_retries_ended_at, migration 331), worded for retries Pulse did not
// make. Only while the team is past due with that failure (failedAt, payment_failed_at as read), not cancelling, holds
// no tries (never joined, never skipped) and no end is recorded; reports whether it wrote.
func (c *Client) MarkRenewalRetriesOver(ctx context.Context, orgID string, failedAt time.Time) (bool, error) {
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()
	return execAffectedOne(ctx, c.getDB(), "mark renewal retries over", `
		UPDATE organization_billing
		   SET renewal_retries_ended_at = NOW(), updated_at = NOW()
		 WHERE organization_id = $1
		   AND subscription_status = $3
		   AND payment_failed_at = $2
		   AND NOT COALESCE(cancel_at_period_end, FALSE)
		   AND renewal_retries = 0
		   AND renewal_retry_at IS NULL
		   AND renewal_retry_payment_id = ''
		   AND renewal_retry_claimed_at IS NULL
		   AND renewal_retries_ended_at IS NULL`,
		orgID, failedAt, billingstate.StatusPastDue)
}

// ListRetriesEndedNotices returns the teams whose billing row records the end of a failed payment's automatic tries
// and no email for it yet (renewal_retries_ended_at with no renewal_retries_ended_notified_at, or upgrade_retries_ended_at
// for a dropped upgrade), oldest first, at most limit: the candidates of the retries-ended email
// (jobs.ProduceRetriesEndedNotices), which decides each on the row again.
func (c *Client) ListRetriesEndedNotices(ctx context.Context, limit int) ([]string, error) {
	ctx, cancel := withTimeout(ctx, MediumQueryTimeout)
	defer cancel()
	rows, err := c.getDB().QueryContext(ctx, `
		SELECT organization_id
		  FROM organization_billing
		 WHERE (renewal_retries_ended_at IS NOT NULL AND renewal_retries_ended_notified_at IS NULL)
		    OR upgrade_retries_ended_at IS NOT NULL
		 ORDER BY LEAST(COALESCE(renewal_retries_ended_at, 'infinity'), COALESCE(upgrade_retries_ended_at, 'infinity')), organization_id
		 LIMIT $1`, limit)
	if err != nil {
		return nil, fmt.Errorf("list retries-ended notices: %w", err)
	}
	defer rows.Close()
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, fmt.Errorf("list retries-ended notices: scan: %w", err)
		}
		ids = append(ids, id)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("list retries-ended notices: %w", err)
	}
	return ids, nil
}

// MarkRenewalRetriesEndedNotified records that the retries-ended email for the end read (at, renewal_retries_ended_at)
// was produced, so later passes leave it. Only while the row still holds that end and no email is recorded for it;
// reports whether it wrote.
func (c *Client) MarkRenewalRetriesEndedNotified(ctx context.Context, orgID string, at time.Time) (bool, error) {
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()
	return execAffectedOne(ctx, c.getDB(), "mark renewal retries ended notified", `
		UPDATE organization_billing
		   SET renewal_retries_ended_notified_at = NOW(), updated_at = NOW()
		 WHERE organization_id = $1
		   AND renewal_retries_ended_at = $2
		   AND renewal_retries_ended_notified_at IS NULL`, orgID, at)
}

// ClearUpgradeRetriesEnded forgets a dropped upgrade's end (upgrade_retries_ended_at and its amount) once its email was
// produced, or once it is too old to send (jobs.ProduceRetriesEndedNotices). Only while the row still holds the end read
// (at); reports whether it cleared.
func (c *Client) ClearUpgradeRetriesEnded(ctx context.Context, orgID string, at time.Time) (bool, error) {
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()
	return execAffectedOne(ctx, c.getDB(), "clear upgrade retries ended", `
		UPDATE organization_billing
		   SET upgrade_retries_ended_at = NULL, upgrade_retries_ended_amount_cents = NULL, updated_at = NOW()
		 WHERE organization_id = $1
		   AND upgrade_retries_ended_at = $2`, orgID, at)
}
