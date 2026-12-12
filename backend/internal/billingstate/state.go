// Package billingstate holds the subscription state-machine vocabulary as plain
// string constants: the allowed subscription_status values, webhook claim-ledger
// event types, and claim-ledger statuses.
//
// It is a dependency-free leaf package on purpose. The database layer references
// these constants inside the composite billing transactions, and the api/billing
// layers reference them when dispatching webhooks and computing transitions.
// Keeping them here (rather than in internal/billing) avoids an import cycle:
// internal/database must never import internal/billing.
//
// State machine (design 15-07-2026-billing-hardening §2):
//
//	'' (never subscribed) ── first payment ──▶ active
//	active ── renewal paid ──▶ active
//	active ── payment failed ──▶ past_due
//	past_due ── any payment ──▶ active (a renewal, or the open amount paid at a card change)
//	past_due ── dunning expiry (worker) ──▶ canceled
//	active + cancel_at_period_end ── worker at cancel_effective_at ──▶ canceled
//	active ── immediate cancel / chargeback ──▶ canceled
//	canceled ── new checkout ──▶ active (via first-payment webhook)
//
// Legacy 'trialing' is permitted by the DB CHECK and treated as active by callers.
package billingstate

// Subscription status values (organization_billing.subscription_status).
const (
	// StatusNever is the zero value: the org has never held a paid subscription.
	StatusNever = ""
	// StatusActive: a live, paid subscription (legacy 'trialing' is treated as active).
	StatusActive = "active"
	// StatusTrialing is a legacy value retained for back-compat; treated as active.
	StatusTrialing = "trialing"
	// StatusPastDue: a payment failed but entitlements are kept during the dunning grace window.
	StatusPastDue = "past_due"
	// StatusCanceled: the subscription has ended; entitlements are the free tier.
	StatusCanceled = "canceled"
)

// Webhook claim-ledger event types (billing_webhook_events.event_type).
// One logical event per (payment_id, event_type) pair.
const (
	EventFirstPayment  = "first_payment"
	EventRenewal       = "renewal"
	EventProration     = "proration"
	EventMandateUpdate = "mandate_update"
	EventFailure       = "failure"
	EventChargeback    = "chargeback"
	EventRefundIn      = "refund_in"
	// EventDunningCure: a past-due workspace paid its open amount while changing its payment method (the card-change
	// checkout asks for that amount when the workspace is past_due).
	EventDunningCure = "dunning_cure"
	// EventRenewalRetry: one of Pulse's own tries of a past-due workspace's failed renewal was paid (the payment of
	// type renewal_retry, migration 308). A failed try is an EventFailure, as a failed upgrade charge is.
	EventRenewalRetry = "renewal_retry"
)

// Webhook claim-ledger statuses (billing_webhook_events.status).
const (
	// WebhookProcessing: claimed and in flight; a stale processing row may be reclaimed.
	WebhookProcessing = "processing"
	// WebhookDone: handled successfully; duplicate deliveries no-op.
	WebhookDone = "done"
	// WebhookFailed: the handler errored after claiming; a redelivery may reclaim it.
	WebhookFailed = "failed"
)

// Odoo sync statuses (invoices.odoo_sync_status).
const (
	// OdooSynced: the invoice is fully synced to Odoo (also the default for historical rows).
	OdooSynced = "synced"
	// OdooPending: a newly written mirror row awaiting its first sync attempt.
	OdooPending = "pending"
	// OdooFailed: a sync attempt failed; the worker retries with backoff.
	OdooFailed = "failed"
)

// IsActiveLike reports whether a status counts as a live subscription for guard
// purposes (checkout rejection, change-plan eligibility). Both active and the
// legacy trialing value qualify.
func IsActiveLike(status string) bool {
	return status == StatusActive || status == StatusTrialing
}

// IsGrant is the one definition of "on a manual grant": a paid plan, active or
// trialing, with NO Mollie subscription and a grant end date. The plan-ending notice
// (GetPlanEnding), the pass that moves an ended grant to free (EndNoticedGrants, the
// same rule in SQL) and the admin listing's on_grant all mean this.
//
// A grant end date alone is not a grant. The date stays on the row when a grant ends
// (EndNoticedGrants moves the plan to free and keeps it), and until 08-11-2026 it also
// stayed when a paid subscription replaced the grant, so an operator view that tested
// the date alone called a paying workspace "manual grant". The subscription writers
// now clear the date when a new subscription starts.
func IsGrant(planID, status, subscriptionID string, hasGrantEnd bool) bool {
	return planID != "" && planID != "free" && IsActiveLike(status) && subscriptionID == "" && hasGrantEnd
}
