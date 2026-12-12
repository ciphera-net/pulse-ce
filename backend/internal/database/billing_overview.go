//go:build !community

package database

import (
	"context"
	"database/sql"
	"fmt"
	"time"

	"github.com/ciphera/pulse-backend/internal/billingstate"
)

// The reads behind the operator's billing view (Warden's Billing page, GET /internal/admin/billing, 30-11-2026; package
// billingoverview decides everything from them). Read-only, and never an address. The VAT number is read only to
// decide which VAT case a team's price falls in, and is not part of any answer.

// BillingOverviewRow is one organization_billing row as the billing view reads it: the plan, its size and interval,
// the subscription's state and schedule, a grant's end and its notice, a cancellation, a pending plan change, the last
// failed payment, and the two fields a price's VAT case is decided from.
type BillingOverviewRow struct {
	OrganizationID     string
	PlanID             string
	BillingInterval    string
	PageviewLimit      int64
	SubscriptionStatus string
	// SubscriptionID is the Mollie subscription id: what tells a paid subscription from a grant
	// (billing.ResolveEntitlement). The view reads only whether it is empty.
	SubscriptionID    string
	NextChargeOn      billingstate.ChargeDate
	GrantExpiresOn    billingstate.ChargeDate
	GrantEndNoticeFor billingstate.ChargeDate
	CancelAtPeriodEnd bool
	CancelEffectiveAt *time.Time
	PendingPlanID     string
	PendingLimit      int64
	PendingInterval   string
	PaymentFailedAt   *time.Time
	LastPaymentAt     *time.Time
	BillingCountry    string
	VatID             string
	// AgreedRenewalPriceCents is the renewal price (with Belgian VAT) of the offer the subscription was created at, 0
	// at the price list (migration 286).
	AgreedRenewalPriceCents int64
}

// ListBillingOverviewRows reads every organization_billing row once. A team with no billing row is on the free plan
// and has nothing for the billing view to show.
func (c *Client) ListBillingOverviewRows(ctx context.Context) ([]BillingOverviewRow, error) {
	ctx, cancel := withTimeout(ctx, MediumQueryTimeout)
	defer cancel()
	rows, err := c.getDB().QueryContext(ctx, `
		SELECT organization_id::text, COALESCE(plan_id, ''), COALESCE(billing_interval, ''), COALESCE(pageview_limit, 0),
		       COALESCE(subscription_status, ''), COALESCE(billing_subscription_id, ''),
		       next_charge_on, grant_expires_on, grant_end_notice_for,
		       COALESCE(cancel_at_period_end, FALSE), cancel_effective_at,
		       COALESCE(pending_plan_id, ''), COALESCE(pending_limit, 0), COALESCE(pending_interval, ''),
		       payment_failed_at, last_payment_at, COALESCE(billing_country, ''), COALESCE(vat_id, ''),
		       COALESCE((SELECT renewal_price_cents FROM billing_offers WHERE id = organization_billing.agreed_offer_id), 0)
		  FROM organization_billing
		 ORDER BY organization_id`)
	if err != nil {
		return nil, fmt.Errorf("list billing overview rows: %w", err)
	}
	defer rows.Close()
	var out []BillingOverviewRow
	for rows.Next() {
		var r BillingOverviewRow
		var cancelAt, failedAt, lastPaid sql.NullTime
		if err := rows.Scan(&r.OrganizationID, &r.PlanID, &r.BillingInterval, &r.PageviewLimit,
			&r.SubscriptionStatus, &r.SubscriptionID,
			&r.NextChargeOn, &r.GrantExpiresOn, &r.GrantEndNoticeFor,
			&r.CancelAtPeriodEnd, &cancelAt,
			&r.PendingPlanID, &r.PendingLimit, &r.PendingInterval,
			&failedAt, &lastPaid, &r.BillingCountry, &r.VatID, &r.AgreedRenewalPriceCents); err != nil {
			return nil, fmt.Errorf("scan billing overview row: %w", err)
		}
		r.CancelEffectiveAt = nullTimePtr(cancelAt)
		r.PaymentFailedAt = nullTimePtr(failedAt)
		r.LastPaymentAt = nullTimePtr(lastPaid)
		out = append(out, r)
	}
	return out, rows.Err()
}

// BillingMoneyRow is one row of the invoice mirror: a payment (document_type invoice) or a credit note (credit_note,
// whose amounts are stored NEGATIVE, as SumEUB2CCrossBorderRevenue relies on). Amounts are EUR cents: AmountCents
// without VAT, VATCents the VAT, TotalCents what moved through Mollie. BookedAt is created_at, the instant Pulse booked
// it (the invoice's own date).
type BillingMoneyRow struct {
	OrganizationID    string
	ProviderPaymentID string
	DocumentType      string
	Status            string
	AmountCents       int64
	VATCents          int64
	TotalCents        int64
	BookedAt          time.Time
	// SourcePaymentID is, on a credit note, the payment it returns money from; "" when not known.
	SourcePaymentID string
}

