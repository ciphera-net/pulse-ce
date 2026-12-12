//go:build !community

package database

import (
	"context"
	"database/sql"
	"fmt"
	"time"
)

// The card behind a subscription's mandate, for the email that says it expires before the next charge (iris type
// billing_card_expiring, copy round 8 N4; plan an internal note). The
// billing pass reads each active subscription's mandate at Mollie at most once a day (ListCardExpiryChecksDue,
// RecordCardExpiry); a new mandate clears what was read (updateBillingMandateIDTx), so a new card stops the emails at
// once. Only the card's last valid day is stored (migration 259): no number, brand or holder.

// CardExpiryCheck is a subscription whose mandate the billing pass reads next.
type CardExpiryCheck struct {
	OrganizationID string
	CustomerID     string
	MandateID      string
}

// ListCardExpiryChecksDue returns, never-read first then oldest read first, at most limit subscriptions whose
// mandate was not read since checkedBefore: a Mollie subscription that will renew (active, not cancelled at period
// end, as GetRenewal reads it) with a customer and a mandate. Anything else has no next charge for a card to miss.
func (c *Client) ListCardExpiryChecksDue(ctx context.Context, checkedBefore time.Time, limit int) ([]CardExpiryCheck, error) {
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()
	rows, err := c.getDB().QueryContext(ctx, `
		SELECT organization_id, billing_customer_id, billing_mandate_id
		  FROM organization_billing
		 WHERE subscription_status = 'active'
		   AND NOT cancel_at_period_end
		   AND COALESCE(billing_subscription_id, '') <> ''
		   AND COALESCE(billing_customer_id, '') <> ''
		   AND COALESCE(billing_mandate_id, '') <> ''
		   AND (card_expiry_checked_at IS NULL OR card_expiry_checked_at < $1)
		 ORDER BY card_expiry_checked_at NULLS FIRST, organization_id
		 LIMIT $2`, checkedBefore, limit)
	if err != nil {
		return nil, fmt.Errorf("list card expiry checks due: %w", err)
	}
	defer rows.Close()
	var out []CardExpiryCheck
	for rows.Next() {
		var ce CardExpiryCheck
		if err := rows.Scan(&ce.OrganizationID, &ce.CustomerID, &ce.MandateID); err != nil {
			return nil, fmt.Errorf("list card expiry checks due: scan: %w", err)
		}
		out = append(out, ce)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("list card expiry checks due: %w", err)
	}
	return out, nil
}

// RecordCardExpiry stores what a read of mandateID found: the card's last valid day (nil for a mandate that is not a
// card) and when it was read. It writes only while mandateID is still the workspace's mandate, and reports whether it
// did: a mandate replaced between the read and the write has had both columns cleared, and the next pass reads the new
// one.
func (c *Client) RecordCardExpiry(ctx context.Context, orgID, mandateID string, expiresOn *time.Time, checkedAt time.Time) (bool, error) {
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()
	var day any
	if expiresOn != nil {
		day = expiresOn.Format(time.DateOnly)
	}
	res, err := c.getDB().ExecContext(ctx, `
		UPDATE organization_billing SET card_expires_on = $3::date, card_expiry_checked_at = $4
		 WHERE organization_id = $1 AND billing_mandate_id = $2`, orgID, mandateID, day, checkedAt)
	if err != nil {
		return false, fmt.Errorf("record card expiry: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return false, fmt.Errorf("record card expiry: %w", err)
	}
	return n > 0, nil
}

// CardExpiring is a subscription that will renew on NextChargeOn with a card that is valid only until CardExpiresOn,
// a day before it: the charge would fail unless a new card is added first. MandateID is the mandate the card was read
// from: a replacement card that runs out in the same month is another mandate, so another pair of emails.
type CardExpiring struct {
	OrganizationID string
	MandateID      string
	CardExpiresOn  time.Time // a civil day, UTC midnight
	NextChargeOn   time.Time // a civil day, UTC midnight
}

// GetCardExpiring returns the workspace's card that expires before its next charge, nil when it has none: no card
// read, a card valid on the charge day, or no charge to come (GetRenewal's definition of a renewal).
func (c *Client) GetCardExpiring(ctx context.Context, orgID string) (*CardExpiring, error) {
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()
	if err := c.workspaceExists(ctx, orgID); err != nil {
		return nil, err
	}
	ce := CardExpiring{OrganizationID: orgID}
	err := c.getDB().QueryRowContext(ctx, `
		SELECT billing_mandate_id, card_expires_on, next_charge_on
		  FROM organization_billing
		 WHERE organization_id = $1
		   AND COALESCE(billing_mandate_id, '') <> ''
		   AND card_expires_on IS NOT NULL
		   AND next_charge_on IS NOT NULL
		   AND card_expires_on < next_charge_on
		   AND COALESCE(billing_subscription_id, '') <> ''
		   AND subscription_status = 'active'
		   AND NOT cancel_at_period_end`, orgID).
		Scan(&ce.MandateID, &ce.CardExpiresOn, &ce.NextChargeOn)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("get card expiring: %w", err)
	}
	ce.CardExpiresOn, ce.NextChargeOn = civilDay(ce.CardExpiresOn), civilDay(ce.NextChargeOn)
	return &ce, nil
}
