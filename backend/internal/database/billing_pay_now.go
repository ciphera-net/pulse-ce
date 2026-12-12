//go:build !community

package database

import (
	"context"
	"fmt"
	"time"

	"github.com/ciphera/pulse-backend/internal/billingstate"
)

// The open amount and "Pay now" (migration 321, ruling R164). A past-due team's owner pays the open amount in one click
// (POST /api/billing/pay-now): a one-off payment on the team's saved payment method, claimed on the billing row under
// the team's billing lock before Mollie is asked to create it. The state sits beside payment_failed_at, the failure it
// belongs to: open_amount_cents and open_amount_currency (what the failed renewal tried to take, for the Billing page),
// pay_now_payment_id and pay_now_started_at (see OrganizationBilling), and, since migration 322,
// mollie_retry_payment_id (Mollie's own retry of the failed renewal, while it holds one). Every statement that ends the
// failure resets all five (renewalRetryResetSet).
//
// Every write below is a compare-and-set on the state its caller read, as the renewal tries' are (billing_renewal_retry.go),
// so a writer that changed the row in between (a paid open amount, a cancel, the move to the free plan, a second click,
// the billing pass) makes it a no-op that reports false, never a write over a change it did not see.

// SetOpenAmountIfUnknown records a past-due team's open amount (what its failed renewal tried to take, VAT included)
// while none is known for its failure: the payment webhook from the failed renewal's amount when it records the failure,
// the reconciler from the amount the team's Mollie subscription states for a team already past due when the amount was
// first stored. Reports whether it recorded; false means an amount is known already, or the team is not past due with a
// failure recorded.
func (c *Client) SetOpenAmountIfUnknown(ctx context.Context, orgID string, cents int64, currency string) (bool, error) {
	if cents <= 0 || currency == "" {
		return false, fmt.Errorf("set open amount: no amount (%d %q)", cents, currency)
	}
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()
	return execAffectedOne(ctx, c.getDB(), "set open amount", `
		UPDATE organization_billing
		   SET open_amount_cents = $2, open_amount_currency = $3, updated_at = NOW()
		 WHERE organization_id = $1
		   AND subscription_status = $4
		   AND payment_failed_at IS NOT NULL
		   AND open_amount_cents IS NULL`,
		orgID, cents, currency, billingstate.StatusPastDue)
}

// RefreshOpenAmount records the open amount a Pay now read at Mollie for the failure it read (failedAt,
// payment_failed_at as read), when the stored one says otherwise: the Billing page then shows what a Pay now asks for.
// Only while the team is still past due with that failure. Reports whether it changed the row.
func (c *Client) RefreshOpenAmount(ctx context.Context, orgID string, failedAt time.Time, cents int64, currency string) (bool, error) {
	if cents <= 0 || currency == "" {
		return false, fmt.Errorf("refresh open amount: no amount (%d %q)", cents, currency)
	}
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()
	return execAffectedOne(ctx, c.getDB(), "refresh open amount", `
		UPDATE organization_billing
		   SET open_amount_cents = $3, open_amount_currency = $4, updated_at = NOW()
		 WHERE organization_id = $1
		   AND subscription_status = $5
		   AND payment_failed_at = $2
		   AND (open_amount_cents IS DISTINCT FROM $3 OR open_amount_currency <> $4)`,
		orgID, failedAt, cents, currency, billingstate.StatusPastDue)
}

// PayNowClaim is a Pay now's claim on the team's open amount, made BEFORE Mollie is asked to create the payment: the
// state the route read under the team's billing lock, which the claim requires to be unchanged.
type PayNowClaim struct {
	OrgID string
	// FailedAt is payment_failed_at as read: the failure the Pay now pays.
	FailedAt time.Time
	// Now is the claim's moment, stored as pay_now_started_at. Pass it at microsecond precision (what Postgres keeps),
	// as RecordPayNowPayment and ReleasePayNow name the claim by it.
	Now time.Time
	// StaleBefore is when an earlier Pay now claimed with no payment named stops holding a new one back
	// (billing.PayNowClaimLease before Now).
	StaleBefore time.Time
}

