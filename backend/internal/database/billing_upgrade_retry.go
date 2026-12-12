//go:build !community

package database

import (
	"context"
	"database/sql"
	"fmt"
	"time"

	"github.com/ciphera/pulse-backend/internal/billingstate"
)

// The retries of a failed upgrade charge (migration 301). An upgrade charges its prorated amount as a one-off payment
// on the team's mandate, and Mollie retries only the charges of its own subscriptions, so the billing pass retries the
// charge itself (internal/jobs/billing_upgrade_retry.go) and the payment webhook schedules each retry when a charge
// fails (api handlePaymentFailure). The state lives on the billing row beside the pending change it belongs to:
// upgrade_retries, upgrade_retry_at and upgrade_payment_id (see OrganizationBilling). "No payment named" is NULL since
// migration 329, which refuses '' (the sentinel migration 301 began with): every write of "none" writes NULL, and every
// condition asks `upgrade_payment_id IS NULL`.
//
// Every write below is a compare-and-set on the state its caller read under the team's billing lock, so a writer that
// changed the row in between (a cancel, a new plan change, a second billing pass) makes it a no-op that reports false,
// never a write over a change it did not see.

// ListUpgradeRetriesDue returns the teams whose billing pass should act on an upgrade retry by now (upgrade_retry_at
// due: a scheduled retry, or a claimed retry whose lease ran out), oldest first, at most limit. A past-due team is left
// out: it is never charged while its renewal is unpaid, and its retry stays due until it pays (or its plan ends, which
// clears the pending change and the retry with it).
func (c *Client) ListUpgradeRetriesDue(ctx context.Context, now time.Time, limit int) ([]string, error) {
	ctx, cancel := withTimeout(ctx, MediumQueryTimeout)
	defer cancel()
	rows, err := c.getDB().QueryContext(ctx, `
		SELECT organization_id
		  FROM organization_billing
		 WHERE upgrade_retry_at IS NOT NULL
		   AND upgrade_retry_at <= $1
		   AND subscription_status IS DISTINCT FROM $2
		 ORDER BY upgrade_retry_at, organization_id
		 LIMIT $3`, now, billingstate.StatusPastDue, limit)
	if err != nil {
		return nil, fmt.Errorf("list upgrade retries due: %w", err)
	}
	defer rows.Close()
	return scanOrgIDs(rows)
}

// RecordUpgradePayment records the Mollie payment a pending upgrade now waits on: the first charge (retries 0, from the
// plan change) or the retry the billing pass just claimed (retries n). Its outcome then comes from the payment
// webhook, so nothing is due meanwhile (upgrade_retry_at NULL). Only while the row is still at that charge with no
// payment named yet; reports whether it recorded.
func (c *Client) RecordUpgradePayment(ctx context.Context, orgID string, retries int, paymentID string) (bool, error) {
	if paymentID == "" {
		return false, fmt.Errorf("record upgrade payment: empty payment id")
	}
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()
	return execAffectedOne(ctx, c.getDB(), "record upgrade payment", `
		UPDATE organization_billing
		   SET upgrade_payment_id = $3, upgrade_retry_at = NULL, updated_at = NOW()
		 WHERE organization_id = $1
		   AND upgrade_retries = $2
		   AND upgrade_payment_id IS NULL
		   AND COALESCE(pending_plan_id, '') <> ''`, orgID, retries, paymentID)
}

// UpgradeRetryClaim is the billing pass's claim on the next retry of a team's pending upgrade, made BEFORE the charge
// is created at Mollie: the state the pass read and priced, which the claim requires to be unchanged.
type UpgradeRetryClaim struct {
	OrgID string
	// Retries is upgrade_retries as read: the retries made before this one.
	Retries int
	// MaxRetries is how many retries an upgrade gets (billing.UpgradeRetryLimit).
	MaxRetries int
	// The pending change the retry charges for.
	PendingPlanID   string
	PendingLimit    int64
	PendingInterval string
	// Now is the claim's moment: the retry must be due by then.
	Now time.Time
	// LeaseUntil is when the pass may act on this retry again if it never names the charge's payment (a crash between
	// the claim and the record).
	LeaseUntil time.Time
}

