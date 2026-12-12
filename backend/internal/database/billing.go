//go:build !community

package database

import (
	"context"
	"database/sql"
	"fmt"
	"time"

	"github.com/lib/pq"

	"github.com/ciphera/pulse-backend/internal/billingstate"
)

// dbtx is the subset of *sql.DB / *sql.Tx used by the billing query cores.
// Single-statement functions delegate to a private fooTx(ctx, q dbtx, ...) core
// so the same SQL can run either directly on the pool (via the exported wrapper)
// or inside a *sql.Tx opened by a composite operation in billing_tx.go.
type dbtx interface {
	ExecContext(ctx context.Context, query string, args ...interface{}) (sql.Result, error)
	QueryContext(ctx context.Context, query string, args ...interface{}) (*sql.Rows, error)
	QueryRowContext(ctx context.Context, query string, args ...interface{}) *sql.Row
}

// InvoiceMirror is a local copy of a provider invoice stored for display without provider round-trips.
type InvoiceMirror struct {
	ID                string    `json:"id"`
	OrgID             string    `json:"org_id"`
	ProviderPaymentID string    `json:"provider_payment_id"` // provider payment/invoice ID
	AmountCents       int       `json:"amount_cents"`
	VATCents          int       `json:"vat_cents"`
	TotalCents        int       `json:"total_cents"`
	Currency          string    `json:"currency"`
	Status            string    `json:"status"`
	InvoiceNumber     *string   `json:"invoice_number"`
	DocumentType      string    `json:"document_type"`
	OdooInvoiceID     int       `json:"odoo_invoice_id,omitempty"`
	PDFKey            string    `json:"pdf_key,omitempty"`
	CreatedAt         time.Time `json:"created_at"`
	UpdatedAt         time.Time `json:"updated_at"`
	// VAT/OSS + durable Odoo-sync tracking (migration 108).
	BillingCountry string `json:"billing_country"`
	VATScenario    string `json:"vat_scenario"`
	OdooSyncStatus string `json:"odoo_sync_status"`
	// SourcePaymentID is set on a CREDIT NOTE: the payment it reverses
	// (migration 165). Empty on invoices, and on legacy credit notes whose old
	// key shape could not be resolved unambiguously.
	SourcePaymentID    string     `json:"source_payment_id,omitempty"`
	OdooSyncAttempts   int        `json:"odoo_sync_attempts"`
	OdooSyncLastError  string     `json:"odoo_sync_last_error,omitempty"`
	OdooNextAttemptAt  *time.Time `json:"odoo_next_attempt_at,omitempty"`
	InvoiceEmailSentAt *time.Time `json:"invoice_email_sent_at,omitempty"`
	// Invoice-email three-state claim (migration 161, F-A31): the status column
	// is the machine truth; invoice_email_sent_at above stays as the "when".
	InvoiceEmailStatus    string     `json:"invoice_email_status"`
	InvoiceEmailAttempts  int        `json:"invoice_email_attempts"`
	InvoiceEmailLastError string     `json:"invoice_email_last_error,omitempty"`
	InvoiceEmailClaimedAt *time.Time `json:"invoice_email_claimed_at,omitempty"`
	// Service period (migration 110): the interval the invoice covers, used for
	// Odoo deferred-revenue dates. Nullable — NULL for pre-110 rows and refunds.
	PeriodStart *time.Time `json:"period_start,omitempty"`
	PeriodEnd   *time.Time `json:"period_end,omitempty"`
	// DiscountNetCents is the discount line's net (negative) on an invoice drawn as the list price minus a discount
	// (migration 286, ruling D3); 0 is an ordinary single-line invoice. The list line's net is AmountCents minus it.
	DiscountNetCents int `json:"discount_net_cents,omitempty"`
}

// UpdateOrgLastPaymentAt updates the last_payment_at timestamp for an organization's billing row.
func (c *Client) UpdateOrgLastPaymentAt(ctx context.Context, orgID string, t time.Time) error {
	if orgID == "" {
		return nil
	}

	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()
	return updateOrgLastPaymentAtTx(ctx, c.getDB(), orgID, t)
}

// updateOrgLastPaymentAtTx records a reconciled payment. 🔴 It and advanceScheduleTx are the only statements that write
// last_payment_at, and both clear usage_anchor_at (migration 326) in the same statement: a payment moves the event
// meter's anchor to itself, as it always did. Only ApplyDunningCure sets an anchor of its own, after this write. A new
// writer of last_payment_at must clear it too, or the meter keeps counting from an open amount paid before it.
func updateOrgLastPaymentAtTx(ctx context.Context, q dbtx, orgID string, t time.Time) error {
	if orgID == "" {
		return nil
	}
	query := `UPDATE organization_billing SET last_payment_at = $1, usage_anchor_at = NULL, updated_at = NOW() WHERE organization_id = $2`
	_, err := q.ExecContext(ctx, query, t, orgID)
	return err
}

// UpdateLastPaymentAt is an alias for UpdateOrgLastPaymentAt used by webhook handlers.
func (c *Client) UpdateLastPaymentAt(ctx context.Context, orgID string, t time.Time) error {
	return c.UpdateOrgLastPaymentAt(ctx, orgID, t)
}

// UpdateOrgBusinessName updates the business_name for an organization's billing row.
func (c *Client) UpdateOrgBusinessName(ctx context.Context, orgID, businessName string) error {
	if orgID == "" {
		return nil
	}

	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()

	query := `UPDATE organization_billing SET business_name = $1, updated_at = NOW() WHERE organization_id = $2`
	_, err := c.getDB().ExecContext(ctx, query, businessName, orgID)
	return err
}

// UpdateOrgSubscription updates or inserts billing row (upsert for webhook path when row may not exist).
func (c *Client) UpdateOrgSubscription(ctx context.Context, orgID, customerID, subscriptionID, status, planID, interval string, limit int64, nextChargeOn billingstate.ChargeDate) error {
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()
	return updateOrgSubscriptionTx(ctx, c.getDB(), orgID, customerID, subscriptionID, status, planID, interval, limit, nextChargeOn)
}

// updateOrgSubscriptionTx upserts the subscription row.
//
// It writes next_charge_on — Mollie's own next-charge date, passed in verbatim —
// and NOT current_period_end, which is frozen as of migration 141. Pulse no longer
// authors a schedule; nextChargeOn's zero value writes NULL, which is the correct
// and meaningful state for a grant or a subscription with no next charge.
func updateOrgSubscriptionTx(ctx context.Context, q dbtx, orgID, customerID, subscriptionID, status, planID, interval string, limit int64, nextChargeOn billingstate.ChargeDate) error {
	query := `
		INSERT INTO organization_billing (
			organization_id, billing_customer_id, billing_subscription_id, plan_id, billing_interval,
			pageview_limit, subscription_status, next_charge_on, created_at, updated_at
		) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, NOW(), NOW())
		ON CONFLICT (organization_id) DO UPDATE SET
			billing_customer_id = EXCLUDED.billing_customer_id,
			billing_subscription_id = EXCLUDED.billing_subscription_id,
			subscription_status = EXCLUDED.subscription_status,
			plan_id = EXCLUDED.plan_id,
			billing_interval = EXCLUDED.billing_interval,
			pageview_limit = EXCLUDED.pageview_limit,
			next_charge_on = EXCLUDED.next_charge_on,
			` + newSubscriptionEndsGrantSet("EXCLUDED.billing_subscription_id", "organization_billing.") + `
			updated_at = NOW()
	`
	_, err := q.ExecContext(ctx, query, orgID, customerID, subscriptionID, planID, interval, limit, status, nextChargeOn)
	if err != nil {
		return fmt.Errorf("failed to update subscription: %w", err)
	}
	return nil
}

// newSubscriptionEndsGrantSet is the SET clauses that end a manual grant when a NEW Mollie subscription is written:
// grant_expires_on and grant_end_notice_for go to NULL when newSub is non-empty and differs from the row's stored id.
// newSub is the SQL for the id being written ($3, EXCLUDED.billing_subscription_id); old prefixes the row's own
// columns ("" in an UPDATE, "organization_billing." in an upsert's DO UPDATE, where a bare name is ambiguous).
//
// A workspace that starts paying is no longer on a grant, but nothing cleared the date before 08-11-2026, so Warden
// kept calling a paying workspace "manual grant". The SAME subscription id leaves the grant alone: AdminGrantPlan may
// put a grant on top of a live subscription on purpose ("granting a plan is a statement about entitlement, not about
// money movement"), and every later webhook for that subscription writes its id again.
func newSubscriptionEndsGrantSet(newSub, old string) string {
	starts := fmt.Sprintf("COALESCE(%[1]s, '') <> '' AND %[1]s IS DISTINCT FROM %[2]sbilling_subscription_id", newSub, old)
	return fmt.Sprintf("grant_expires_on = CASE WHEN %[1]s THEN NULL ELSE %[2]sgrant_expires_on END,\n"+
		"\t\t\tgrant_end_notice_for = CASE WHEN %[1]s THEN NULL ELSE %[2]sgrant_end_notice_for END,", starts, old)
}

// UpdateBillingIDs sets billing_customer_id and billing_subscription_id (used after checkout).
func (c *Client) UpdateBillingIDs(ctx context.Context, orgID, customerID, subscriptionID string) error {
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()
	return updateBillingIDsTx(ctx, c.getDB(), orgID, customerID, subscriptionID)
}

func updateBillingIDsTx(ctx context.Context, q dbtx, orgID, customerID, subscriptionID string) error {
	query := `
		UPDATE organization_billing
		SET billing_customer_id = $2, billing_subscription_id = $3,
			` + newSubscriptionEndsGrantSet("$3", "") + `
			updated_at = NOW()
		WHERE organization_id = $1
	`
	_, err := q.ExecContext(ctx, query, orgID, customerID, subscriptionID)
	return err
}

// UpdateBillingCustomerID sets billing_customer_id (used when creating a billing customer before checkout).
func (c *Client) UpdateBillingCustomerID(ctx context.Context, orgID, customerID string) error {
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()

	query := `
		INSERT INTO organization_billing (organization_id, billing_customer_id, plan_id, pageview_limit, subscription_status, created_at, updated_at)
		VALUES ($1, $2, 'free', $3, '', NOW(), NOW())
		ON CONFLICT (organization_id) DO UPDATE SET
			billing_customer_id = EXCLUDED.billing_customer_id,
			updated_at = NOW()
	`
	_, err := c.getDB().ExecContext(ctx, query, orgID, customerID, billingstate.FreeEventLimit)
	return err
}