// ClaimPayNow claims the team's open amount for a Pay now (pay_now_started_at = c.Now, no payment named yet), in one
// statement that only matches while the team is past due with the failure read, not cancelling, holds no Pay now at
// Mollie or claimed inside its lease, and no try of the failed renewal at Mollie or claimed. Reports whether it claimed:
// false means another writer got there first (a second click, the billing pass, the end of the failure), and nothing may
// be charged.
func (c *Client) ClaimPayNow(ctx context.Context, claim PayNowClaim) (bool, error) {
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()
	return execAffectedOne(ctx, c.getDB(), "claim pay now", `
		UPDATE organization_billing
		   SET pay_now_started_at = $3, pay_now_payment_id = '', updated_at = NOW()
		 WHERE organization_id = $1
		   AND subscription_status = $5
		   AND payment_failed_at = $2
		   AND NOT COALESCE(cancel_at_period_end, FALSE)
		   AND pay_now_payment_id = ''
		   AND (pay_now_started_at IS NULL OR pay_now_started_at <= $4)
		   AND renewal_retry_payment_id = ''
		   AND renewal_retry_claimed_at IS NULL`,
		claim.OrgID, claim.FailedAt, claim.Now, claim.StaleBefore, billingstate.StatusPastDue)
}

// RecordPayNowPayment names the Mollie payment of the Pay now claimed at startedAt. Only while the row is still at that
// claim with no payment named; reports whether it recorded.
func (c *Client) RecordPayNowPayment(ctx context.Context, orgID string, startedAt time.Time, paymentID string) (bool, error) {
	if paymentID == "" {
		return false, fmt.Errorf("record pay now payment: empty payment id")
	}
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()
	return execAffectedOne(ctx, c.getDB(), "record pay now payment", `
		UPDATE organization_billing
		   SET pay_now_payment_id = $3, updated_at = NOW()
		 WHERE organization_id = $1
		   AND pay_now_started_at = $2
		   AND pay_now_payment_id = ''`, orgID, startedAt, paymentID)
}

// ReleasePayNow gives back the claim of a Pay now whose payment Mollie certainly did not create (it refused the request:
// a mandate or an amount it will not charge, a key it does not take). Only while the row is still at that claim with no
// payment named. Never for an answer that leaves the payment possible (a timeout, a 5xx): that claim is kept for its
// lease (billing.PayNowClaimLease).
func (c *Client) ReleasePayNow(ctx context.Context, orgID string, startedAt time.Time) (bool, error) {
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()
	return execAffectedOne(ctx, c.getDB(), "release pay now", `
		UPDATE organization_billing
		   SET pay_now_started_at = NULL, updated_at = NOW()
		 WHERE organization_id = $1
		   AND pay_now_started_at = $2
		   AND pay_now_payment_id = ''`, orgID, startedAt)
}

// EndPayNow forgets the team's Pay now whose payment did not go through (failed, expired or canceled at Mollie): the
// payment webhook, the route's own wait or the billing pass's read-back, whichever reads it first. Only while the row
// still names that payment; reports whether it changed the row, so a second reader changes nothing.
func (c *Client) EndPayNow(ctx context.Context, orgID, paymentID string) (bool, error) {
	if paymentID == "" {
		return false, fmt.Errorf("end pay now: empty payment id")
	}
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()
	return execAffectedOne(ctx, c.getDB(), "end pay now", `
		UPDATE organization_billing
		   SET pay_now_payment_id = '', pay_now_started_at = NULL, updated_at = NOW()
		 WHERE organization_id = $1
		   AND pay_now_payment_id = $2`, orgID, paymentID)
}