// ClaimUpgradeRetry counts the next retry of a team's pending upgrade as made and leases it until c.LeaseUntil, in one
// statement that only matches while the retry is due, has retries left, the pending change is still the one priced,
// and the team is active, not cancelling and has a mandate. Reports whether it claimed: false means another writer got
// there first, and nothing may be charged.
func (c *Client) ClaimUpgradeRetry(ctx context.Context, claim UpgradeRetryClaim) (bool, error) {
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()
	return execAffectedOne(ctx, c.getDB(), "claim upgrade retry", `
		UPDATE organization_billing
		   SET upgrade_retries = upgrade_retries + 1,
		       upgrade_retry_at = $3,
		       upgrade_payment_id = NULL,
		       updated_at = NOW()
		 WHERE organization_id = $1
		   AND upgrade_retry_at IS NOT NULL
		   AND upgrade_retry_at <= $2
		   AND upgrade_retries = $4
		   AND upgrade_retries < $5
		   AND pending_plan_id = $6
		   AND pending_limit = $7
		   AND pending_interval = $8
		   AND subscription_status = $9
		   AND NOT COALESCE(cancel_at_period_end, FALSE)
		   AND COALESCE(billing_mandate_id, '') <> ''`,
		claim.OrgID, claim.Now, claim.LeaseUntil, claim.Retries, claim.MaxRetries,
		claim.PendingPlanID, claim.PendingLimit, claim.PendingInterval, billingstate.StatusActive)
}

// ReleaseUpgradeRetry undoes a claim whose charge was not created (Mollie could not be reached, or it already holds a
// charge for the upgrade): the retry is not counted, and it is due again at dueAt. Only while the row is still at that
// claim (upgrade_retries = retries, no payment named).
func (c *Client) ReleaseUpgradeRetry(ctx context.Context, orgID string, retries int, dueAt time.Time) (bool, error) {
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()
	return execAffectedOne(ctx, c.getDB(), "release upgrade retry", `
		UPDATE organization_billing
		   SET upgrade_retries = upgrade_retries - 1, upgrade_retry_at = $3, updated_at = NOW()
		 WHERE organization_id = $1
		   AND upgrade_retries = $2
		   AND upgrade_retries > 0
		   AND upgrade_payment_id IS NULL
		   AND upgrade_retry_at IS NOT NULL`, orgID, retries, dueAt)
}

// UpgradeRetrySchedule schedules the next retry of a pending upgrade whose charge failed.
type UpgradeRetrySchedule struct {
	OrgID string
	// Retries is upgrade_retries as read: the retries made so far, the failed charge's included.
	Retries int
	// PaymentID is the charge that failed; "" when Mollie never named one (it refused to create it).
	PaymentID string
	// DueAt is when the next retry is due: a day after the failure.
	DueAt time.Time
	// ClaimPaymentID and ClaimEventType name the webhook claim completed in the same transaction ("" for none).
	ClaimPaymentID string
	ClaimEventType string
	// FailedAmountCents is what the failed charge asked for (upgrade_failed_amount_cents, migration 331), kept so the
	// retries-ended email can name it whichever step drops the upgrade later; 0 keeps the amount recorded before.
	FailedAmountCents int64
}

