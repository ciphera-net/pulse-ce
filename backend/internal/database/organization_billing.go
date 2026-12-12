package database

import (
	"context"
	"database/sql"
	"fmt"
	"time"

	"github.com/ciphera/pulse-backend/internal/billingstate"
)

// OrganizationBilling holds Pulse-specific billing/limits for an organization (org identity lives in ciphera-id).
type OrganizationBilling struct {
	OrganizationID        string `json:"organization_id"`
	BillingCustomerID     string `json:"billing_customer_id"`
	BillingSubscriptionID string `json:"billing_subscription_id"`
	BillingMandateID      string `json:"billing_mandate_id"`
	PaymentSourceID       string `json:"payment_source_id"`
	CancelAtPeriodEnd     bool   `json:"cancel_at_period_end"`
	BillingCountry        string `json:"billing_country"`
	VatID                 string `json:"vat_id"`
	PlanID                string `json:"plan_id"`
	BillingInterval       string `json:"billing_interval"`
	PageviewLimit         int64  `json:"pageview_limit"`
	SubscriptionStatus    string `json:"subscription_status"`
	// NextChargeOn is Mollie's own statement of the next charge date, stored
	// verbatim. The zero value means NO SCHEDULED CHARGE — grants, free tier,
	// canceled — and is a real state, never a sentinel epoch. Consumers must guard
	// it with IsZero(), never compare it against a clock as if it were an instant.
	NextChargeOn billingstate.ChargeDate `json:"next_charge_on"`
	// GrantExpiresOn is the calendar date a MANUAL GRANT ends. The zero value means
	// no end date: every paying subscription, the free tier, and perpetual grants.
	//
	// 🔴 It is deliberately NOT NextChargeOn, and the separation is the point
	// (migration 142). Before it existed, the admin grant path wrote a grant's end
	// date into the column documented as "the date Mollie will next charge" — the
	// column CountRenewalOverdue reads to feed a CRITICAL page. A granted org would
	// then page ops for a renewal that was never going to happen. It shares the
	// ChargeDate type because a calendar date is a calendar date, with the same
	// no-time-of-day guarantee; it does not share the meaning.
	//
	// Nothing expires on reaching it. The lifecycle worker raises an operator
	// signal and a human decides; entitlement is never silently downgraded.
	GrantExpiresOn billingstate.ChargeDate `json:"grant_expires_on"`
	BusinessName   string                  `json:"business_name"`
	LastPaymentAt  *time.Time              `json:"last_payment_at,omitempty"`
	OdooPartnerID  *int                    `json:"odoo_partner_id"`
	CreatedAt      time.Time               `json:"created_at"`
	UpdatedAt      time.Time               `json:"updated_at"`
	// A plan change on its way. Two writers set these three fields, and they mean different things:
	//   - an UPGRADE waiting on its prorated payment (handleUpgrade → SetPendingPlanChange): the payment webhook applies
	//     the plan and clears them, or clears them when the payment fails;
	//   - a DOWNGRADE scheduled for the next renewal (handleDowngrade → ApplyDowngradeSchedule): the renewal applies it.
	// Nothing stored says which: the price decides, as it did when the change was made (billing.PendingChangeTiming).
	PendingPlanID   string `json:"pending_plan_id,omitempty"`
	PendingLimit    int64  `json:"pending_limit,omitempty"`
	PendingInterval string `json:"pending_interval,omitempty"`
	// LastPaymentID is the Mollie payment ID of the most recent charge (used for refunds).
	LastPaymentID string `json:"last_payment_id,omitempty"`
	// Billing address fields for invoicing.
	BillingAddress    string     `json:"billing_address"`
	BillingCity       string     `json:"billing_city"`
	BillingPostalCode string     `json:"billing_postal_code"`
	PaymentFailedAt   *time.Time `json:"payment_failed_at,omitempty"`
	// CancelEffectiveAt is when an at-period-end cancellation takes effect; the
	// lifecycle worker applies free entitlements once now >= this value.
	CancelEffectiveAt *time.Time `json:"cancel_effective_at,omitempty"`
	// AgreedOfferID names the accepted offer (billing_offers, migration 286) whose renewal price the current
	// subscription was created at; "" is the price list. The first payment writes it (or clears it), any plan change
	// and the end of the subscription (cancel, dunning, chargeback) clear it, and the resume path, the billing page, the renewal email and Warden's Billing view price from it.
	AgreedOfferID string `json:"agreed_offer_id,omitempty"`
	// CheckoutFailedAt is when the payment of the team's open checkout failed, expired or was cancelled at Mollie
	// (migration 299): the payment webhook sets it in the statement that clears the checkout marker, and the next
	// checkout (SetCheckoutPending) or any other clearing of the marker resets it. The page a person returns to after
	// paying reads it, so a payment that did not go through is said at once (billing audit 06-12-2026, fault 9).
	CheckoutFailedAt *time.Time `json:"checkout_failed_at,omitempty"`
	// The retries of a failed upgrade charge (migration 301). Mollie retries only the charges of its own subscriptions,
	// so Pulse retries an upgrade's prorated charge itself (internal/jobs/billing_upgrade_retry.go):
	//   - UpgradeRetries: how many retry charges the billing pass made for the pending upgrade (the first charge is not
	//     counted);
	//   - UpgradeRetryAt: when the billing pass next acts on it, the next retry's due time or the end of a claimed
	//     retry's lease; nil while a charge is with Mollie, and when there is nothing to retry;
	//   - UpgradePaymentID: the Mollie payment of the charge the upgrade waits on (the first charge or a retry), nil when
	//     none is known. The column holds NULL for none since migration 329 (a CHECK refuses '', the "none" migration
	//     301 began with).
	// Every statement that clears or replaces the pending change resets all three (clearPendingChangeSet). Not part of
	// any answer: no client reads them.
	UpgradeRetries   int        `json:"-"`
	UpgradeRetryAt   *time.Time `json:"-"`
	UpgradePaymentID *string    `json:"-"`
	// Pulse's tries of a failed renewal (migration 308). Mollie ends a card subscription at its first declined renewal,
	// so once it has ended the subscription of a past-due team, Pulse tries the open amount itself
	// (internal/jobs/billing_renewal_retry.go):
	//   - RenewalRetries: how many of the five tries the failure has used: the tries made, and for a team that joined
	//     a day or more after the failure, the days already passed;
	//   - RenewalRetryAt: when the billing pass next acts: the next try's due time, the end of a claimed try's lease, or,
	//     while a try is with Mollie, when the pass reads it back there if its webhook has not settled it (the claim's
	//     lease, then an hour later each time Mollie still holds it open); nil before the team joins and after its tries
	//     are over;
	//   - RenewalRetryPaymentID: the Mollie payment of the try in flight, "" when none is known;
	//   - RenewalRetryClaimedAt: when the billing pass claimed the try it has not named a payment for yet (a pass that
	//     stopped between the claim and the record, or a create Mollie answered unclearly: the try may exist at Mollie);
	//     nil once the payment is named, the claim given back or the try settled. It tells a claim's lease from a due
	//     time in RenewalRetryAt.
	// All four are reset by every statement that ends the failure (clearPaymentFailedAtTx, and renewalRetryResetSet in
	// the moves to the free plan and the cancellations). Not part of any answer: no client reads them.
	RenewalRetries        int        `json:"-"`
	RenewalRetryAt        *time.Time `json:"-"`
	RenewalRetryPaymentID string     `json:"-"`
	RenewalRetryClaimedAt *time.Time `json:"-"`
	// RenewalTakeoverAt is when the reconciler took the failed renewal over from Mollie (migration 330): Mollie had made
	// no charge of the team's subscription for two days (since the failure, or since its own newest retry) while the
	// subscription stayed active, so Pulse ended the subscription itself and the team joined its tries, their five and the days for them counted from
	// here (billing.RenewalRetriesFrom). Set by the claim just before the cancellation, given back (nil) when Mollie
	// refused or did not answer it; nil for a team whose subscription Mollie ended itself. Reset with the tries by every
	// statement that ends the failure (renewalRetryResetSet). Not part of any answer.
	RenewalTakeoverAt *time.Time `json:"-"`
	// RenewalRetriesEndedAt is when no automatic try of the team's failed renewal was left (migration 331): its tries
	// ended without a payment (EndRenewalRetries), or Mollie ended the subscription after the five days and none of
	// Pulse's tries was left (MarkRenewalRetriesOver). nil while tries are left, when none was ever promised
	// (SkipRenewalRetries), and once the failure ends. The billing pass produces the retries-ended email from it
	// (jobs.ProduceRetriesEndedNotices); its dedup key is built from it, so it is written once and never moves.
	RenewalRetriesEndedAt *time.Time `json:"-"`
	// RenewalRetriesEndedNotifiedAt is when the retries-ended email for RenewalRetriesEndedAt was produced (migration 331),
	// so later passes leave it; reset with it.
	RenewalRetriesEndedNotifiedAt *time.Time `json:"-"`
	// UpgradeRetriesEndedAt is when a pending upgrade was dropped after its retries, with the amount they were for
	// (UpgradeRetriesEndedAmountCents, migration 331); nil for none, and cleared once the email is produced or after 7
	// days (ClearUpgradeRetriesEnded).
	UpgradeRetriesEndedAt          *time.Time `json:"-"`
	UpgradeRetriesEndedAmountCents *int64     `json:"-"`
	// The open amount and "Pay now" (migration 321, ruling R164):
	//   - OpenAmountCents, OpenAmountCurrency: what the failed renewal tried to take, VAT included, so the Billing page
	//     can say it without asking Mollie: set from the failed renewal's amount when the failure is recorded, or, for a
	//     team already past due when this shipped, from the amount its Mollie subscription states (the reconciler, a Pay
	//     now). nil and "" when not known;
	//   - PayNowPaymentID: the Mollie payment of the team's Pay now while it may still be paid, "" when none;
	//   - PayNowStartedAt: when that Pay now was claimed, before Mollie was asked to create it; nil when none.
	// All four are reset with the renewal tries by every statement that ends the failure (renewalRetryResetSet).
	OpenAmountCents    *int64     `json:"-"`
	OpenAmountCurrency string     `json:"-"`
	PayNowPaymentID    string     `json:"-"`
	PayNowStartedAt    *time.Time `json:"-"`
	// MollieRetryPaymentID is the payment of the team's subscription that Mollie holds for its failed renewal (its own
	// retry: open, pending or authorized, or paid and not booked yet), as Pulse last read Mollie's list; "" when none
	// (migration 322). The Billing page says a payment is being processed while it is set. Pay now and the reconciler set
	// it, the payment webhook clears it when that payment fails, expires or is canceled, and it is reset with the open
	// amount by every statement that ends the failure (payNowResetSet).
	MollieRetryPaymentID string `json:"-"`
	// UsageAnchorAt is the instant the event meter's months roll from while it is not LastPaymentAt (migration 326,
	// ruling R244): a paid open amount whose period starts on the failed renewal's day sets it
	// (billing.OpenAmountUsageAnchor), and every statement that writes last_payment_at clears it. nil: the meter counts
	// from LastPaymentAt. Read it through UsageAnchor. Not part of any answer: no client reads it.
	UsageAnchorAt *time.Time `json:"-"`
	// OnGrant is computed, not a column: billingstate.IsGrant over this row, set by both read paths. Warden labels
	// a workspace "manual grant" from it, so the operator view and Pulse's own grant logic (the plan-ending notice,
	// the move to free) cannot disagree. GrantExpiresOn alone says nothing: the date survives a grant that ended.
	OnGrant bool `json:"on_grant"`
}

