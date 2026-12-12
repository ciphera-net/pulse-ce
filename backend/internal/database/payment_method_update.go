//go:build !community

package database

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"github.com/ciphera/pulse-backend/internal/billingstate"
)

// PaymentMethodUpdate is the payment method update a team started last ("Update payment method" on the Billing page,
// UpdatePaymentMethodHandler), kept so the page can ask what became of it when Mollie sends the person back
// (migration 257).
type PaymentMethodUpdate struct {
	// PaymentID is the Mollie payment of the update's checkout: a €0 check, or a past-due team's open amount.
	PaymentID string
	StartedAt time.Time
	// Stored is true once the webhook stored the new payment method: the payment's mandate_update or dunning_cure
	// event is done in the claim ledger (billing_webhook_events), which the webhook marks in the same transaction as
	// it stores the mandate (ApplyMandateUpdate, ApplyDunningCure).
	Stored bool
	// Outcome is what the checkout did when it also paid the team's open amount (migration 331, written by
	// ApplyDunningCure in the transaction that books it): PaymentMethodUpdateRestored or PaymentMethodUpdateNotRestored.
	// "" for a plain card change, and for an update whose payment is not booked yet.
	Outcome string
}

// The outcomes ApplyDunningCure records for a card change's checkout that paid the open amount
// (payment_method_update_outcome).
const (
	// PaymentMethodUpdateRestored: the open amount was paid and the plan came back (the team was cured).
	PaymentMethodUpdateRestored = "restored"
	// PaymentMethodUpdateNotRestored: the open amount was paid and nothing was restored (the team was no longer past due,
	// or is cancelling); ops is alerted.
	PaymentMethodUpdateNotRestored = "not_restored"
)

// ErrNoBillingRow is RecordPaymentMethodUpdate's answer for a team with no organization_billing row.
var ErrNoBillingRow = errors.New("the team has no billing row")

// RecordPaymentMethodUpdate records paymentID as the team's latest payment method update, replacing the one before and
// forgetting what that one did (payment_method_update_outcome).
// A team with no billing row is ErrNoBillingRow: UpdatePaymentMethodHandler starts a checkout only for a team that has
// one, with a billing customer.
func (c *Client) RecordPaymentMethodUpdate(ctx context.Context, orgID, paymentID string) error {
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()
	res, err := c.getDB().ExecContext(ctx, `
		UPDATE organization_billing
		   SET payment_method_update_payment_id = $2, payment_method_update_started_at = NOW(),
		       payment_method_update_outcome = NULL
		 WHERE organization_id = $1`, orgID, paymentID)
	if err != nil {
		return fmt.Errorf("record payment method update: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("record payment method update: rows affected: %w", err)
	}
	if n == 0 {
		return ErrNoBillingRow
	}
	return nil
}

// GetPaymentMethodUpdate returns the team's latest payment method update, or nil when none is recorded: the team has
// started none since migration 257, or has no billing row.
func (c *Client) GetPaymentMethodUpdate(ctx context.Context, orgID string) (*PaymentMethodUpdate, error) {
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()
	var u PaymentMethodUpdate
	err := c.getDB().QueryRowContext(ctx, `
		SELECT b.payment_method_update_payment_id, b.payment_method_update_started_at,
		       EXISTS (SELECT 1 FROM billing_webhook_events e
		                WHERE e.payment_id = b.payment_method_update_payment_id
		                  AND e.event_type IN ($2, $3) AND e.status = 'done'),
		       COALESCE(b.payment_method_update_outcome, '')
		  FROM organization_billing b
		 WHERE b.organization_id = $1 AND b.payment_method_update_payment_id IS NOT NULL`,
		orgID, billingstate.EventMandateUpdate, billingstate.EventDunningCure,
	).Scan(&u.PaymentID, &u.StartedAt, &u.Stored, &u.Outcome)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("get payment method update: %w", err)
	}
	return &u, nil
}