// RecordMollieRetryPayment records paymentID as the payment of the team's subscription that Mollie holds for its failed
// renewal (mollie_retry_payment_id, migration 322): Mollie's own retry, in progress or paid and not booked yet, which a
// Pay now found, or the reconciler. Only while the team is still past due with the failure read (failedAt,
// payment_failed_at as read), so a failure that ended meanwhile is never given one. Reports whether it changed the row:
// false when it already names paymentID, or the team is no longer at that failure.
func (c *Client) RecordMollieRetryPayment(ctx context.Context, orgID string, failedAt time.Time, paymentID string) (bool, error) {
	if paymentID == "" {
		return false, fmt.Errorf("record mollie retry payment: empty payment id")
	}
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()
	return execAffectedOne(ctx, c.getDB(), "record mollie retry payment", `
		UPDATE organization_billing
		   SET mollie_retry_payment_id = $3, updated_at = NOW()
		 WHERE organization_id = $1
		   AND subscription_status = $4
		   AND payment_failed_at = $2
		   AND mollie_retry_payment_id <> $3`,
		orgID, failedAt, paymentID, billingstate.StatusPastDue)
}

// EndMollieRetryPayment forgets the payment the team's row records as Mollie's own retry of its failed renewal, once it
// is no longer held at Mollie: the payment webhook when it is canceled (a failed or expired one is forgotten by
// ApplyPaymentFailure, with its claim), and the reconciler when Mollie's list no longer holds it. Only while the row
// still names paymentID, so a second reader, or a newer retry recorded meanwhile, changes nothing. Reports whether it
// changed the row.
func (c *Client) EndMollieRetryPayment(ctx context.Context, orgID, paymentID string) (bool, error) {
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()
	return endMollieRetryPaymentTx(ctx, c.getDB(), orgID, paymentID)
}

// endMollieRetryPaymentTx is EndMollieRetryPayment on q, a transaction's or the pool's.
func endMollieRetryPaymentTx(ctx context.Context, q dbtx, orgID, paymentID string) (bool, error) {
	if paymentID == "" {
		return false, fmt.Errorf("end mollie retry payment: empty payment id")
	}
	return execAffectedOne(ctx, q, "end mollie retry payment", `
		UPDATE organization_billing
		   SET mollie_retry_payment_id = '', updated_at = NOW()
		 WHERE organization_id = $1
		   AND mollie_retry_payment_id = $2`, orgID, paymentID)
}

// PayNowToReadBack is a team whose Pay now's payment is named on its row: the billing pass reads it back at Mollie when
// its webhook has not settled it.
type PayNowToReadBack struct {
	OrgID     string
	PaymentID string
}

// ListPayNowsToReadBack returns the teams whose Pay now's payment was claimed at or before startedBefore and is still
// named on the row (its webhook has not settled it), oldest first, at most limit.
func (c *Client) ListPayNowsToReadBack(ctx context.Context, startedBefore time.Time, limit int) ([]PayNowToReadBack, error) {
	ctx, cancel := withTimeout(ctx, MediumQueryTimeout)
	defer cancel()
	rows, err := c.getDB().QueryContext(ctx, `
		SELECT organization_id, pay_now_payment_id
		  FROM organization_billing
		 WHERE pay_now_payment_id <> ''
		   AND pay_now_started_at <= $1
		 ORDER BY pay_now_started_at, organization_id
		 LIMIT $2`, startedBefore, limit)
	if err != nil {
		return nil, fmt.Errorf("list pay nows to read back: %w", err)
	}
	defer rows.Close()
	var out []PayNowToReadBack
	for rows.Next() {
		var p PayNowToReadBack
		if err := rows.Scan(&p.OrgID, &p.PaymentID); err != nil {
			return nil, fmt.Errorf("list pay nows to read back: scan: %w", err)
		}
		out = append(out, p)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("list pay nows to read back: %w", err)
	}
	return out, nil
}