// UsageAnchor is the instant the event meter's months roll from (billing.UsageWindow): UsageAnchorAt while a paid open
// amount set it, else the last reconciled payment. nil (no payment, or no row) meters the UTC calendar month. Every
// reader of the meter's window goes through it, so the team's Billing page, the usage checker and Warden count the
// same window.
func (b *OrganizationBilling) UsageAnchor() *time.Time {
	if b == nil {
		return nil
	}
	if b.UsageAnchorAt != nil {
		return b.UsageAnchorAt
	}
	return b.LastPaymentAt
}

// scanBilling scans a billing row from a sql.Row/Rows.
// It uses pointer receivers for nullable columns and populates the struct.
func scanBillingRow(dest *OrganizationBilling, scanFn func(...interface{}) error) error {
	var lastPaymentAt sql.NullTime
	var paymentFailedAt sql.NullTime
	var paymentSourceID, billingCountry, vatID, billingMandateID sql.NullString
	var cancelAtPeriodEnd sql.NullBool
	var pendingPlanID, pendingInterval, lastPaymentID sql.NullString
	var pendingLimit sql.NullInt64
	var cancelEffectiveAt sql.NullTime
	var agreedOfferID sql.NullString
	var checkoutFailedAt sql.NullTime
	var upgradeRetryAt sql.NullTime
	var upgradePaymentID sql.NullString
	var renewalRetryAt sql.NullTime
	var renewalRetryClaimedAt sql.NullTime
	var openAmountCents sql.NullInt64
	var payNowStartedAt sql.NullTime
	var usageAnchorAt sql.NullTime
	var renewalTakeoverAt sql.NullTime
	var renewalRetriesEndedAt, renewalRetriesEndedNotifiedAt, upgradeRetriesEndedAt sql.NullTime
	var upgradeRetriesEndedAmountCents sql.NullInt64

	err := scanFn(
		&dest.OrganizationID,
		&dest.BillingCustomerID,
		&dest.BillingSubscriptionID,
		&billingMandateID,
		&paymentSourceID,
		&cancelAtPeriodEnd,
		&billingCountry,
		&vatID,
		&dest.PlanID,
		&dest.BillingInterval,
		&dest.PageviewLimit,
		&dest.SubscriptionStatus,
		&dest.NextChargeOn,
		&dest.GrantExpiresOn,
		&dest.BusinessName,
		&lastPaymentAt,
		&dest.OdooPartnerID,
		&dest.CreatedAt,
		&dest.UpdatedAt,
		&pendingPlanID,
		&pendingLimit,
		&pendingInterval,
		&lastPaymentID,
		&dest.BillingAddress,
		&dest.BillingCity,
		&dest.BillingPostalCode,
		&paymentFailedAt,
		&cancelEffectiveAt,
		&agreedOfferID,
		&checkoutFailedAt,
		&dest.UpgradeRetries,
		&upgradeRetryAt,
		&upgradePaymentID,
		&dest.RenewalRetries,
		&renewalRetryAt,
		&dest.RenewalRetryPaymentID,
		&renewalRetryClaimedAt,
		&openAmountCents,
		&dest.OpenAmountCurrency,
		&dest.PayNowPaymentID,
		&payNowStartedAt,
		&dest.MollieRetryPaymentID,
		&usageAnchorAt,
		&renewalTakeoverAt,
		&renewalRetriesEndedAt,
		&renewalRetriesEndedNotifiedAt,
		&upgradeRetriesEndedAt,
		&upgradeRetriesEndedAmountCents,
	)
	if err != nil {
		return err
	}
	if usageAnchorAt.Valid {
		dest.UsageAnchorAt = &usageAnchorAt.Time
	}
	if renewalTakeoverAt.Valid {
		dest.RenewalTakeoverAt = &renewalTakeoverAt.Time
	}
	if renewalRetriesEndedAt.Valid {
		dest.RenewalRetriesEndedAt = &renewalRetriesEndedAt.Time
	}
	if renewalRetriesEndedNotifiedAt.Valid {
		dest.RenewalRetriesEndedNotifiedAt = &renewalRetriesEndedNotifiedAt.Time
	}
	if upgradeRetriesEndedAt.Valid {
		dest.UpgradeRetriesEndedAt = &upgradeRetriesEndedAt.Time
	}
	if upgradeRetriesEndedAmountCents.Valid {
		dest.UpgradeRetriesEndedAmountCents = &upgradeRetriesEndedAmountCents.Int64
	}
	if openAmountCents.Valid {
		dest.OpenAmountCents = &openAmountCents.Int64
	}
	if payNowStartedAt.Valid {
		dest.PayNowStartedAt = &payNowStartedAt.Time
	}
	dest.AgreedOfferID = agreedOfferID.String
	if checkoutFailedAt.Valid {
		dest.CheckoutFailedAt = &checkoutFailedAt.Time
	}
	if upgradeRetryAt.Valid {
		dest.UpgradeRetryAt = &upgradeRetryAt.Time
	}
	if upgradePaymentID.Valid {
		dest.UpgradePaymentID = &upgradePaymentID.String
	}
	if renewalRetryAt.Valid {
		dest.RenewalRetryAt = &renewalRetryAt.Time
	}
	if renewalRetryClaimedAt.Valid {
		dest.RenewalRetryClaimedAt = &renewalRetryClaimedAt.Time
	}
	if lastPaymentAt.Valid {
		dest.LastPaymentAt = &lastPaymentAt.Time
	}
	if paymentSourceID.Valid {
		dest.PaymentSourceID = paymentSourceID.String
	}
	if cancelAtPeriodEnd.Valid {
		dest.CancelAtPeriodEnd = cancelAtPeriodEnd.Bool
	}
	if billingCountry.Valid {
		dest.BillingCountry = billingCountry.String
	}
	if vatID.Valid {
		dest.VatID = vatID.String
	}
	if billingMandateID.Valid {
		dest.BillingMandateID = billingMandateID.String
	}
	if pendingPlanID.Valid {
		dest.PendingPlanID = pendingPlanID.String
	}
	if pendingLimit.Valid {
		dest.PendingLimit = pendingLimit.Int64
	}
	if pendingInterval.Valid {
		dest.PendingInterval = pendingInterval.String
	}
	if lastPaymentID.Valid {
		dest.LastPaymentID = lastPaymentID.String
	}
	if paymentFailedAt.Valid {
		dest.PaymentFailedAt = &paymentFailedAt.Time
	}
	if cancelEffectiveAt.Valid {
		dest.CancelEffectiveAt = &cancelEffectiveAt.Time
	}
	dest.OnGrant = billingstate.IsGrant(dest.PlanID, dest.SubscriptionStatus, dest.BillingSubscriptionID, !dest.GrantExpiresOn.IsZero())
	return nil
}