// ListBillingMoney reads every payment and credit note Pulse booked in [from, to).
func (c *Client) ListBillingMoney(ctx context.Context, from, to time.Time) ([]BillingMoneyRow, error) {
	ctx, cancel := withTimeout(ctx, MediumQueryTimeout)
	defer cancel()
	rows, err := c.getDB().QueryContext(ctx, `
		SELECT org_id::text, provider_payment_id, document_type, status, amount_cents, vat_cents, total_cents,
		       created_at, COALESCE(source_payment_id, '')
		  FROM invoices
		 WHERE created_at >= $1 AND created_at < $2
		 ORDER BY created_at, provider_payment_id`, from, to)
	if err != nil {
		return nil, fmt.Errorf("list billing money: %w", err)
	}
	defer rows.Close()
	var out []BillingMoneyRow
	for rows.Next() {
		var m BillingMoneyRow
		if err := rows.Scan(&m.OrganizationID, &m.ProviderPaymentID, &m.DocumentType, &m.Status, &m.AmountCents,
			&m.VATCents, &m.TotalCents, &m.BookedAt, &m.SourcePaymentID); err != nil {
			return nil, fmt.Errorf("scan billing money row: %w", err)
		}
		out = append(out, m)
	}
	return out, rows.Err()
}

// BillingChargeback is one chargeback Pulse recorded: its webhook claim (billing_webhook_events, event_type chargeback,
// done) completes in the same transaction that marks the payment refunded and moves the team to the free plan
// (ApplyChargeback), so the claim's completed_at is when the chargeback was recorded. The amounts are the charged-back
// payment's own, nil when Pulse never booked that payment.
type BillingChargeback struct {
	OrganizationID string
	PaymentID      string
	RecordedAt     time.Time
	AmountCents    *int64
	VATCents       *int64
	TotalCents     *int64
}

// ListBillingChargebacks reads every chargeback recorded in [from, to). billing_webhook_events is never pruned.
func (c *Client) ListBillingChargebacks(ctx context.Context, from, to time.Time) ([]BillingChargeback, error) {
	ctx, cancel := withTimeout(ctx, MediumQueryTimeout)
	defer cancel()
	rows, err := c.getDB().QueryContext(ctx, `
		SELECT COALESCE(i.org_id::text, e.org_id::text, ''), e.payment_id, e.completed_at,
		       i.amount_cents, i.vat_cents, i.total_cents
		  FROM billing_webhook_events e
		  LEFT JOIN invoices i ON i.provider_payment_id = e.payment_id AND i.document_type = 'invoice'
		 WHERE e.event_type = 'chargeback' AND e.status = 'done'
		   AND e.completed_at >= $1 AND e.completed_at < $2
		 ORDER BY e.completed_at, e.payment_id`, from, to)
	if err != nil {
		return nil, fmt.Errorf("list billing chargebacks: %w", err)
	}
	defer rows.Close()
	var out []BillingChargeback
	for rows.Next() {
		var b BillingChargeback
		var amount, vat, total sql.NullInt64
		if err := rows.Scan(&b.OrganizationID, &b.PaymentID, &b.RecordedAt, &amount, &vat, &total); err != nil {
			return nil, fmt.Errorf("scan billing chargeback: %w", err)
		}
		b.AmountCents, b.VATCents, b.TotalCents = nullInt64Ptr(amount), nullInt64Ptr(vat), nullInt64Ptr(total)
		out = append(out, b)
	}
	return out, rows.Err()
}

// OpenRefundIntent is a refund Pulse issued that has no credit note yet (refund_intents): still in flight, or failed.
// AmountCents is what was asked of Mollie, VAT included where the payment carried it. SourceVATScenario and
// SourceCountry are the refunded payment's own, which is what its credit note will be booked under
// (pinnedRefundScenario); both "" when Pulse never booked that payment.
type OpenRefundIntent struct {
	OrganizationID    string
	SourcePaymentID   string
	AmountCents       int64
	IssuedAt          time.Time
	FailedAt          *time.Time
	SourceBooked      bool
	SourceVATScenario string
	SourceCountry     string
}

// ListOpenRefundIntents reads every refund still in flight, whenever issued, and every refund that failed at or after
// failedSince. A settled refund is a credit note, which ListBillingMoney reads.
func (c *Client) ListOpenRefundIntents(ctx context.Context, failedSince time.Time) ([]OpenRefundIntent, error) {
	ctx, cancel := withTimeout(ctx, MediumQueryTimeout)
	defer cancel()
	rows, err := c.getDB().QueryContext(ctx, `
		SELECT r.org_id::text, r.source_payment_id, r.amount_cents, r.issued_at, r.failed_at,
		       i.provider_payment_id IS NOT NULL, COALESCE(i.vat_scenario, ''), COALESCE(i.billing_country, '')
		  FROM refund_intents r
		  LEFT JOIN invoices i ON i.provider_payment_id = r.source_payment_id AND i.document_type = 'invoice'
		 WHERE r.settled_at IS NULL AND (r.failed_at IS NULL OR r.failed_at >= $1)
		 ORDER BY r.issued_at, r.refund_id`, failedSince)
	if err != nil {
		return nil, fmt.Errorf("list open refund intents: %w", err)
	}
	defer rows.Close()
	var out []OpenRefundIntent
	for rows.Next() {
		var r OpenRefundIntent
		var failed sql.NullTime
		if err := rows.Scan(&r.OrganizationID, &r.SourcePaymentID, &r.AmountCents, &r.IssuedAt, &failed,
			&r.SourceBooked, &r.SourceVATScenario, &r.SourceCountry); err != nil {
			return nil, fmt.Errorf("scan open refund intent: %w", err)
		}
		r.FailedAt = nullTimePtr(failed)
		out = append(out, r)
	}
	return out, rows.Err()
}

func nullInt64Ptr(v sql.NullInt64) *int64 {
	if !v.Valid {
		return nil
	}
	n := v.Int64
	return &n
}