// SetCheckoutPending records the Mollie payment id of a first-payment checkout
// the org just started (migration 159). This is the only server-side record
// between "payment created at Mollie" and the first-payment webhook — the
// duplicate-checkout guard reads it, and Mollie's record of the payment
// adjudicates what it still means. Cleared by ApplySubscriptionActivation and
// by the guard itself once the payment is terminal.
func (c *Client) SetCheckoutPending(ctx context.Context, orgID, paymentID string) error {
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()

	res, err := c.getDB().ExecContext(ctx, `
		UPDATE organization_billing
		   SET checkout_pending_payment_id = $2,
		       checkout_pending_at = NOW(),
		       checkout_failed_at = NULL,
		       updated_at = NOW()
		 WHERE organization_id = $1`, orgID, paymentID)
	if err != nil {
		return err
	}
	// The checkout handler upserts the billing row (customer creation) before
	// this runs, so zero rows means something is wrong — surfacing it beats a
	// guard that silently never arms.
	if n, err := res.RowsAffected(); err == nil && n == 0 {
		return fmt.Errorf("set checkout pending: no billing row for org %s", orgID)
	}
	return nil
}

// GetCheckoutPending returns the pending first-payment id and when it was
// minted. ("", nil) means nothing pending — including "no billing row yet",
// which is the state of every org that never started a checkout.
func (c *Client) GetCheckoutPending(ctx context.Context, orgID string) (string, *time.Time, error) {
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()

	var paymentID string
	var at sql.NullTime
	err := c.getDB().QueryRowContext(ctx, `
		SELECT checkout_pending_payment_id, checkout_pending_at
		  FROM organization_billing
		 WHERE organization_id = $1`, orgID).Scan(&paymentID, &at)
	if err == sql.ErrNoRows {
		return "", nil, nil
	}
	if err != nil {
		return "", nil, err
	}
	if !at.Valid {
		return paymentID, nil, nil
	}
	return paymentID, &at.Time, nil
}

// ClearCheckoutPending erases the pending-checkout marker (payment resolved).
func (c *Client) ClearCheckoutPending(ctx context.Context, orgID string) error {
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()
	return clearCheckoutPendingTx(ctx, c.getDB(), orgID)
}

func clearCheckoutPendingTx(ctx context.Context, q dbtx, orgID string) error {
	_, err := q.ExecContext(ctx, `
		UPDATE organization_billing
		   SET checkout_pending_payment_id = '',
		       checkout_pending_at = NULL,
		       checkout_failed_at = NULL,
		       updated_at = NOW()
		 WHERE organization_id = $1`, orgID)
	return err
}

// MarkCheckoutFailed records that the payment of the team's open checkout failed, expired or was cancelled at Mollie:
// in one statement it clears the checkout marker and stamps checkout_failed_at, and only while the marker still names
// paymentID, so a late webhook for an older payment never marks a newer checkout. Reports whether it marked one.
func (c *Client) MarkCheckoutFailed(ctx context.Context, orgID, paymentID string) (bool, error) {
	if paymentID == "" {
		return false, nil
	}
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()
	res, err := c.getDB().ExecContext(ctx, `
		UPDATE organization_billing
		   SET checkout_pending_payment_id = '',
		       checkout_pending_at = NULL,
		       checkout_failed_at = NOW(),
		       updated_at = NOW()
		 WHERE organization_id = $1 AND checkout_pending_payment_id = $2`, orgID, paymentID)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return false, err
	}
	return n > 0, nil
}

// UpdateSubscriptionStatus updates the subscription_status field only.
func (c *Client) UpdateSubscriptionStatus(ctx context.Context, orgID, status string) error {
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()
	return updateSubscriptionStatusTx(ctx, c.getDB(), orgID, status)
}

func updateSubscriptionStatusTx(ctx context.Context, q dbtx, orgID, status string) error {
	query := `UPDATE organization_billing SET subscription_status = $2, updated_at = NOW() WHERE organization_id = $1`
	_, err := q.ExecContext(ctx, query, orgID, status)
	return err
}

// AdvanceSchedule records Mollie's next charge date and the payment that was just
// reconciled (used on the renewal webhook).
//
// Renamed from AdvancePeriodEnd with migration 141: nothing is "advanced" any more.
// The old name described local arithmetic — add an interval to what we had — which
// is exactly the authorship this change removes. The date is Mollie's; we store it.
func (c *Client) AdvanceSchedule(ctx context.Context, orgID string, nextChargeOn billingstate.ChargeDate, lastPaymentAt time.Time) error {
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()
	return advanceScheduleTx(ctx, c.getDB(), orgID, nextChargeOn, lastPaymentAt)
}

// advanceScheduleTx stores Mollie's next charge date and the payment just reconciled, and clears usage_anchor_at with
// it, as updateOrgLastPaymentAtTx does.
func advanceScheduleTx(ctx context.Context, q dbtx, orgID string, nextChargeOn billingstate.ChargeDate, lastPaymentAt time.Time) error {
	query := `UPDATE organization_billing SET next_charge_on = $2, last_payment_at = $3, usage_anchor_at = NULL, updated_at = NOW() WHERE organization_id = $1`
	_, err := q.ExecContext(ctx, query, orgID, nextChargeOn, lastPaymentAt)
	return err
}

// GetOrgIDByCustomerID looks up the organization ID for a billing customer ID.
func (c *Client) GetOrgIDByCustomerID(ctx context.Context, customerID string) (string, error) {
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()

	var orgID string
	err := c.getDB().QueryRowContext(ctx,
		`SELECT organization_id FROM organization_billing WHERE billing_customer_id = $1 LIMIT 1`,
		customerID,
	).Scan(&orgID)
	if err == sql.ErrNoRows {
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("get org id by customer id: %w", err)
	}
	return orgID, nil
}

// GetOrganizationBillingByCustomerID retrieves billing row by customer ID (for webhooks).
func (c *Client) GetOrganizationBillingByCustomerID(ctx context.Context, customerID string) (*OrganizationBilling, error) {
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()

	query := `SELECT` + billingSelectColumns + ` FROM organization_billing WHERE billing_customer_id = $1`
	var b OrganizationBilling
	err := scanBillingRow(&b, func(args ...interface{}) error {
		return c.getDB().QueryRowContext(ctx, query, customerID).Scan(args...)
	})
	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("failed to get organization billing by customer id: %w", err)
	}
	return &b, nil
}

// OrgUsageSubject is one organization the usage checker must consider.
//
// Billing is nil when the org owns sites but has no organization_billing row — a
// typed absence rather than a zero-valued struct, so every consumer has to say what
// it means by it instead of reading 0 as a limit. Four of the six site-owning orgs
// were in exactly that state on 15-08-2026.
type OrgUsageSubject struct {
	OrganizationID string
	Billing        *OrganizationBilling
}

// ListOrgsForUsageMonitoring returns every organization whose pageview usage must be
// metered: all with a billing row, plus every team that has none, whether it owns a site or not.
//
// 🔁 The second half was "every site-OWNING team without a billing row" until 28-11-2026. A team
// with neither dropped out of the pass, and its last measurement stayed in workspace_usage for good:
// Warden showed one team "counted 3d ago" after it deleted its only site, and two teams that never
// added one as "not measured" (an internal note §8). A team
// with no site counts 0 without a ClickHouse read (billing.GetOrgPageviewUsageCH returns before one)
// and 0 raises no notice and no ceiling flag, so it costs one read of its site list per pass. The
// admin list was widened to every team on 06-11-2026 for the same kind of reason
// (ListOrganizationBilling).
//
// The population is a union, and both halves are load-bearing. Metering only billing
// rows misses the orgs that own sites and have never subscribed, so they were never
// iterated, never notified, and could cross a cap without a single signal — the
// triage's "fix notifications before backfilling billing rows, or the silent-drop
// population grows" ordering constraint. Metering only site-owning orgs would drop the
// subscribed-but-siteless org, which is precisely the org in the 15-08-2026 renewal
// incident.
//
// Two queries rather than one LEFT JOIN on purpose: a joined query would have to
// COALESCE every non-nullable billing column to survive the null side, and a column
// added later without a matching COALESCE becomes silently unreadable. This way both
// halves go through billingSelectColumns and scanBillingRow, so a new column reaches
// this path automatically.
//
// The old `WHERE pageview_limit > 0` filter is deliberately gone: a row with an unset
// limit is an org to meter at the free tier, not an org to stop looking at.
// ResolveEntitlement handles the value explicitly (BasisLimitUnset).
//
// The team that holds the demo site is in NEITHER half. Its pageviews are generated by the demo's own
// generator and its one member is a real account: billing mail cannot be muted, so a team metered on
// pageviews nobody counted would be mailed at 80, 90 and 100 per cent and the operators alerted at 100.
// Its grant keeps the figures far from any limit, and this keeps the mail from depending on that grant
// ever being there. A team that is not metered gets no hard-ceiling flag either, which nothing needs:
// ingest answers the demo site's events and stores none. The test is on the team, as OrgHoldsDemoSite's
// is, soft-deleted site or not. (an internal note §5b, E8)
func (c *Client) ListOrgsForUsageMonitoring(ctx context.Context) ([]OrgUsageSubject, error) {
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()

	rows, err := c.getDB().QueryContext(ctx, `SELECT`+billingSelectColumns+`
		FROM organization_billing
		WHERE NOT EXISTS (SELECT 1 FROM sites d WHERE d.organization_id = organization_billing.organization_id AND d.is_demo)`)
	if err != nil {
		return nil, fmt.Errorf("list billing rows for usage monitoring: %w", err)
	}
	defer rows.Close()

	var list []OrgUsageSubject
	for rows.Next() {
		var b OrganizationBilling
		if err := scanBillingRow(&b, rows.Scan); err != nil {
			return nil, fmt.Errorf("scan billing row for usage monitoring: %w", err)
		}
		list = append(list, OrgUsageSubject{OrganizationID: b.OrganizationID, Billing: &b})
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}

	// Every team without a billing row: Pulse's teams, and (as before) any site owner with no team record.
	unbilled, err := c.getDB().QueryContext(ctx, `
		SELECT t.organization_id
		FROM (
			SELECT id AS organization_id FROM organizations
			UNION
			SELECT organization_id FROM sites WHERE organization_id IS NOT NULL
		) t
		WHERE NOT EXISTS (SELECT 1 FROM organization_billing ob WHERE ob.organization_id = t.organization_id)
		  AND NOT EXISTS (SELECT 1 FROM sites d WHERE d.organization_id = t.organization_id AND d.is_demo)`)
	if err != nil {
		return nil, fmt.Errorf("list orgs without billing: %w", err)
	}
	defer unbilled.Close()

	for unbilled.Next() {
		var orgID string
		if err := unbilled.Scan(&orgID); err != nil {
			return nil, fmt.Errorf("scan unbilled org: %w", err)
		}
		list = append(list, OrgUsageSubject{OrganizationID: orgID, Billing: nil})
	}
	return list, unbilled.Err()
}