const billingSelectColumns = `
	organization_id, billing_customer_id, billing_subscription_id, billing_mandate_id,
	payment_source_id, cancel_at_period_end, billing_country, vat_id,
	plan_id, billing_interval,
	pageview_limit, subscription_status, next_charge_on, grant_expires_on, business_name, last_payment_at,
	odoo_partner_id,
	created_at, updated_at,
	pending_plan_id, pending_limit, pending_interval, last_payment_id,
	billing_address, billing_city, billing_postal_code, payment_failed_at, cancel_effective_at, agreed_offer_id,
	checkout_failed_at, upgrade_retries, upgrade_retry_at, upgrade_payment_id,
	renewal_retries, renewal_retry_at, renewal_retry_payment_id, renewal_retry_claimed_at,
	open_amount_cents, open_amount_currency, pay_now_payment_id, pay_now_started_at,
	mollie_retry_payment_id, usage_anchor_at, renewal_takeover_at,
	renewal_retries_ended_at, renewal_retries_ended_notified_at, upgrade_retries_ended_at, upgrade_retries_ended_amount_cents`

// DeleteOrganizationBilling removes billing data for an org (called by ciphera-id when an org is deleted).
func (c *Client) DeleteOrganizationBilling(ctx context.Context, orgID string) error {
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()

	query := `DELETE FROM organization_billing WHERE organization_id = $1`
	_, err := c.getDB().ExecContext(ctx, query, orgID)
	if err != nil {
		return fmt.Errorf("failed to delete organization billing: %w", err)
	}
	return nil
}