// ScheduleUpgradeRetry records that the charge a pending upgrade waited on failed and schedules the next retry, in one
// transaction with the webhook claim when one is named. Only while the upgrade still waits on that charge (or on a
// charge Mollie never named); reports whether it scheduled. The claim is completed either way: a failure that no longer
// matches is processed by being left alone.
func (c *Client) ScheduleUpgradeRetry(ctx context.Context, s UpgradeRetrySchedule) (bool, error) {
	ctx, cancel := withTimeout(ctx, MediumQueryTimeout)
	defer cancel()
	var scheduled bool
	err := c.withTx(ctx, func(tx *sql.Tx) error {
		var err error
		scheduled, err = execAffectedOne(ctx, tx, "schedule upgrade retry", `
			UPDATE organization_billing
			   SET upgrade_retry_at = $3, upgrade_payment_id = NULL,
			       upgrade_failed_amount_cents = COALESCE(NULLIF($5::bigint, 0), upgrade_failed_amount_cents), updated_at = NOW()
			 WHERE organization_id = $1
			   AND upgrade_retries = $2
			   AND COALESCE(pending_plan_id, '') <> ''
			   AND (upgrade_payment_id IS NULL OR upgrade_payment_id = $4)`,
			s.OrgID, s.Retries, s.DueAt, s.PaymentID, s.FailedAmountCents)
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

// UpgradeDrop names the pending upgrade the billing pass drops (the change as read), and whether its team is told.
type UpgradeDrop struct {
	OrgID    string
	PlanID   string
	Limit    int64
	Interval string
	// Notify records the drop for the retries-ended email (upgrade_retries_ended_at, migration 331): an upgrade dropped
	// after its retries (its last retry refused, no retry left, no mandate, the period ended). Not for a team that is
	// cancelling or no longer active, whose own messages cover it, nor for a change with no price or nothing due.
	Notify bool
	// AmountCents is what the dropped upgrade's tries asked for, when the caller knows it (the last retry Mollie
	// refused); 0 names the last failed charge's amount the row kept (upgrade_failed_amount_cents).
	AmountCents int64
}

// DropPendingUpgrade ends a pending upgrade the billing pass can no longer charge (its period ended, nothing is due any
// more, the team ended its plan or has no mandate, or its last retry was refused): the pending change and its retry
// state are cleared together, as a failed upgrade charge always cleared them; the current plan stays. Only while the
// pending change is still the one named; reports whether it dropped. With d.Notify the same statement records the drop
// and the amount for the retries-ended email (the right-hand side reads the row before the SET, so the kept amount is
// copied before the retry state is reset).
func (c *Client) DropPendingUpgrade(ctx context.Context, d UpgradeDrop) (bool, error) {
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()
	return execAffectedOne(ctx, c.getDB(), "drop pending upgrade", `
		UPDATE organization_billing
		   SET `+clearPendingChangeSet+`
		       upgrade_retries_ended_at = CASE WHEN $5 THEN NOW() ELSE upgrade_retries_ended_at END,
		       upgrade_retries_ended_amount_cents = CASE WHEN $5 THEN COALESCE(NULLIF($6::bigint, 0), upgrade_failed_amount_cents)
		                                                 ELSE upgrade_retries_ended_amount_cents END,
		       updated_at = NOW()
		 WHERE organization_id = $1
		   AND pending_plan_id = $2
		   AND pending_limit = $3
		   AND pending_interval = $4`, d.OrgID, d.PlanID, d.Limit, d.Interval, d.Notify, d.AmountCents)
}

// ClearUpgradeRetry resets a team's upgrade retry state and leaves its pending change as it is: for retry state found
// on a row whose pending change is not an upgrade waiting on its payment, which nothing should ever write.
func (c *Client) ClearUpgradeRetry(ctx context.Context, orgID string) error {
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()
	if _, err := c.getDB().ExecContext(ctx, `
		UPDATE organization_billing SET `+upgradeRetryResetSet+` updated_at = NOW()
		 WHERE organization_id = $1`, orgID); err != nil {
		return fmt.Errorf("clear upgrade retry: %w", err)
	}
	return nil
}

// execAffectedOne runs a single-row compare-and-set and reports whether it matched.
func execAffectedOne(ctx context.Context, q dbtx, what, stmt string, args ...interface{}) (bool, error) {
	res, err := q.ExecContext(ctx, stmt, args...)
	if err != nil {
		return false, fmt.Errorf("%s: %w", what, err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return false, fmt.Errorf("%s: rows affected: %w", what, err)
	}
	return n == 1, nil
}