// GetOrgPageviewUsage returns the count of billable events for all sites in the org within the period [start, end):
// every event, not only pageviews, since 07-11-2026 (ruling D20; the name is from before it). This Postgres leaf
// is the fallback and the tests' oracle: production's events live in ClickHouse (OrgPageviewUsageClickHouseSQL), and
// without its event_name clause this query no longer matches the partial index described below.
//
// Excluded events MUST NOT be billed. `excluded` is set both at ingest (test-traffic
// rules) and retroactively across the whole retention window by internal/pagerules
// reprocessing when a customer edits their page rules. Those events are hidden from
// every dashboard and every stats read path, so billing for them charges for traffic
// the customer cannot see. This count also drives usagechecker -> SetOverLimit, which
// cuts off event ingestion at 100% of plan — so counting excluded events here can
// block a customer's real traffic on the strength of traffic they asked to exclude.
//
// 🔴 Reads the org's site ids first (ListAllSiteIDsByOrganizationID — same population the old
// `INNER JOIN sites` used: a soft-deleted site still inside its grace window included,
// organization_id read live) and binds them as ONE array parameter (`site_id = ANY($1::uuid[])`)
// instead of joining on organization_id (issue #981, measured 04-10-2026). The join forced the
// planner to seq-scan the whole month partition for every org, because organization_id is not a
// column of `events` at all — the join's selectivity on `events` is unknown until it is actually
// run against `sites`, so Postgres picks a Parallel Seq Scan: 6,959 ms / 82,851 buffers for an org
// with 295 matching rows, and it only gets worse through the month. Binding the ids directly lets
// the planner see them AT PLAN TIME, so it chooses an Index Only Scan on the partial index
// idx_events_site_path_time (site_id, path, timestamp) WHERE event_name = 'pageview' AND
// excluded = false AND cerberus_verdict_id IS NULL — the same org, 122 ms. A subquery
// (`ANY(ARRAY(SELECT id FROM sites WHERE organization_id = $1))`) does NOT fix this: the ids are
// still unknown to the planner ahead of execution, so it seq-scans regardless — the array must be
// resolved and bound as a literal parameter before this statement runs.
//
// An org with no sites returns 0 without ever querying events.
//
// FastQueryTimeout covers BOTH statements together, as one ctx: the deadline set here is passed
// into ListAllSiteIDsByOrganizationID, whose own internal withTimeout can only narrow it further,
// never add a second 3s budget on top of this one.
func (c *Client) GetOrgPageviewUsage(ctx context.Context, orgID string, start, end time.Time) (int64, error) {
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()

	siteIDs, err := c.ListAllSiteIDsByOrganizationID(ctx, orgID)
	if err != nil {
		return 0, fmt.Errorf("get org pageview usage: %w", err)
	}
	if len(siteIDs) == 0 {
		return 0, nil
	}

	query := `
		SELECT COUNT(*)
		FROM events e
		WHERE e.site_id = ANY($1::uuid[]) AND e.excluded = false AND e.cerberus_verdict_id IS NULL` + HeldSessionsExcludedPG("e.") + ` AND e.timestamp >= $2 AND e.timestamp < $3
	`
	var count int64
	err = c.getDB().QueryRowContext(ctx, query, pq.Array(siteIDs), start, end).Scan(&count)
	return count, err
}

// GetOrgPageviewUsageRouted is the billing_usage surface's leaf-side entry point into the
// ClickHouse read router (PULSE-236 Track H, plan §2 F1's own "the leaf itself just calls
// routeRead(ctx, pgLeaf, chArm)" shape). The caller (internal/billing's GetOrgPageviewUsageCH) has
// already tagged ctx with analytics.WithSurface("billing_usage") and built chArm — this package
// cannot build chArm itself: chArm's own ClickHouse execution needs *chdash.Client, and chdash
// already imports this package (its own header comment), so internal/database importing chdash (or
// internal/analytics/chread, which embeds one) would cycle. pgLeaf is GetOrgPageviewUsage,
// UNCHANGED — the existing Postgres query is reused verbatim as routeRead's fallback and off-mode
// path, never re-implemented here.
func (c *Client) GetOrgPageviewUsageRouted(ctx context.Context, orgID string, start, end time.Time, chArm func(context.Context) (int64, error)) (int64, error) {
	pgLeaf := func(ctx context.Context) (int64, error) {
		return c.GetOrgPageviewUsage(ctx, orgID, start, end)
	}
	return routeRead(ctx, pgLeaf, chArm)
}

// AdminGrantPlan updates an organization's plan details manually (admin override).
//
// 🔴 It writes grant_expires_on and NEVER next_charge_on (migration 142). The date
// an operator types into the grant form is when the GRANT ENDS; next_charge_on means
// "the date Mollie will charge", is owned by the webhook and the reconciler, and is
// read by CountRenewalOverdue to feed a critical page. Writing one into the other —
// which this function did between migrations 141 and 142 — makes a granted org
// eligible to page ops for a renewal that was never going to happen.
//
// It also does not CLEAR next_charge_on. If the org happens to carry a live Mollie
// subscription, that subscription will still charge on its own schedule, and saying
// otherwise would misstate the provider. Granting a plan is a statement about
// entitlement, not about money movement.
func (c *Client) AdminGrantPlan(ctx context.Context, orgID, planID, interval string, limit int64, grantExpiresOn billingstate.ChargeDate) error {
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()

	if err := c.EnsureOrganizationBillingExists(ctx, orgID); err != nil {
		return err
	}

	query := `
		UPDATE organization_billing
		SET plan_id = $2,
			billing_interval = $3,
			pageview_limit = $4,
			subscription_status = 'active',
			grant_expires_on = $5,
			updated_at = NOW()
		WHERE organization_id = $1
	`
	_, err := c.getDB().ExecContext(ctx, query, orgID, planID, interval, limit, grantExpiresOn)
	if err != nil {
		return fmt.Errorf("failed to grant plan: %w", err)
	}
	return nil
}