// EnsureOrganizationBillingExists inserts a default free billing row if missing.
func (c *Client) EnsureOrganizationBillingExists(ctx context.Context, orgID string) error {
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()

	// The free plan's limit, the number Pulse meters a free row against (it wrote 5000 until 28-11-2026).
	query := `
		INSERT INTO organization_billing (organization_id, plan_id, pageview_limit, subscription_status, created_at, updated_at)
		VALUES ($1, 'free', $2, '', NOW(), NOW())
		ON CONFLICT (organization_id) DO NOTHING
	`
	_, err := c.getDB().ExecContext(ctx, query, orgID, billingstate.FreeEventLimit)
	if err != nil {
		return fmt.Errorf("failed to ensure organization billing exists: %w", err)
	}
	return nil
}

// GetOrganizationBilling retrieves billing row by organization ID. Returns nil, nil when no row (free tier).
func (c *Client) GetOrganizationBilling(ctx context.Context, orgID string) (*OrganizationBilling, error) {
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()

	query := `SELECT` + billingSelectColumns + ` FROM organization_billing WHERE organization_id = $1`
	var b OrganizationBilling
	err := scanBillingRow(&b, func(args ...interface{}) error {
		return c.getDB().QueryRowContext(ctx, query, orgID).Scan(args...)
	})
	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("failed to get organization billing: %w", err)
	}
	return &b, nil
}

// ListAllSiteIDsByOrganizationID returns every site id currently owned by orgID —
// DELIBERATELY not filtered on deleted_at, unlike ListSitesByOrganizationID above.
//
// GetOrgPageviewUsage's own query has no deleted_at predicate at all: a soft-deleted site
// (within its 7-day grace window — ListExpiredSoftDeletedSites/DeleteSite, sites.go, hard-delete
// the row only once that window has passed) still has its past pageviews billed, because this
// function still returns its id. This function exists so the ClickHouse arm's own
// `site_id IN (...)` list sees the IDENTICAL site population the Postgres leaf's own
// `site_id = ANY(...)` filter sees: calling ListSitesByOrganizationID here instead would silently
// UNDERCOUNT a billing period that straddles a site's soft-delete, which is exactly the "deleted
// sites" exactness case PULSE-236 Track H calls out by name. Once a site is hard-deleted its id
// (and, via the cascade, its events) genuinely leaves both engines' view of the world — that half
// needs no special handling here. Since issue #981's fix, GetOrgPageviewUsage calls this exact
// function itself (not a parallel query) for its own site-id list, so the Postgres leaf and the
// ClickHouse arm are now structurally guaranteed to agree on population — there is no longer a
// second query that could drift from this one.
//
// A site moved to a DIFFERENT org is also handled correctly by construction: this reads
// `organization_id` live, at call time, the same single column GetOrgPageviewUsage's own filter
// is built from — there is no historical "which org owned this site during the billing window"
// question for either engine to answer, because GetOrgPageviewUsage itself does not ask it.
// ⚠️ Each statement reads it live, but GetOrgPageviewUsage's two statements (this list, then the
// count) do not share one snapshot, as the old single join did: a site moved between orgs in the
// gap between them would be counted by the old owner's call. No code path moves a site between
// orgs today; if one is added, run both statements in one REPEATABLE READ transaction.
func (c *Client) ListAllSiteIDsByOrganizationID(ctx context.Context, organizationID string) ([]string, error) {
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()

	rows, err := c.getDB().QueryContext(ctx, `SELECT id FROM sites WHERE organization_id = $1`, organizationID)
	if err != nil {
		return nil, fmt.Errorf("list all site ids by organization id: %w", err)
	}
	defer rows.Close()

	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, fmt.Errorf("scan site id: %w", err)
		}
		ids = append(ids, id)
	}
	return ids, rows.Err()
}

// AnonymizeInvoicesForOrganization replaces PII columns on every invoice
// for the given organization. Required for GDPR Art. 17 erasure while
// complying with Belgian VAT retention (7-10 years).
func (c *Client) AnonymizeInvoicesForOrganization(ctx context.Context, orgID string) (int64, error) {
	const q = `
		UPDATE invoices
		SET description            = NULL,
		    customer_anonymized_at = NOW()
		WHERE org_id = $1
		  AND customer_anonymized_at IS NULL
	`
	res, err := c.getDB().ExecContext(ctx, q, orgID)
	if err != nil {
		return 0, fmt.Errorf("anonymize invoices for org %s: %w", orgID, err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return 0, fmt.Errorf("rows affected: %w", err)
	}
	return n, nil
}