// ListOrganizationBilling returns all organizations for admin listing (Warden's Organizations page).
//
// 🔴 EVERY WORKSPACE, since 06-11-2026. The list used to be the organizations that had a billing row or a site, so
// a workspace on the free tier that had not added a site yet (every new sign-up until its first site, and every
// abandoned one) had neither and was missing from Warden, while the People page listed its owner as a member of it
// (an internal note). The set is now Pulse's organizations table, united with the
// two old sources so that a row present only there (no organizations row, which the admin directory tests expect)
// still appears. Dates for a workspace with neither a billing row nor a site are its own, never NOW().
func (c *Client) ListOrganizationBilling(ctx context.Context) ([]*OrganizationBilling, error) {
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()

	query := `
		WITH all_org_ids AS (
			SELECT id AS organization_id FROM organizations
			UNION
			SELECT DISTINCT organization_id FROM organization_billing
			UNION
			SELECT DISTINCT organization_id FROM sites WHERE organization_id IS NOT NULL
		),
		org_site_dates AS (
			SELECT organization_id AS org_id,
				MIN(created_at) AS first_site_created,
				MAX(updated_at) AS last_site_updated
			FROM sites
			WHERE organization_id IS NOT NULL
			GROUP BY organization_id
		)
		SELECT
			a.organization_id,
			COALESCE(ob.billing_customer_id, '') AS billing_customer_id,
			COALESCE(ob.billing_subscription_id, '') AS billing_subscription_id,
			COALESCE(ob.billing_mandate_id, '') AS billing_mandate_id,
			COALESCE(ob.payment_source_id, '') AS payment_source_id,
			COALESCE(ob.cancel_at_period_end, FALSE) AS cancel_at_period_end,
			COALESCE(ob.billing_country, '') AS billing_country,
			COALESCE(ob.vat_id, '') AS vat_id,
			COALESCE(ob.plan_id, 'free') AS plan_id,
			COALESCE(ob.billing_interval, '') AS billing_interval,
			-- A team with no billing row is on the free plan, so its limit is the free plan's (the parameter), never a
			-- number of this query's own: it said 5000 until 28-11-2026, and Warden showed that on every free team.
			COALESCE(ob.pageview_limit, $1) AS pageview_limit,
			COALESCE(ob.subscription_status, '') AS subscription_status,
			ob.next_charge_on,
			ob.grant_expires_on,
			-- 🔴 THE BILLING NAME, AND ONLY THAT (30-08-2026).
			--
			-- This was COALESCE(ob.business_name, ofs.first_site_name, ''), so an
			-- organization with no billing row was reported under the name of its
			-- FIRST SITE. Warden rendered the field under the heading
			-- "Organization", so a team showed under its first site's address.
			--
			-- Two separate defects lived in that one line. The site fallback put a
			-- site's name in a billing field; and COALESCE only skips NULL, so the
			-- pioneer orgs — whose business_name is the empty STRING — never even
			-- reached the fallback and displayed as "Unnamed organization".
			--
			-- 🔁 Corrected 27-09-2026 (PULSE-90): this used to say organization
			-- names live ONLY in ciphera-id and that Warden merges them at read
			-- time. Since Phase 1, Pulse holds its own copy in the
			-- organizations table (a mirror until Phase 5 makes Pulse the
			-- writer instead of ciphera-id — design §7), and since Phase 3 the
			-- admin surface (ListAdminOrgsHandler) reads the team's real name
			-- from THAT table rather than Warden merging ciphera-id's
			-- directory at read time. This column still answers a different
			-- question either way: what the customer typed for their
			-- invoices, never the team's own name. NULLIF keeps "never filled
			-- in" and "" as the same answer rather than two.
			COALESCE(NULLIF(ob.business_name, ''), '') AS business_name,
			ob.last_payment_at,
			ob.odoo_partner_id,
			COALESCE(ob.created_at, osd.first_site_created, o.created_at, NOW()) AS created_at,
			COALESCE(ob.updated_at, osd.last_site_updated, o.updated_at, NOW()) AS updated_at,
			COALESCE(ob.pending_plan_id, '') AS pending_plan_id,
			COALESCE(ob.pending_limit, 0) AS pending_limit,
			COALESCE(ob.pending_interval, '') AS pending_interval,
			COALESCE(ob.last_payment_id, '') AS last_payment_id,
			COALESCE(ob.billing_address, '') AS billing_address,
			COALESCE(ob.billing_city, '') AS billing_city,
			COALESCE(ob.billing_postal_code, '') AS billing_postal_code,
			-- The event meter's own anchor while it is not last_payment_at (migration 326): Warden's list counts the
			-- window the team's Billing page and the usage checker count.
			ob.usage_anchor_at
		FROM all_org_ids a
		LEFT JOIN organization_billing ob ON ob.organization_id = a.organization_id
		LEFT JOIN org_site_dates osd ON osd.org_id = a.organization_id
		LEFT JOIN organizations o ON o.id = a.organization_id
		ORDER BY COALESCE(ob.updated_at, osd.last_site_updated, osd.first_site_created, o.updated_at, o.created_at, '1970-01-01'::timestamptz) DESC
	`
	rows, err := c.getDB().QueryContext(ctx, query, billingstate.FreeEventLimit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var list []*OrganizationBilling
	for rows.Next() {
		var b OrganizationBilling
		var lastPaymentAt, usageAnchorAt sql.NullTime
		err := rows.Scan(
			&b.OrganizationID,
			&b.BillingCustomerID,
			&b.BillingSubscriptionID,
			&b.BillingMandateID,
			&b.PaymentSourceID,
			&b.CancelAtPeriodEnd,
			&b.BillingCountry,
			&b.VatID,
			&b.PlanID,
			&b.BillingInterval,
			&b.PageviewLimit,
			&b.SubscriptionStatus,
			&b.NextChargeOn,
			&b.GrantExpiresOn,
			&b.BusinessName,
			&lastPaymentAt,
			&b.OdooPartnerID,
			&b.CreatedAt,
			&b.UpdatedAt,
			&b.PendingPlanID,
			&b.PendingLimit,
			&b.PendingInterval,
			&b.LastPaymentID,
			&b.BillingAddress,
			&b.BillingCity,
			&b.BillingPostalCode,
			&usageAnchorAt,
		)
		if err != nil {
			return nil, err
		}
		if lastPaymentAt.Valid {
			b.LastPaymentAt = &lastPaymentAt.Time
		}
		if usageAnchorAt.Valid {
			b.UsageAnchorAt = &usageAnchorAt.Time
		}
		b.OnGrant = billingstate.IsGrant(b.PlanID, b.SubscriptionStatus, b.BillingSubscriptionID, !b.GrantExpiresOn.IsZero())
		list = append(list, &b)
	}
	return list, rows.Err()
}

// UpdateCancelAtPeriodEnd sets or clears the cancel intent flag.
func (c *Client) UpdateCancelAtPeriodEnd(ctx context.Context, orgID string, cancel bool) error {
	ctx, cancel2 := withTimeout(ctx, FastQueryTimeout)
	defer cancel2()
	return updateCancelAtPeriodEndTx(ctx, c.getDB(), orgID, cancel)
}

func updateCancelAtPeriodEndTx(ctx context.Context, q dbtx, orgID string, cancel bool) error {
	query := `UPDATE organization_billing SET cancel_at_period_end = $1, updated_at = NOW() WHERE organization_id = $2`
	_, err := q.ExecContext(ctx, query, cancel, orgID)
	return err
}

// UpdatePaymentSourceID updates the active payment source ID.
func (c *Client) UpdatePaymentSourceID(ctx context.Context, orgID, paymentSourceID string) error {
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()

	query := `UPDATE organization_billing SET payment_source_id = $1, updated_at = NOW() WHERE organization_id = $2`
	_, err := c.getDB().ExecContext(ctx, query, paymentSourceID, orgID)
	return err
}

// UpdateOdooPartnerID updates the odoo_partner_id for an organization's billing row.
func (c *Client) UpdateOdooPartnerID(ctx context.Context, orgID string, partnerID int) error {
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()
	_, err := c.getDB().ExecContext(ctx, `UPDATE organization_billing SET odoo_partner_id = $2, updated_at = NOW() WHERE organization_id = $1`, orgID, partnerID)
	if err != nil {
		return fmt.Errorf("update odoo partner id: %w", err)
	}
	return nil
}

// UpdateBillingMandateID sets the Mollie mandate ID on the billing row.
func (c *Client) UpdateBillingMandateID(ctx context.Context, orgID, mandateID string) error {
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()
	return updateBillingMandateIDTx(ctx, c.getDB(), orgID, mandateID)
}

// updateBillingMandateIDTx is every write of billing_mandate_id. 🔑 A different mandate is a different payment method,
// so the card read for the old one (card_expires_on, card_expiry_checked_at, migration 259) is cleared in the same
// statement: a new card stops the "card expires before the next charge" emails at once, and the billing pass reads the
// new mandate on its next run. The same mandate set again (every renewal payment carries it) keeps them, or the fact
// would flip off and on around each charge.
func updateBillingMandateIDTx(ctx context.Context, q dbtx, orgID, mandateID string) error {
	_, err := q.ExecContext(ctx, `
		UPDATE organization_billing
		   SET billing_mandate_id = $1,
		       card_expires_on = CASE WHEN billing_mandate_id IS DISTINCT FROM $1 THEN NULL ELSE card_expires_on END,
		       card_expiry_checked_at = CASE WHEN billing_mandate_id IS DISTINCT FROM $1 THEN NULL ELSE card_expiry_checked_at END,
		       updated_at = NOW()
		 WHERE organization_id = $2`,
		mandateID, orgID)
	return err
}

// upgradeRetryResetSet is the SET list that resets the retry state of a failed upgrade charge (migration 301): no retry
// made, none due, no charge waited on (NULL since migration 329), no failed charge's amount kept (migration 331). The
// marker of an upgrade dropped after its retries (upgrade_retries_ended_at) is not part of it: the drop writes it. Part
// of every statement that clears or replaces the
// pending plan change, so a retry can never charge for a change that no longer stands
// (TestEveryPendingChangeWriteResetsTheUpgradeRetry).
const upgradeRetryResetSet = `upgrade_retries = 0, upgrade_retry_at = NULL, upgrade_payment_id = NULL, upgrade_failed_amount_cents = NULL,`

// renewalRetryResetSet is the SET list that resets Pulse's tries of a failed renewal (migration 308): none used, none
// due, no try waited on, no claim open, no takeover from Mollie (migration 330), no end of the tries recorded (migration
// 331: a failure that ends owes no retries-ended email). Part of every statement that ends the failure: the one that clears
// payment_failed_at (a paid renewal, try or open amount, a new first payment) and the ones that move the team to the
// free plan or record its cancellation, so a try never charges a team whose failure is over or which is leaving
// (TestEveryFailureEndResetsTheRenewalRetries). It ends the failure's open amount and its Pay now with them
// (payNowResetSet, migration 321): nothing is open once the failure is over.
const renewalRetryResetSet = `renewal_retries = 0, renewal_retry_at = NULL, renewal_retry_payment_id = '', renewal_retry_claimed_at = NULL, ` +
	`renewal_takeover_at = NULL, renewal_retries_ended_at = NULL, renewal_retries_ended_notified_at = NULL, ` + payNowResetSet

// payNowResetSet is the SET list that forgets a failure's open amount, its Pay now (migration 321) and Mollie's own retry
// of it (migration 322): no amount known, no Pay now claimed or waited on, no retry of Mollie's recorded. Part of
// renewalRetryResetSet, so every statement that ends a failure ends them too (TestBillingPayNowResetWithEveryFailureEnd).
const payNowResetSet = `open_amount_cents = NULL, open_amount_currency = '', pay_now_payment_id = '', pay_now_started_at = NULL, ` +
	`mollie_retry_payment_id = '',`

// clearPendingChangeSet is the SET list that ends a team's pending plan change, an upgrade's retry state with it. Every
// statement that clears the pending change uses it rather than spelling the columns.
const clearPendingChangeSet = `pending_plan_id = '', pending_limit = 0, pending_interval = '', ` + upgradeRetryResetSet

// setPendingChangeSet is the SET list that stores a new pending change ($2 plan, $3 limit, $4 interval): a new change
// starts with no retry state, whatever an earlier upgrade's retries left.
const setPendingChangeSet = `pending_plan_id = $2, pending_limit = $3, pending_interval = $4, ` + upgradeRetryResetSet

// SetPendingPlanChange stores a pending plan change that will take effect on the next billing cycle.
func (c *Client) SetPendingPlanChange(ctx context.Context, orgID, planID string, limit int64, interval string) error {
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()
	return setPendingPlanChangeTx(ctx, c.getDB(), orgID, planID, limit, interval)
}

// setPendingPlanChangeTx stores a new pending change. A new change starts with no retry state: whatever an earlier
// upgrade's retries left is reset in the same statement (setPendingChangeSet).
func setPendingPlanChangeTx(ctx context.Context, q dbtx, orgID, planID string, limit int64, interval string) error {
	query := `UPDATE organization_billing SET ` + setPendingChangeSet + ` updated_at = NOW() WHERE organization_id = $1`
	_, err := q.ExecContext(ctx, query, orgID, planID, limit, interval)
	if err != nil {
		return fmt.Errorf("set pending plan change: %w", err)
	}
	return nil
}

// ClearPendingPlanChange removes any stored pending plan change for the org, with an upgrade's retry state.
func (c *Client) ClearPendingPlanChange(ctx context.Context, orgID string) error {
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()
	return clearPendingPlanChangeTx(ctx, c.getDB(), orgID)
}

func clearPendingPlanChangeTx(ctx context.Context, q dbtx, orgID string) error {
	query := `UPDATE organization_billing SET ` + clearPendingChangeSet + ` updated_at = NOW() WHERE organization_id = $1`
	_, err := q.ExecContext(ctx, query, orgID)
	if err != nil {
		return fmt.Errorf("clear pending plan change: %w", err)
	}
	return nil
}

// updateLastPaymentIDTx records the Mollie payment ID of the most recent charge.
//
// 🔴 UNEXPORTED DELIBERATELY, as of migration 141. There used to be an exported
// UpdateLastPaymentID, and the renewal skip path was its only caller: it recorded
// the payment id WITHOUT booking the payment, so one column carried two different
// facts — "latest payment seen" and "latest payment reconciled" — and the row read
// as processed when nothing had been. Production showed the result: last_payment_at
// = 15-07 paired with the 15-08 payment's id.
//
// With the only seen-only writer gone, last_payment_id/last_payment_at are written
// exclusively inside the Apply* transactions and mean "latest RECONCILED payment",
// unambiguously. That is what lets the reconciler assert, as an invariant that must
// read permanently zero, that every last_payment_id has a matching invoice mirror.
// Keeping it unexported is what makes the invariant structural rather than a
// convention: there is no longer a way to record a payment without booking it.
//
// A "seen" register already exists and is the claim ledger — every delivered webhook
// leaves a row with a status, attempts and last_error.
func updateLastPaymentIDTx(ctx context.Context, q dbtx, orgID, paymentID string) error {
	if orgID == "" || paymentID == "" {
		return nil
	}
	query := `UPDATE organization_billing SET last_payment_id = $2, updated_at = NOW() WHERE organization_id = $1`
	_, err := q.ExecContext(ctx, query, orgID, paymentID)
	if err != nil {
		return fmt.Errorf("update last payment id: %w", err)
	}
	return nil
}

// SetPaymentFailedAt records when a payment failure was first detected.
func (c *Client) SetPaymentFailedAt(ctx context.Context, orgID string, t time.Time) error {
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()
	return setPaymentFailedAtTx(ctx, c.getDB(), orgID, t)
}

func setPaymentFailedAtTx(ctx context.Context, q dbtx, orgID string, t time.Time) error {
	query := `UPDATE organization_billing SET payment_failed_at = $2, updated_at = NOW() WHERE organization_id = $1 AND payment_failed_at IS NULL`
	_, err := q.ExecContext(ctx, query, orgID, t)
	if err != nil {
		return fmt.Errorf("set payment failed at: %w", err)
	}
	return nil
}

// ClearPaymentFailedAt clears the payment failure timestamp after a successful payment.
func (c *Client) ClearPaymentFailedAt(ctx context.Context, orgID string) error {
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()
	return clearPaymentFailedAtTx(ctx, c.getDB(), orgID)
}

// clearPaymentFailedAtTx ends a team's failed payment: payment_failed_at cleared, and Pulse's tries of the failed renewal
// reset with it (renewalRetryResetSet), so none charges after the failure is settled.
func clearPaymentFailedAtTx(ctx context.Context, q dbtx, orgID string) error {
	query := `UPDATE organization_billing SET payment_failed_at = NULL, ` + renewalRetryResetSet + ` updated_at = NOW() WHERE organization_id = $1 AND payment_failed_at IS NOT NULL`
	_, err := q.ExecContext(ctx, query, orgID)
	if err != nil {
		return fmt.Errorf("clear payment failed at: %w", err)
	}
	return nil
}

// UpdateNextChargeOn updates only the next_charge_on field (used when trimming to
// the calendar month end on a scheduled downgrade).
func (c *Client) UpdateNextChargeOn(ctx context.Context, orgID string, nextChargeOn billingstate.ChargeDate) error {
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()
	return updateNextChargeOnTx(ctx, c.getDB(), orgID, nextChargeOn)
}

func updateNextChargeOnTx(ctx context.Context, q dbtx, orgID string, nextChargeOn billingstate.ChargeDate) error {
	query := `UPDATE organization_billing SET next_charge_on = $2, updated_at = NOW() WHERE organization_id = $1`
	_, err := q.ExecContext(ctx, query, orgID, nextChargeOn)
	if err != nil {
		return fmt.Errorf("update current period end: %w", err)
	}
	return nil
}

// UpdateBillingDetails updates country and VAT ID.
func (c *Client) UpdateBillingDetails(ctx context.Context, orgID, country, vatID string) error {
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()

	query := `UPDATE organization_billing SET billing_country = $1, vat_id = $2, updated_at = NOW() WHERE organization_id = $3`
	_, err := c.getDB().ExecContext(ctx, query, country, vatID, orgID)
	return err
}

// UpdateBillingProfile writes all customer-supplied billing profile fields
// (country, VAT id, business name, address) in a single UPDATE so a checkout
// persists them atomically with a surfaced error, replacing the four
// previously-discarded single-field writes.
//
// It writes no billing email (ruling R138, 07-12-2026): the billing email
// is removed, and invoices go to the team's owner by user id. The column keeps
// what it holds until the step that drops it
// (an internal note, step 6).
func (c *Client) UpdateBillingProfile(ctx context.Context, orgID, country, vatID, businessName, address, city, postalCode string) error {
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()

	const query = `
		UPDATE organization_billing
		SET billing_country = $2,
		    vat_id = $3,
		    business_name = $4,
		    billing_address = $5,
		    billing_city = $6,
		    billing_postal_code = $7,
		    updated_at = NOW()
		WHERE organization_id = $1`
	if _, err := c.getDB().ExecContext(ctx, query, orgID, country, vatID, businessName, address, city, postalCode); err != nil {
		return fmt.Errorf("update billing profile: %w", err)
	}
	return nil
}

// UpdateBillingAddress updates the billing address fields.
func (c *Client) UpdateBillingAddress(ctx context.Context, orgID, address, city, postalCode string) error {
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()

	query := `UPDATE organization_billing SET billing_address = $2, billing_city = $3, billing_postal_code = $4, updated_at = NOW() WHERE organization_id = $1`
	_, err := c.getDB().ExecContext(ctx, query, orgID, address, city, postalCode)
	return err
}

// UpdateInvoiceOdooID stores the Odoo invoice ID and number on a local invoice mirror row.
func (c *Client) UpdateInvoiceOdooID(ctx context.Context, providerPaymentID string, odooID int, number string) error {
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()
	_, err := c.getDB().ExecContext(ctx,
		`UPDATE invoices SET odoo_invoice_id = $2, invoice_number = $3, updated_at = NOW() WHERE provider_payment_id = $1`,
		providerPaymentID, odooID, number)
	return err
}

// UpdateInvoicePDFKey stores the SOS object key for a cached invoice PDF.
func (c *Client) UpdateInvoicePDFKey(ctx context.Context, invoiceID, pdfKey string) error {
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()
	_, err := c.getDB().ExecContext(ctx,
		`UPDATE invoices SET pdf_key = $2, updated_at = NOW() WHERE id = $1`,
		invoiceID, pdfKey)
	return err
}

// ---------- Invoice Mirror ----------

// UpsertInvoiceMirror inserts or updates an invoice mirror row.
//
// billingCountry / vatScenario feed the OSS cross-border threshold sum, and
// odooSyncStatus drives the durable Odoo sync worker: new rows are written
// 'pending' so the worker picks them up; historical / already-synced rows use
// 'synced'. On conflict the sync bookkeeping (attempts, last error, next-attempt,
// email-sent guard) is intentionally NOT reset here — that lifecycle is owned by
// the Mark* methods so a re-upsert of the same payment cannot rewind a sync in
// progress.
func (c *Client) UpsertInvoiceMirror(ctx context.Context, orgID, providerPaymentID string, amountCents, vatCents, totalCents int, currency, status, documentType, billingCountry, vatScenario, odooSyncStatus string, periodStart, periodEnd *time.Time) error {
	return c.UpsertInvoiceMirrorInput(ctx, orgID, InvoiceMirrorInput{
		ProviderPaymentID: providerPaymentID,
		AmountCents:       amountCents,
		VATCents:          vatCents,
		TotalCents:        totalCents,
		Currency:          currency,
		Status:            status,
		DocumentType:      documentType,
		BillingCountry:    billingCountry,
		VATScenario:       vatScenario,
		OdooSyncStatus:    odooSyncStatus,
		PeriodStart:       periodStart,
		PeriodEnd:         periodEnd,
	})
}

// UpsertInvoiceMirrorInput is the struct-taking form.
//
// The positional wrapper above was already carrying fourteen parameters, and
// `source_payment_id` would have made it fifteen — at which point a caller
// transposing two strings is a silent bookkeeping error rather than a compile
// error. The struct already existed for the tx paths; this simply lets everything
// share it.
func (c *Client) UpsertInvoiceMirrorInput(ctx context.Context, orgID string, in InvoiceMirrorInput) error {
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()
	return upsertInvoiceMirrorTx(ctx, c.getDB(), orgID, in)
}

func upsertInvoiceMirrorTx(ctx context.Context, q dbtx, orgID string, in InvoiceMirrorInput) error {
	// A freshly written 'pending' row is due for its first sync attempt immediately,
	// and NULL — not NOW() — is how that is expressed. ListInvoicesDueOdooSync
	// already treats a NULL next-attempt as due (`IS NULL OR <= $1`) and orders it
	// first (NULLS FIRST), so NULL means "no retry schedule yet" under ANY clock.
	// Stamping NOW() here wrote the DATABASE's clock into a column the worker then
	// compares against its OWN process clock: correct only while both ran on one
	// kernel. They no longer do — postgres and the worker are separate pods — so a
	// postgres node a few ms ahead silently excluded rows that were in fact due.
	// The retry schedule is owned solely by the Mark* methods, which write and read
	// in the same (Go) clock domain with a >=1 minute backoff margin.
	//
	// period_start/period_end are nullable; on conflict they update ONLY when the
	// incoming value is non-NULL (COALESCE(EXCLUDED, existing)), so a later refund
	// mirror upsert with NULL periods never clears a period already recorded.
	if in.ProviderPaymentID == "" {
		return nil
	}
	currency := in.Currency
	if currency == "" {
		currency = "EUR"
	}
	// source_payment_id is NULL rather than "" when absent: it means "this row
	// cannot be compared to a payment", and the reconciler must be able to tell
	// that from a real id. An empty string would compare equal to nothing and
	// read as a clean bill.
	var sourcePayment any
	if in.SourcePaymentID != "" {
		sourcePayment = in.SourcePaymentID
	}
	// NULL for an ordinary single-line invoice; never cleared by a later upsert of the same payment.
	var discountNet any
	if in.DiscountNetCents < 0 {
		discountNet = in.DiscountNetCents
	}
	query := `
		INSERT INTO invoices (
			org_id, provider_payment_id, amount_cents, vat_cents, total_cents, currency, status, document_type,
			billing_country, vat_scenario, odoo_sync_status,
			odoo_next_attempt_at,
			period_start, period_end, source_payment_id, discount_net_cents,
			created_at, updated_at)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11,
			NULL,
			$12, $13, $14, $15,
			NOW(), NOW())
		ON CONFLICT (provider_payment_id) DO UPDATE SET
			amount_cents = EXCLUDED.amount_cents,
			vat_cents = EXCLUDED.vat_cents,
			total_cents = EXCLUDED.total_cents,
			currency = EXCLUDED.currency,
			status = EXCLUDED.status,
			document_type = EXCLUDED.document_type,
			billing_country = EXCLUDED.billing_country,
			vat_scenario = EXCLUDED.vat_scenario,
			period_start = COALESCE(EXCLUDED.period_start, invoices.period_start),
			period_end = COALESCE(EXCLUDED.period_end, invoices.period_end),
			source_payment_id = COALESCE(EXCLUDED.source_payment_id, invoices.source_payment_id),
			discount_net_cents = COALESCE(EXCLUDED.discount_net_cents, invoices.discount_net_cents),
			updated_at = NOW()
	`
	_, err := q.ExecContext(ctx, query, orgID, in.ProviderPaymentID, in.AmountCents, in.VATCents, in.TotalCents,
		currency, in.Status, in.DocumentType, in.BillingCountry, in.VATScenario, in.OdooSyncStatus,
		in.PeriodStart, in.PeriodEnd, sourcePayment, discountNet)
	if err != nil {
		return fmt.Errorf("upsert invoice mirror: %w", err)
	}
	return nil
}

// GetInvoiceMirrors returns invoice mirrors for an organization, newest first.
func (c *Client) GetInvoiceMirrors(ctx context.Context, orgID string) ([]InvoiceMirror, error) {
	ctx, cancel := withTimeout(ctx, MediumQueryTimeout)
	defer cancel()

	query := `
		SELECT ` + invoiceMirrorColumns + `
		FROM invoices
		WHERE org_id = $1
		ORDER BY created_at DESC
		LIMIT 50
	`
	rows, err := c.getDB().QueryContext(ctx, query, orgID)
	if err != nil {
		return nil, fmt.Errorf("get invoice mirrors: %w", err)
	}
	defer rows.Close()

	var mirrors []InvoiceMirror
	for rows.Next() {
		m, err := scanInvoiceMirror(rows.Scan)
		if err != nil {
			return nil, fmt.Errorf("scan invoice mirror: %w", err)
		}
		mirrors = append(mirrors, m)
	}
	return mirrors, rows.Err()
}

// invoiceMirrorColumns is the canonical column list for InvoiceMirror scans.
const invoiceMirrorColumns = `id, org_id, provider_payment_id, amount_cents, vat_cents, total_cents, currency, status, invoice_number, document_type, odoo_invoice_id, pdf_key, created_at, updated_at, billing_country, vat_scenario, odoo_sync_status, odoo_sync_attempts, odoo_sync_last_error, odoo_next_attempt_at, invoice_email_sent_at, invoice_email_status, invoice_email_attempts, invoice_email_last_error, invoice_email_claimed_at, period_start, period_end, source_payment_id, discount_net_cents`

// scanInvoiceMirror scans one invoice-mirror row (columns in invoiceMirrorColumns order).
func scanInvoiceMirror(scanFn func(...interface{}) error) (InvoiceMirror, error) {
	var m InvoiceMirror
	var invoiceNumber sql.NullString
	var odooInvoiceID sql.NullInt32
	var odooNextAttemptAt, invoiceEmailSentAt sql.NullTime
	var invoiceEmailClaimedAt sql.NullTime
	var periodStart, periodEnd sql.NullTime
	var sourcePaymentID sql.NullString
	var discountNet sql.NullInt64
	err := scanFn(
		&m.ID, &m.OrgID, &m.ProviderPaymentID, &m.AmountCents, &m.VATCents, &m.TotalCents,
		&m.Currency, &m.Status, &invoiceNumber, &m.DocumentType, &odooInvoiceID, &m.PDFKey,
		&m.CreatedAt, &m.UpdatedAt,
		&m.BillingCountry, &m.VATScenario, &m.OdooSyncStatus, &m.OdooSyncAttempts, &m.OdooSyncLastError,
		&odooNextAttemptAt, &invoiceEmailSentAt,
		&m.InvoiceEmailStatus, &m.InvoiceEmailAttempts, &m.InvoiceEmailLastError, &invoiceEmailClaimedAt,
		&periodStart, &periodEnd, &sourcePaymentID, &discountNet,
	)
	if err != nil {
		return m, err
	}
	m.DiscountNetCents = int(discountNet.Int64)
	// NULL becomes "", which the wire type documents as "cannot be linked" —
	// never "linked to nothing".
	m.SourcePaymentID = sourcePaymentID.String
	if invoiceEmailClaimedAt.Valid {
		m.InvoiceEmailClaimedAt = &invoiceEmailClaimedAt.Time
	}
	if invoiceNumber.Valid {
		m.InvoiceNumber = &invoiceNumber.String
	}
	if odooInvoiceID.Valid {
		m.OdooInvoiceID = int(odooInvoiceID.Int32)
	}
	if odooNextAttemptAt.Valid {
		m.OdooNextAttemptAt = &odooNextAttemptAt.Time
	}
	if invoiceEmailSentAt.Valid {
		m.InvoiceEmailSentAt = &invoiceEmailSentAt.Time
	}
	if periodStart.Valid {
		m.PeriodStart = &periodStart.Time
	}
	if periodEnd.Valid {
		m.PeriodEnd = &periodEnd.Time
	}
	return m, nil
}

// GetInvoiceMirror returns a single invoice mirror by ID and org ID.
func (c *Client) GetInvoiceMirror(ctx context.Context, orgID, invoiceID string) (*InvoiceMirror, error) {
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()

	m, err := scanInvoiceMirror(func(args ...interface{}) error {
		return c.getDB().QueryRowContext(ctx,
			`SELECT `+invoiceMirrorColumns+` FROM invoices WHERE id = $1 AND org_id = $2`,
			invoiceID, orgID,
		).Scan(args...)
	})
	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("get invoice mirror: %w", err)
	}
	return &m, nil
}

// GetInvoiceMirrorByPaymentID returns a single invoice mirror by its provider
// payment ID (the Mollie payment/refund id). Returns nil, nil when no row.
// Used by the post-commit Odoo sync pipeline to resolve the local invoices.id
// of a mirror row written inside a composite billing transaction.
func (c *Client) GetInvoiceMirrorByPaymentID(ctx context.Context, providerPaymentID string) (*InvoiceMirror, error) {
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()

	m, err := scanInvoiceMirror(func(args ...interface{}) error {
		return c.getDB().QueryRowContext(ctx,
			`SELECT `+invoiceMirrorColumns+` FROM invoices WHERE provider_payment_id = $1`,
			providerPaymentID,
		).Scan(args...)
	})
	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("get invoice mirror by payment id: %w", err)
	}
	return &m, nil
}

// HasCreditNoteForRefund reports whether ONE Mollie refund is already booked.
//
// 🔴 IT KEYS ON THE REFUND ID, WHICH IS THE ENTIRE POINT. Its predecessor
// (HasCreditNoteForPayment) asked whether the PAYMENT had any credit note at
// all, so the second refund on a payment matched the first one's row and was
// silently dropped — and its `LIKE 'refund_' || $1 || '_%'` arm additionally
// matched a downgrade's own key, so after any proration refund even the FIRST
// manual refund on that payment was dropped.
//
// Equality on an exact key, so there is no pattern to mis-build. (The old
// predicate was also wrong on its own terms: `_` is a LIKE wildcard and was
// never escaped.)
func (c *Client) HasCreditNoteForRefund(ctx context.Context, refundID string) (bool, error) {
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()
	var exists bool
	err := c.getDB().QueryRowContext(ctx,
		`SELECT EXISTS(
			SELECT 1 FROM invoices
			WHERE document_type = 'credit_note'
			  AND provider_payment_id = 'refund_in_' || $1
		)`,
		refundID).Scan(&exists)
	if err != nil {
		return false, fmt.Errorf("has credit note for refund: %w", err)
	}
	return exists, nil
}

// SumCreditNotesForPayment totals what has been booked back against one payment,
// as a POSITIVE number of cents.
//
// Credit notes are stored negative, so this negates the sum: the caller compares
// it to Mollie's cumulative `amountRefunded`, which is positive. Returns 0 when
// nothing has been credited, which is the correct comparison value rather than a
// missing one.
//
// This is what makes refund drift DETECTABLE. Until now the reconciler checked
// charges only and never fetched refund data at all, so a refund that happened at
// Mollie and was never mirrored could not be found by anything in the estate.
func (c *Client) SumCreditNotesForPayment(ctx context.Context, sourcePaymentID string) (int64, error) {
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()
	var total sql.NullInt64
	err := c.getDB().QueryRowContext(ctx,
		`SELECT -COALESCE(SUM(total_cents), 0) FROM invoices
		  WHERE document_type = 'credit_note' AND source_payment_id = $1`,
		sourcePaymentID).Scan(&total)
	if err != nil {
		return 0, fmt.Errorf("sum credit notes for payment: %w", err)
	}
	return total.Int64, nil
}

// ── refund intents (migration 173) ───────────────────────────────────────────
//
// 🔴 WHAT PULSE KNOWS IT ASKED MOLLIE TO DO. Before this table, pulse issued a
// refund and forgot it: `invoices` holds charges and credit notes, and a credit
// note is only written when Mollie SETTLES and calls the webhook back. So
// "is money already on its way out of this payment?" had no answer, and the
// refundable arithmetic read the full charge for the entire pending window.

// RefundIntent is one refund Mollie accepted, as pulse recorded it at the
// moment of issue.
type RefundIntent struct {
	RefundID        string     `json:"refund_id"`
	OrgID           string     `json:"org_id"`
	SourcePaymentID string     `json:"source_payment_id"`
	AmountCents     int64      `json:"amount_cents"`
	Currency        string     `json:"currency"`
	Reason          string     `json:"reason,omitempty"`
	IssuedAt        time.Time  `json:"issued_at"`
	SettledAt       *time.Time `json:"settled_at,omitempty"`
	FailedAt        *time.Time `json:"failed_at,omitempty"`
}

// InsertRefundIntent records a refund Mollie has just accepted.
//
// ⚠️ ON CONFLICT DO NOTHING, keyed on Mollie's refund id: the caller may be
// retried, and a second row for one refund would double-count against the
// payment and make it look un-refundable forever.
func (c *Client) InsertRefundIntent(ctx context.Context, in RefundIntent, actorID *string) error {
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()
	currency := in.Currency
	if currency == "" {
		currency = "EUR"
	}
	_, err := c.getDB().ExecContext(ctx,
		`INSERT INTO refund_intents
		   (refund_id, org_id, source_payment_id, amount_cents, currency, reason, actor_id)
		 VALUES ($1,$2,$3,$4,$5,NULLIF($6,''),$7)
		 ON CONFLICT (refund_id) DO NOTHING`,
		in.RefundID, in.OrgID, in.SourcePaymentID, in.AmountCents, currency, in.Reason, actorID)
	if err != nil {
		return fmt.Errorf("insert refund intent: %w", err)
	}
	return nil
}

// SumInFlightRefundsForPayment totals the refunds issued against a payment that
// have neither settled nor failed.
//
// 🔑 This is the half `SumCreditNotesForPayment` cannot see, and adding the two
// is what makes "how much is left on this payment" true DURING the pending
// window rather than only after it.
func (c *Client) SumInFlightRefundsForPayment(ctx context.Context, sourcePaymentID string) (int64, error) {
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()
	var total sql.NullInt64
	err := c.getDB().QueryRowContext(ctx,
		`SELECT COALESCE(SUM(amount_cents), 0) FROM refund_intents
		  WHERE source_payment_id = $1 AND settled_at IS NULL AND failed_at IS NULL`,
		sourcePaymentID).Scan(&total)
	if err != nil {
		return 0, fmt.Errorf("sum in-flight refunds: %w", err)
	}
	return total.Int64, nil
}

// SettleRefundIntent marks an intent settled once its credit note is booked.
//
// ⚠️ Idempotent and NOT an error when it matches nothing: a refund made in the
// Mollie dashboard has no intent row here, and its webhook must still book the
// credit note. A missing intent means "pulse did not issue this", not "failure".
//
// 🔑 IT REPORTS WHETHER IT MATCHED, and that boolean is the only way to tell a
// refund PULSE ISSUED from one made in the Mollie dashboard. An intent exists
// only for refunds pulse issued itself, so "settled a row" means "this was
// ours". That distinction did not exist before migration 173, which is why the
// unreconciled alert had to treat every refund as suspicious.
func (c *Client) SettleRefundIntent(ctx context.Context, refundID string) (bool, error) {
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()
	res, err := c.getDB().ExecContext(ctx,
		`UPDATE refund_intents SET settled_at = NOW()
		  WHERE refund_id = $1 AND settled_at IS NULL AND failed_at IS NULL`, refundID)
	if err != nil {
		return false, fmt.Errorf("settle refund intent: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		// The UPDATE succeeded; we simply cannot tell whether it matched. Report
		// "not ours" — the conservative answer, because it keeps the refund in
		// the alerting path rather than quietly excusing it.
		return false, nil
	}
	return n > 0, nil
}

// FailRefundIntent marks an intent failed.
//
// 🔴 A FAILED REFUND MOVED NO MONEY, so it must stop being subtracted — an
// intent left in flight forever would make the payment permanently
// un-refundable, which is the mirror image of the defect this table fixes.
func (c *Client) FailRefundIntent(ctx context.Context, refundID string) error {
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()
	_, err := c.getDB().ExecContext(ctx,
		`UPDATE refund_intents SET failed_at = NOW()
		  WHERE refund_id = $1 AND settled_at IS NULL AND failed_at IS NULL`, refundID)
	if err != nil {
		return fmt.Errorf("fail refund intent: %w", err)
	}
	return nil
}

// CountInFlightRefundIntents returns how many refunds are unsettled across the
// estate and the age of the oldest, for the ops gauges.
//
// 🔴 A refund that never settles is money that left the business with no
// creditnota behind it, and NOTHING else can see it: `invoices` has no row until
// settlement, so every other billing check reads a clean estate.
func (c *Client) CountInFlightRefundIntents(ctx context.Context) (int, time.Duration, error) {
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()
	var n int
	var oldest sql.NullFloat64
	err := c.getDB().QueryRowContext(ctx,
		`SELECT COUNT(*), MAX(EXTRACT(EPOCH FROM (NOW() - issued_at)))
		   FROM refund_intents
		  WHERE settled_at IS NULL AND failed_at IS NULL`).Scan(&n, &oldest)
	if err != nil {
		return 0, 0, fmt.Errorf("count in-flight refund intents: %w", err)
	}
	if !oldest.Valid {
		return n, 0, nil
	}
	return n, time.Duration(oldest.Float64 * float64(time.Second)), nil
}

// ListInFlightRefunds returns an organization's unsettled refunds, newest first,
// so an operator can SEE that money is already on its way out rather than
// inferring it from a row that is not there yet.
func (c *Client) ListInFlightRefunds(ctx context.Context, orgID string) ([]RefundIntent, error) {
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()
	rows, err := c.getDB().QueryContext(ctx,
		`SELECT refund_id, org_id, source_payment_id, amount_cents, currency,
		        COALESCE(reason,''), issued_at
		   FROM refund_intents
		  WHERE org_id = $1 AND settled_at IS NULL AND failed_at IS NULL
		  ORDER BY issued_at DESC`, orgID)
	if err != nil {
		return nil, fmt.Errorf("list in-flight refunds: %w", err)
	}
	defer rows.Close()
	out := []RefundIntent{}
	for rows.Next() {
		var r RefundIntent
		if err := rows.Scan(&r.RefundID, &r.OrgID, &r.SourcePaymentID, &r.AmountCents,
			&r.Currency, &r.Reason, &r.IssuedAt); err != nil {
			return nil, fmt.Errorf("scan in-flight refund: %w", err)
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// GetInvoiceTotalByPaymentID returns the total_cents for an invoice identified
// by its Mollie payment ID. Returns 0 if no matching invoice exists.
func (c *Client) GetInvoiceTotalByPaymentID(ctx context.Context, providerPaymentID string) (int, error) {
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()

	var totalCents int
	err := c.getDB().QueryRowContext(ctx,
		`SELECT total_cents FROM invoices WHERE provider_payment_id = $1 AND document_type = 'invoice'`,
		providerPaymentID,
	).Scan(&totalCents)
	if err == sql.ErrNoRows {
		return 0, nil
	}
	if err != nil {
		return 0, fmt.Errorf("get invoice total by payment id: %w", err)
	}
	return totalCents, nil
}

// ---------- Invoice Anonymization (GDPR) ----------

// ---------- Observability aggregates (billing observability, design §2) ----------
//
// Plain read-only aggregates the billing workers sample each tick to publish the
// backlog/subscription gauges. They report only the states the alerts care about
// (pending/failed invoices, the fixed subscription-status set) and are safe to run
// on the hot ticker path — each is a single indexed COUNT/MIN.

// CountInvoicesByOdooSyncStatus returns the number of invoice-mirror rows whose
// Odoo sync is still outstanding, keyed by odoo_sync_status. Only the alertable
// states are reported: 'pending' and 'failed'. A state with no rows is present in
// the map with a zero count, so the caller can Set the gauge to 0 rather than
// leaving a stale non-zero sample when a backlog drains.
func (c *Client) CountInvoicesByOdooSyncStatus(ctx context.Context) (map[string]int, error) {
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()

	counts := map[string]int{"pending": 0, "failed": 0}
	const q = `
		SELECT odoo_sync_status, COUNT(*)
		FROM invoices
		WHERE odoo_sync_status IN ('pending', 'failed')
		GROUP BY odoo_sync_status`
	rows, err := c.getDB().QueryContext(ctx, q)
	if err != nil {
		return nil, fmt.Errorf("count invoices by odoo sync status: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var status string
		var n int
		if err := rows.Scan(&status, &n); err != nil {
			return nil, fmt.Errorf("scan invoice sync count: %w", err)
		}
		counts[status] = n
	}
	return counts, rows.Err()
}

// OldestPendingOdooSyncAge returns how long the oldest outstanding (pending or
// failed) invoice-mirror row has been waiting, measured from its created_at.
// Returns 0 when there is no backlog, so the gauge reads 0 on an empty queue.
func (c *Client) OldestPendingOdooSyncAge(ctx context.Context) (time.Duration, error) {
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()

	// COALESCE the MIN to now() so an empty queue yields a zero age rather than
	// NULL; EXTRACT gives whole+fractional seconds as a float we round to a Duration.
	const q = `
		SELECT EXTRACT(EPOCH FROM (NOW() - COALESCE(MIN(created_at), NOW())))
		FROM invoices
		WHERE odoo_sync_status IN ('pending', 'failed')`
	var seconds float64
	if err := c.getDB().QueryRowContext(ctx, q).Scan(&seconds); err != nil {
		return 0, fmt.Errorf("oldest pending odoo sync age: %w", err)
	}
	if seconds < 0 {
		seconds = 0
	}
	return time.Duration(seconds * float64(time.Second)), nil
}

// CountOrgSubscriptionsByStatus returns the number of organization_billing rows by
// subscription_status. The empty-string status (a free/never-subscribed org) is
// remapped to the 'none' key so it matches the pulse_billing_subscriptions{status}
// label set. Every CHECK-constrained status is present with a zero count so a
// drained state resets its gauge instead of holding a stale value.
func (c *Client) CountOrgSubscriptionsByStatus(ctx context.Context) (map[string]int, error) {
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()

	counts := map[string]int{"none": 0, "active": 0, "trialing": 0, "past_due": 0, "canceled": 0}
	const q = `
		SELECT subscription_status, COUNT(*)
		FROM organization_billing
		GROUP BY subscription_status`
	rows, err := c.getDB().QueryContext(ctx, q)
	if err != nil {
		return nil, fmt.Errorf("count org subscriptions by status: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var status string
		var n int
		if err := rows.Scan(&status, &n); err != nil {
			return nil, fmt.Errorf("scan subscription status count: %w", err)
		}
		if status == "" {
			status = "none"
		}
		counts[status] = n
	}
	return counts, rows.Err()
}

// HasCompletedClaim reports whether the claim ledger holds a DONE row for a
// payment id, in any event type.
//
// It backs the webhook response contract (design D4): a 2xx to a payment provider
// means "durably accepted", and every 2xx must therefore be attributable to one of
// three doors — a completed claim, a duplicate the ledger already recorded as done,
// or a member of the enumerated safe-ignore list. This answers the first two from
// the durable record rather than from what the handler says about itself, which is
// what makes the check survive a handler that is wrong.
func (c *Client) HasCompletedClaim(ctx context.Context, paymentID string) (bool, error) {
	if paymentID == "" {
		return false, nil
	}
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()

	const q = `SELECT EXISTS (
		SELECT 1 FROM billing_webhook_events
		WHERE payment_id = $1 AND status = $2)`
	var ok bool
	if err := c.getDB().QueryRowContext(ctx, q, paymentID, billingstate.WebhookDone).Scan(&ok); err != nil {
		return false, fmt.Errorf("has completed claim: %w", err)
	}
	return ok, nil
}

// RenewalOverdueSQLPredicate is the SQL form of "this subscription's charge is
// overdue", exported so a test can prove it agrees with the Go definition
// (billing.IsScheduleOverdue) at the boundary. $1 is `now`, $2 the grace period.
//
// 🔴 The `AT TIME ZONE 'UTC'` is load-bearing and must not be simplified to
// `next_charge_on::timestamptz`. That cast resolves through the SESSION's TimeZone
// setting, so the same row would be overdue or not depending on how the connection
// was configured — a schedule re-anchored by a setting, which is the exact defect
// class (daily_stats, 07-08-2026) this column was introduced to end. `(date + 1)`
// gives the day AFTER the charge date; interpreting that midnight as UTC is the end
// of the charge day, matching ChargeDate.DueAt to within a second.
const RenewalOverdueSQLPredicate = `
		  next_charge_on IS NOT NULL
		  AND ((next_charge_on + 1)::timestamp AT TIME ZONE 'UTC') + $2::interval <= $1`

// GrantExpiredSQLPredicate is the SQL form of "this manual grant has run out",
// exported so a test can prove it agrees with the Go definition at the boundary.
// $1 is `now`.
//
// 🔴 The `AT TIME ZONE 'UTC'` is load-bearing for the same reason it is in
// RenewalOverdueSQLPredicate, and must not be simplified to
// `grant_expires_on::timestamptz`: that cast resolves through the SESSION's TimeZone,
// so whether a grant had expired would depend on how the connection was configured.
//
// `(date + 1)` is the day AFTER the grant's last day; interpreting that midnight as
// UTC is therefore the first instant the grant is no longer running. A grant "runs
// to" its date inclusively — an operator typing 2027-04-27 means the 27th is covered
// — so expiry begins on the 28th, not at 00:00 on the 27th.
//
// There is no grace period here, deliberately. A renewal grace exists because a
// provider's charge can legitimately land hours late; a calendar date an operator
// typed does not drift.
const GrantExpiredSQLPredicate = `
		  grant_expires_on IS NOT NULL
		  AND ((grant_expires_on + 1)::timestamp AT TIME ZONE 'UTC') <= $1`

// CountExpiredGrants returns the number of organizations still running on a manual
// grant whose end date has passed.
//
// It exists so an expired grant nobody was told about is VISIBLE rather than enforced.
// Since 06-11-2026 (migration 252) a grant whose end was announced a week before (the
// billing_plan_ending email, grant_end_notice_for) ends on its own the day after its last
// day (EndNoticedGrants, run before this count in the same pass), so it is never counted
// here. One nobody was told about is still never downgraded: silently dropping a customer
// to the free tier on a date nobody re-read is a worse failure than carrying a grant a
// week too long. This counts those; a human decides.
//
// "Still running on a grant" is next_charge_on IS NULL — no scheduled charge — which
// is the same predicate migration 142's backfill used. An org that has since started
// paying has a schedule and is excluded, without its historical grant date being
// destroyed to achieve that. Canceled and free orgs are excluded by the status check:
// a grant that lapsed on an org already back on the free tier costs nothing and is
// not worth an operator's attention.
func (c *Client) CountExpiredGrants(ctx context.Context, now time.Time) (int, error) {
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()

	const q = `
		SELECT COUNT(*)
		FROM organization_billing
		WHERE subscription_status = 'active'
		  AND next_charge_on IS NULL
		  AND ` + GrantExpiredSQLPredicate
	var n int
	if err := c.getDB().QueryRowContext(ctx, q, now).Scan(&n); err != nil {
		return 0, fmt.Errorf("count expired grants: %w", err)
	}
	return n, nil
}

// CountRenewalOverdue returns the number of orgs whose subscription should have
// charged but has not: subscription_status='active', a non-empty Mollie
// subscription id, and a next_charge_on whose day ended more than the grace period
// ago. A stuck renewal shows up as a non-zero gauge.
//
// Repointed from current_period_end to next_charge_on with migration 141. The old
// column carried the checkout's time-of-day — an instant Pulse invented — so this
// count was anchored to a boundary that could be ~24h away from the one Mollie
// actually charges on. It is still the ONLY detector for the charge that never
// happened at all, which leaves no local payment trace for the reconciler's tiers
// to find, so it stays alongside them rather than being replaced by them.
func (c *Client) CountRenewalOverdue(ctx context.Context, now time.Time, grace time.Duration) (int, error) {
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()

	const q = `
		SELECT COUNT(*)
		FROM organization_billing
		WHERE subscription_status = 'active'
		  AND billing_subscription_id <> ''
		  AND ` + RenewalOverdueSQLPredicate
	var n int
	if err := c.getDB().QueryRowContext(ctx, q, now, grace.String()).Scan(&n); err != nil {
		return 0, fmt.Errorf("count renewal overdue: %w", err)
	}
	return n, nil
}

// ---------- Reconciliation (design D5) ----------

// CountChargedButUnbooked returns the number of organizations whose
// last_payment_id has no matching invoices row: money we recorded receiving and
// never booked.
//
// This is TIER 1 of the money invariant — local evidence only, no provider call,
// so it still runs during a Mollie outage, which is exactly when tier 2 cannot.
// It is true from the moment the webhook handler returns rather than waiting on a
// deadline, which is what collapses detection latency: against the 15-08-2026
// incident the skip path wrote last_payment_id at 02:50:24, so this would have been
// non-zero from 02:50 and flagged on the 03:xx tick — versus ~17-08 12:24 for the
// renewal-overdue rule, which is anchored to period end.
//
// 🔴 After the seen-only writer was removed (UpdateLastPaymentID is unexported and
// last_payment_id is written only inside the Apply* transactions, alongside the
// invoice mirror), this must read PERMANENTLY ZERO. That is what makes it a good
// invariant: any non-zero is a write-path regression — some path recording a payment
// without booking it.
//
// An empty last_payment_id is excluded, not counted: it means "no payment recorded",
// which is the correct state for a grant. Both pioneer rows are in it.
func (c *Client) CountChargedButUnbooked(ctx context.Context) (int, error) {
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()

	const q = `
		SELECT COUNT(*)
		FROM organization_billing ob
		WHERE ob.last_payment_id IS NOT NULL
		  AND ob.last_payment_id <> ''
		  AND NOT EXISTS (
			SELECT 1 FROM invoices i WHERE i.provider_payment_id = ob.last_payment_id
		  )`
	var n int
	if err := c.getDB().QueryRowContext(ctx, q).Scan(&n); err != nil {
		return 0, fmt.Errorf("count charged but unbooked: %w", err)
	}
	return n, nil
}

// ListChargedButUnbooked returns the org ids and payment ids behind
// CountChargedButUnbooked, for the log line an operator actually needs. Bounded so
// a systemic regression cannot produce an unbounded log write.
func (c *Client) ListChargedButUnbooked(ctx context.Context, limit int) (map[string]string, error) {
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()

	const q = `
		SELECT ob.organization_id, ob.last_payment_id
		FROM organization_billing ob
		WHERE ob.last_payment_id IS NOT NULL
		  AND ob.last_payment_id <> ''
		  AND NOT EXISTS (
			SELECT 1 FROM invoices i WHERE i.provider_payment_id = ob.last_payment_id
		  )
		ORDER BY ob.updated_at DESC
		LIMIT $1`
	rows, err := c.getDB().QueryContext(ctx, q, limit)
	if err != nil {
		return nil, fmt.Errorf("list charged but unbooked: %w", err)
	}
	defer rows.Close()

	out := make(map[string]string)
	for rows.Next() {
		var orgID, paymentID string
		if err := rows.Scan(&orgID, &paymentID); err != nil {
			return nil, err
		}
		out[orgID] = paymentID
	}
	return out, rows.Err()
}

// ReconcileSubject is one organization the reconciler sweeps.
type ReconcileSubject struct {
	OrganizationID     string
	BillingCustomerID  string
	SubscriptionID     string
	SubscriptionStatus string
	// CancelAtPeriodEnd: the team cancelled and keeps its plan to the period's end. Its Mollie subscription is
	// cancelled at the click, so an ended subscription is expected for it.
	CancelAtPeriodEnd bool
	NextChargeOn      billingstate.ChargeDate
}

// ListReconcileSubjects returns every organization carrying a billing customer id.
//
// ALL of them, deliberately — not just active subscriptions. A canceled org's
// captured payment still needs an invoice, and a monitor narrower than its subject
// is a standing failure mode in this codebase (a drift check built with a 14-day
// window against 90 days of convictions; a retirement published while the retired
// rule was still convicting). Filtering here would make the sweep silently blind to
// the population most likely to have a stranded payment.
func (c *Client) ListReconcileSubjects(ctx context.Context) ([]ReconcileSubject, error) {
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()

	const q = `
		SELECT organization_id,
		       COALESCE(billing_customer_id, ''),
		       COALESCE(billing_subscription_id, ''),
		       COALESCE(subscription_status, ''),
		       COALESCE(cancel_at_period_end, false),
		       next_charge_on
		FROM organization_billing
		WHERE billing_customer_id IS NOT NULL AND billing_customer_id <> ''
		ORDER BY organization_id`
	rows, err := c.getDB().QueryContext(ctx, q)
	if err != nil {
		return nil, fmt.Errorf("list reconcile subjects: %w", err)
	}
	defer rows.Close()

	var out []ReconcileSubject
	for rows.Next() {
		var s ReconcileSubject
		if err := rows.Scan(&s.OrganizationID, &s.BillingCustomerID, &s.SubscriptionID,
			&s.SubscriptionStatus, &s.CancelAtPeriodEnd, &s.NextChargeOn); err != nil {
			return nil, fmt.Errorf("scan reconcile subject: %w", err)
		}
		out = append(out, s)
	}
	return out, rows.Err()
}

// PaymentsWithoutInvoice returns which of the given provider payment ids have no
// invoices row. One query rather than N, so the sweep's DB cost does not grow with
// a customer's payment history.
func (c *Client) PaymentsWithoutInvoice(ctx context.Context, paymentIDs []string) ([]string, error) {
	if len(paymentIDs) == 0 {
		return nil, nil
	}
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()

	const q = `
		SELECT p.id
		FROM unnest($1::text[]) AS p(id)
		WHERE NOT EXISTS (SELECT 1 FROM invoices i WHERE i.provider_payment_id = p.id)`
	rows, err := c.getDB().QueryContext(ctx, q, pq.Array(paymentIDs))
	if err != nil {
		return nil, fmt.Errorf("payments without invoice: %w", err)
	}
	defer rows.Close()

	var missing []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		missing = append(missing, id)
	}
	return missing, rows.Err()
}
