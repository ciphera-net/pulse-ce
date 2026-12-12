package metrics

import (
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"
)

// Billing Workers
var (
	// BillingWorkerLastSuccess is the heartbeat: SetToCurrentTime() at the end of
	// every successful run() — unconditional, so staleness is detectable via
	// time() - metric. worker = lifecycle|odoo_sync|balance_sync.
	BillingWorkerLastSuccess = promauto.NewGaugeVec(prometheus.GaugeOpts{
		Name: "pulse_billing_worker_last_success_timestamp_seconds",
		Help: "Unix timestamp of the last successful billing worker run (heartbeat)",
	}, []string{"worker"})

	BillingWorkerRuns = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "pulse_billing_worker_runs_total",
		Help: "Billing worker tick outcomes",
	}, []string{"worker", "status"}) // status: success|error|lock_busy|disabled

	BillingWorkerPanics = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "pulse_billing_worker_panics_total",
		Help: "Billing worker panics recovered by the RunSafely wrapper",
	}, []string{"worker"})
)

// Billing Webhooks & Payments
var (
	BillingWebhookEvents = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "pulse_billing_webhook_events_total",
		Help: "Billing webhook events by type and processing outcome",
	}, []string{"event_type", "outcome"}) // outcome: claimed|duplicate|completed|failed

	// BillingWebhookAcks counts every 2xx returned to Mollie, by the door it left
	// through (design D4, 15-08-2026).
	//
	// A 2xx to a payment provider means "durably accepted". The 15-08-2026 incident
	// was a path that said that and accepted nothing: the renewal skip returned 200,
	// so Mollie never redelivered, and a captured €8.47 produced no invoice, no Odoo
	// entry and no email. Nothing counted it, so nothing could alert on it.
	//
	// door = ledger_done   — the claim ledger holds a completed row for this payment
	//        safe_ignore   — a member of the CLOSED safe-ignore list in billing_webhooks.go
	//        unattributed  — 🔴 neither. A path told a payment provider "accepted"
	//                        with no durable record. This must be permanently zero;
	//                        any increment is a write-path regression, and the
	//                        attribution is read back from the ledger rather than
	//                        taken on the handler's word.
	BillingWebhookAcks = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "pulse_billing_webhook_acks_total",
		Help: "Webhook 2xx responses by the door they were attributable to",
	}, []string{"door"})

	BillingPayments = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "pulse_billing_payments_total",
		Help: "Billing payments by kind and outcome",
	}, []string{"kind", "outcome"}) // kind: first|renewal|proration; outcome: paid|failed

	BillingPaymentAmountCents = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "pulse_billing_payment_amount_cents_total",
		Help: "Gross paid amount in cents by payment kind",
	}, []string{"kind"})

	// 🔑 `origin` separates a refund PULSE ISSUED from one made in the Mollie
	// DASHBOARD. Before migration 173 nothing could tell them apart, so the
	// unreconciled alert had to treat every refund as suspicious — and announced
	// an operator's own deliberate refund as "recorded without a matching local
	// credit note", which reads as a fault. An intent row exists only for
	// refunds pulse issued, so its presence at settlement is the discriminator.
	BillingRefunds = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "pulse_billing_refunds_total",
		Help: "Billing refunds by kind and origin",
	}, []string{"kind", "origin"}) // kind: refund_in|downgrade · origin: pulse|dashboard

	BillingChargebacks = promauto.NewCounter(prometheus.CounterOpts{
		Name: "pulse_billing_chargebacks_total",
		Help: "Chargebacks reported against payments",
	})
)

// Odoo Invoice Sync
var (
	BillingOdooSyncBacklog = promauto.NewGaugeVec(prometheus.GaugeOpts{
		Name: "pulse_billing_odoo_sync_backlog",
		Help: "Invoices awaiting Odoo sync by status",
	}, []string{"status"}) // status: pending|failed

	BillingOdooSyncOldestAge = promauto.NewGauge(prometheus.GaugeOpts{
		Name: "pulse_billing_odoo_sync_oldest_age_seconds",
		Help: "Age in seconds of the oldest pending Odoo-sync invoice (0 when empty)",
	})
)

// Mollie Balance Sync
var (
	MollieBalanceSyncBacklog = promauto.NewGaugeVec(prometheus.GaugeOpts{
		Name: "pulse_mollie_balance_sync_backlog",
		Help: "Mollie balance transactions awaiting sync by status",
	}, []string{"status"}) // status: pending|failed

	// Refund intents (migration 173): refunds pulse ISSUED and Mollie has not
	// settled. 🔴 A refund stuck here is money that left the business with no
	// creditnota behind it — invisible to every other billing check, because
	// `invoices` has no row for it until settlement.
	RefundIntentsInFlight = promauto.NewGauge(prometheus.GaugeOpts{
		Name: "pulse_billing_refund_intents_in_flight",
		Help: "Refunds issued to Mollie that have neither settled nor failed",
	})

	RefundIntentOldestAge = promauto.NewGauge(prometheus.GaugeOpts{
		Name: "pulse_billing_refund_intent_oldest_age_seconds",
		Help: "Age in seconds of the oldest unsettled refund intent (0 when none)",
	})

	MollieBalanceSyncOldestAge = promauto.NewGauge(prometheus.GaugeOpts{
		Name: "pulse_mollie_balance_sync_oldest_age_seconds",
		Help: "Age in seconds of the oldest pending Mollie balance transaction (0 when empty)",
	})
)

// Subscriptions
var (
	BillingSubscriptions = promauto.NewGaugeVec(prometheus.GaugeOpts{
		Name: "pulse_billing_subscriptions",
		Help: "Organization subscriptions by status",
	}, []string{"status"}) // status: none|active|past_due|canceled|trialing

	BillingSubscriptionsRenewalOverdue = promauto.NewGauge(prometheus.GaugeOpts{
		Name: "pulse_billing_subscriptions_renewal_overdue",
		Help: "Active orgs with a Mollie subscription whose next_charge_on is more than 36h past due",
	})

	// BillingGrantsExpired counts active orgs still running on a manual grant whose
	// grant_expires_on has passed (migration 142).
	//
	// It is a WARNING, not a page, and nothing acts on it: no entitlement is
	// downgraded on expiry. It exists because the alternative to a visible number is
	// a grant that quietly runs forever, which is how a free tier becomes permanent
	// by accident. Deliberately separate from renewal_overdue — a grant running out
	// is not a charge going missing, and collapsing the two is the confusion this
	// migration exists to end.
	BillingGrantsExpired = promauto.NewGauge(prometheus.GaugeOpts{
		Name: "pulse_billing_grants_expired",
		Help: "Active orgs on a manual grant whose grant_expires_on has passed (informational; nothing is downgraded)",
	})
	// BillingGrantsEnded counts grants the billing pass moved to the free plan on its own, the day after their last
	// day, once their end had been announced (migration 252). One that was not announced stays in BillingGrantsExpired.
	BillingGrantsEnded = promauto.NewCounter(prometheus.CounterOpts{
		Name: "pulse_billing_grants_ended_total",
		Help: "Grants moved to the free plan by the billing pass after their announced end",
	})
)

// Reconciliation (design D5, 15-08-2026).
//
// The money invariant: every captured Mollie payment has exactly one invoice mirror.
// Asserted in two tiers on ONE gauge, because they catch disjoint failure shapes at
// very different costs and neither subsumes the other.
var (
	// BillingPaymentsUnreconciled counts captured payments with no invoice mirror.
	//
	// source="local"    — TIER 1. An organization_billing row whose last_payment_id
	//                     has no matching invoices row: money we recorded receiving
	//                     and never booked. One SQL query, no provider call, so it
	//                     still runs during a Mollie outage — precisely when tier 2
	//                     cannot. True from the moment the handler returns, with no
	//                     deadline to anchor to, which is what collapses detection
	//                     from ~2.5 days to one tick.
	//
	// source="provider" — TIER 2. A payment Mollie's own books hold that has no
	//                     invoice mirror. The ONLY tier that catches a charge which
	//                     left no local trace at all: a webhook exhausted during an
	//                     outage writes neither a claim row nor a last_payment_id.
	//
	// Both series are set EVERY pass, including to 0. A gauge that is only written
	// when something is wrong is indistinguishable from a worker that has stopped.
	BillingPaymentsUnreconciled = promauto.NewGaugeVec(prometheus.GaugeOpts{
		Name: "pulse_billing_payments_unreconciled",
		Help: "Captured payments with no invoice mirror, by evidence source",
	}, []string{"source"})

	// BillingReconcilerUnscannableCustomers is the coverage gap, made visible.
	//
	// Not every billing_customer_id is a Mollie one: pioneer org 2c1f74ec carries a
	// CHARGEBEE-era id from before the migration, and Mollie cannot answer for it.
	// Tier 2 skips those — but skipping SILENTLY would make the sweep narrower than
	// its subject while still reporting "all reconciled", which is the failure mode
	// this codebase keeps re-learning. The skip is counted so the gap is a number
	// somebody can look at rather than an assumption.
	BillingReconcilerUnscannableCustomers = promauto.NewGauge(prometheus.GaugeOpts{
		Name: "pulse_billing_reconciler_unscannable_customers",
		Help: "Orgs whose billing_customer_id is not a Mollie id, so tier 2 cannot scan them",
	})

	// BillingScheduleCorrections counts times the reconciler found next_charge_on
	// disagreeing with Mollie and overwrote it.
	//
	// The column is a materialized CACHE of Mollie's answer and this is its refresh,
	// so an occasional correction is the system working. REPEATED corrections are
	// the signal: some write path is bypassing the echo and computing a schedule
	// locally again, which is the defect D2 exists to close.
	BillingScheduleCorrections = promauto.NewCounter(prometheus.CounterOpts{
		Name: "pulse_billing_schedule_corrections_total",
		Help: "Times next_charge_on was overwritten from Mollie because the stored value had drifted",
	})
)

// Alerter Delivery
var (
	BillingAlertEmails = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "pulse_billing_alert_emails_total",
		Help: "In-app Alerter email delivery outcomes by alert type",
	}, []string{"type", "outcome"}) // outcome: sent|failed|suppressed|skipped
)

// Customer-facing billing email delivery (F-A31, 25-08-2026). Both had ZERO
// instrumentation before: a failed invoice or dunning email was one slog line.
// Warmed in this package's init() below — a cell born at 1 is invisible to
// increase()>0, and the delivery alerts read exactly these cells.
var (
	// BillingInvoiceEmails counts invoice/credit-note email outcomes through the
	// migration-161 three-state claim. The email goes to the team's owner by user
	// id since 07-12-2026 (R141): skipped_no_owner is a team with no owner (or no
	// longer there); skipped_no_email, a team with no billing email, is gone with
	// the billing email.
	BillingInvoiceEmails = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "pulse_billing_invoice_emails_total",
		Help: "Invoice/credit-note email delivery outcomes",
	}, []string{"outcome"}) // outcome: sent|failed|skipped_recipient_unknown|skipped_suppressed|skipped_no_owner

	// BillingDunningEmails counts payment-failed (dunning) email outcomes.
	// Unlike invoices there is NO retry driver — Mollie was already acked, so a
	// failed dunning email is a lost dunning email; the counter is what makes
	// that visible at all.
	BillingDunningEmails = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "pulse_billing_dunning_emails_total",
		Help: "Payment-failed (dunning) email delivery outcomes",
	}, []string{"outcome"}) // outcome: sent|failed|skipped_retry (a retry of a failure the team was already told about: a renewal's, or an upgrade charge's)|skipped_no_owner|skipped_recipient_unknown|skipped_suppressed (the email goes to the team's owner by user id since 07-12-2026)

	// BillingCardExpiryReads counts the billing pass's reads of a subscription's mandate for its card's expiry (copy
	// round 8 N4, migration 259): card (a card's last valid day stored), no_card (a mandate that is not a card),
	// not_found (Mollie holds no such mandate: stored as no card), refused (any other 4xx but 408 and 429, which asking
	// again will not change: stored as no card, read again a day later), replaced (the mandate changed during the read:
	// nothing stored, the next pass reads the new one), error (the read or the write failed: read again next pass).
	BillingCardExpiryReads = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "pulse_billing_card_expiry_reads_total",
		Help: "Mandate reads for the card expiry, by outcome",
	}, []string{"outcome"})
)

// BillingCardExpiryReadOutcomes is BillingCardExpiryReads' label set, every cell warmed at start.
var BillingCardExpiryReadOutcomes = []string{"card", "no_card", "not_found", "refused", "replaced", "error"}

// BillingUpgradeRetries counts the retries of failed upgrade charges (migration 301): Mollie retries only its
// subscriptions' charges, so Pulse retries an upgrade's prorated charge itself, up to five times, once a day.
//
//	scheduled  a failed upgrade charge (the first or a retry) scheduled the next retry (payment webhook)
//	charged    the billing pass created a retry charge at Mollie
//	paid       a retry charge was paid and the upgrade applied
//	given_up   the last retry failed: the upgrade was dropped, the plan kept (no new message to the team)
//	dropped    the billing pass ended an upgrade it could no longer charge: the period ended, nothing was due any
//	           more, the team ended its plan or has no mandate, or Mollie refused the last retry
//	deferred   the billing pass charged nothing this hour and counted no retry: Mollie could not be reached, or it holds
//	           another charge for the upgrade that is still open, or paid and not booked yet
var BillingUpgradeRetries = promauto.NewCounterVec(prometheus.CounterOpts{
	Name: "pulse_billing_upgrade_retries_total",
	Help: "Retries of failed upgrade charges, by outcome",
}, []string{"outcome"})

// The BillingUpgradeRetries outcomes, every cell warmed at start.
const (
	UpgradeRetryScheduled = "scheduled"
	UpgradeRetryCharged   = "charged"
	UpgradeRetryPaid      = "paid"
	UpgradeRetryGivenUp   = "given_up"
	UpgradeRetryDropped   = "dropped"
	UpgradeRetryDeferred  = "deferred"
)

// BillingUpgradeRetryOutcomes is BillingUpgradeRetries' label set.
var BillingUpgradeRetryOutcomes = []string{
	UpgradeRetryScheduled, UpgradeRetryCharged, UpgradeRetryPaid, UpgradeRetryGivenUp, UpgradeRetryDropped, UpgradeRetryDeferred,
}

// BillingRenewalRetries counts Pulse's tries of a failed renewal (migration 308): Mollie ends a card subscription at its
// first declined renewal, so once it has ended a past-due team's subscription Pulse tries the open amount itself, up to
// five times, once a day.
//
//	scheduled       a try was scheduled: a team joined the tries (the payment webhook or the reconciler), or a failed
//	                try scheduled the next (the payment webhook, or the billing pass when Mollie refused a try or no
//	                mandate was left)
//	mollie_retries  a renewal failed while Mollie's subscription was still live: Mollie retries it itself, so Pulse
//	                scheduled nothing (never two parties charging one period)
//	taken_over      Mollie made no charge of a failed renewal's subscription for two days (since the failure, or
//	                since its own newest retry) while the subscription stayed active: the reconciler ended the
//	                subscription itself (the cancellation a Pay now makes) and the team joined Pulse's tries, its five
//	                counted from then (migration 330)
//	mollie_gave_up  Mollie ended the subscription after retrying the renewal itself and the five days for the tries were
//	                over: no try of Pulse's is left though none was made, and the retries-ended email is due (migration
//	                331, recorded once per failure)
//	charged         the billing pass created a try at Mollie
//	paid            a try was paid and the plan restored
//	given_up        the last try did not go through: nothing more is charged, the team stays past due until it pays or
//	                day 14 moves it to the free plan
//	no_mandate      nothing charged for want of the declined renewal's own mandate (no other mandate ever is): a team
//	                joining found the mandate its ended subscription was fixed to gone for good (410, 404, invalid) and
//	                was recorded with no try; a due try found the renewal's mandate gone for good, or the renewal named
//	                none, and the tries ended; or a due try found it pending, the try counted as used and the next a day
//	                later
//	deferred        the billing pass charged nothing this hour and counted no try: Mollie could not be read or reached
//	                (no answer, a 5xx, 408, 429), or it holds a try, a card-change payment or an upgrade charge of the
//	                team that is open, or paid and not booked yet; or a create Mollie answered unclearly (a timeout, a
//	                5xx), whose claim is kept and counted, the try looked for at Mollie after its lease; or a try at
//	                Mollie whose webhook has not come by its lease is still open there (a direct debit takes days), read
//	                again an hour later; or the payment webhook could not read the subscription, which the reconciler
//	                reads again; or the reconciler could not read the team's payments or end its live subscription to
//	                take a renewal over (Mollie unreachable, a 5xx, 408, 429), which it tries again at the next pass
//	stopped         the billing pass ended the tries of a team it may not charge: cancelling, no Mollie customer or
//	                subscription, Mollie's subscription live again, the failure already over, or a direct debit that
//	                could still be settling when the team moves to the free plan
//	webhook_missed  a try's webhook had not settled it by its lease, and Mollie held it settled (paid, failed, expired
//	                or canceled): the billing pass read it back and handed it to the payment webhook's own code, whose
//	                claim makes the webhook a no-op if it comes after all
//	error           a step a person should look at: the failed renewal not found at Mollie, a subscription stating no
//	                amount or answering 404, 410 or 422, a 401, 403 or other refusal that says nothing of the team (an API
//	                key Mollie does not take: the try is left as it was, never used), a write that failed, a try read
//	                back that the payment webhook's code could not apply or that the team still waits on after it
var BillingRenewalRetries = promauto.NewCounterVec(prometheus.CounterOpts{
	Name: "pulse_billing_renewal_retries_total",
	Help: "Pulse's tries of failed renewals, by outcome",
}, []string{"outcome"})

// The BillingRenewalRetries outcomes, every cell warmed at start.
const (
	RenewalRetryScheduled     = "scheduled"
	RenewalRetryMollieRetries = "mollie_retries"
	RenewalRetryTakenOver     = "taken_over"
	RenewalRetryMollieGaveUp  = "mollie_gave_up"
	RenewalRetryCharged       = "charged"
	RenewalRetryPaid          = "paid"
	RenewalRetryGivenUp       = "given_up"
	RenewalRetryNoMandate     = "no_mandate"
	RenewalRetryDeferred      = "deferred"
	RenewalRetryStopped       = "stopped"
	RenewalRetryWebhookMissed = "webhook_missed"
	RenewalRetryError         = "error"
)

// BillingRenewalRetryOutcomes is BillingRenewalRetries' label set.
var BillingRenewalRetryOutcomes = []string{
	RenewalRetryScheduled, RenewalRetryMollieRetries, RenewalRetryTakenOver, RenewalRetryMollieGaveUp, RenewalRetryCharged, RenewalRetryPaid,
	RenewalRetryGivenUp, RenewalRetryNoMandate, RenewalRetryDeferred, RenewalRetryStopped, RenewalRetryWebhookMissed,
	RenewalRetryError,
}

// BillingPayNow counts how each "Pay now" ended (POST /api/billing/pay-now, migration 321, ruling R164): a past-due
// team's owner paying the open amount in one click.
//
//	paid            the saved payment method was charged and Mollie said paid within the wait: the plan is restored
//	failed          the saved payment method was charged and declined: Mollie's checkout for the open amount opened
//	                (or, rarely, could not be opened)
//	processing      the saved payment method was charged and Mollie had not settled it within the wait (a direct debit
//	                takes days): the payment webhook settles it
//	checkout        no valid saved payment method (none, revoked, pending or invalid), or Mollie refused the charge:
//	                Mollie's checkout for the open amount opened
//	refused         nothing charged and nothing opened: not past due, cancelling, the open amount not known or not the
//	                one the page showed, or a payment of the open amount already at Mollie
//	error           nothing charged that Pulse knows of: Mollie unreachable or unclear (a create answered with a timeout
//	                or a 5xx keeps its claim for an hour), or a database write or read that failed
//	webhook_missed  the billing pass read back a Pay now whose webhook had not settled it, and handed it to the payment
//	                webhook's own code
var BillingPayNow = promauto.NewCounterVec(prometheus.CounterOpts{
	Name: "pulse_billing_pay_now_total",
	Help: "Pay now requests and read-backs, by outcome",
}, []string{"outcome"})

// The BillingPayNow outcomes, every cell warmed at start.
const (
	PayNowPaid          = "paid"
	PayNowFailed        = "failed"
	PayNowProcessing    = "processing"
	PayNowCheckout      = "checkout"
	PayNowRefused       = "refused"
	PayNowError         = "error"
	PayNowWebhookMissed = "webhook_missed"
)

// BillingPayNowOutcomes is BillingPayNow's label set.
var BillingPayNowOutcomes = []string{
	PayNowPaid, PayNowFailed, PayNowProcessing, PayNowCheckout, PayNowRefused, PayNowError, PayNowWebhookMissed,
}

// BillingRetriesEndedNotices counts what the billing pass did with each team whose failed payment's automatic tries ended
// (the retries-ended email, billing_retries_ended; migration 331), by kind (renewal, upgrade) and outcome:
//
//	produced        the email was produced (its dedup key holds it to one per failed payment, whatever the passes); for
//	                a renewal in whichever version is true: Pulse charged it again, only Mollie did, or nobody did
//	held            a payment of the open amount is in flight (one of Pulse's tries, a Pay now, Mollie's own retry), or
//	                its amount is not stored yet: the next pass decides again
//	not_due         nothing is over for the team any more: the failure ended or the team is cancelling, past the
//	                dunning deadline (the plan-ended email speaks then), or an upgrade's team is no longer active
//	no_owner        the team has no owner to send it to
//	no_amount       a dropped upgrade's amount is not known, so the email cannot state it; the record is cleared
//	stale           a dropped upgrade's record older than 7 days, cleared unsent
//	stopped         the umbrella kill switch customer-email-disabled is engaged: nothing produced, nothing cleared
//	error           a read, a write or the produce failed; the next pass tries again
var BillingRetriesEndedNotices = promauto.NewCounterVec(prometheus.CounterOpts{
	Name: "pulse_billing_retries_ended_notices_total",
	Help: "The retries-ended email's decisions in the billing pass, by kind and outcome",
}, []string{"kind", "outcome"})

// The BillingRetriesEndedNotices outcomes and kinds, every cell warmed at start.
const (
	RetriesEndedProduced = "produced"
	RetriesEndedHeld     = "held"
	RetriesEndedNotDue   = "not_due"
	RetriesEndedNoOwner  = "no_owner"
	RetriesEndedNoAmount = "no_amount"
	RetriesEndedStale    = "stale"
	RetriesEndedStopped  = "stopped"
	RetriesEndedError    = "error"
)

// BillingRetriesEndedOutcomes is BillingRetriesEndedNotices' outcome label set.
var BillingRetriesEndedOutcomes = []string{
	RetriesEndedProduced, RetriesEndedHeld, RetriesEndedNotDue, RetriesEndedNoOwner, RetriesEndedNoAmount, RetriesEndedStale,
	RetriesEndedStopped, RetriesEndedError,
}

func init() {
	for _, kind := range []string{"renewal", "upgrade"} {
		for _, o := range BillingRetriesEndedOutcomes {
			BillingRetriesEndedNotices.WithLabelValues(kind, o).Add(0)
		}
	}
	for _, o := range BillingPayNowOutcomes {
		BillingPayNow.WithLabelValues(o).Add(0)
	}
	for _, o := range BillingUpgradeRetryOutcomes {
		BillingUpgradeRetries.WithLabelValues(o).Add(0)
	}
	for _, o := range BillingRenewalRetryOutcomes {
		BillingRenewalRetries.WithLabelValues(o).Add(0)
	}
	for _, o := range []string{"sent", "failed", "skipped_recipient_unknown", "skipped_suppressed", "skipped_no_owner"} {
		BillingInvoiceEmails.WithLabelValues(o).Add(0)
	}
	for _, o := range []string{"sent", "failed", "skipped_retry", "skipped_no_owner", "skipped_recipient_unknown", "skipped_suppressed"} {
		BillingDunningEmails.WithLabelValues(o).Add(0)
	}
	for _, o := range BillingCardExpiryReadOutcomes {
		BillingCardExpiryReads.WithLabelValues(o).Add(0)
	}
}

// Billing correctness signals added by the 04-08-2026 alerting audit.
//
// All three are plain Counter/Gauge rather than *Vec, so unlike a CounterVec cell they are
// registered — and therefore scrapeable at 0 — from process start. No warming needed; see the
// init() in pulse_metrics.go for why that distinction matters.
var (
	// BillingStateDivergence counts the case where an upgrade was rolled back AFTER its
	// Mollie subscription had already been created, leaving an orphaned paid subscription at
	// Mollie with no local counterpart. The code's own comment for this path is "state and
	// money have diverged silently" — and until now it was silent to metrics too:
	// internal/api/billing_handlers.go contained exactly one metric increment in the whole
	// file, and it was not this one. The customer can be charged for a plan they do not have.
	BillingStateDivergence = promauto.NewCounter(prometheus.CounterOpts{
		Name: "pulse_billing_state_divergence_total",
		Help: "Upgrades rolled back after their Mollie subscription was created (orphaned subscription)",
	})

	// MollieJournalMissing is 1 while the Odoo bank journal named by ODOO_MOLLIE_JOURNAL_CODE
	// cannot be found, 0 otherwise.
	//
	// ⚠️ This needs its own signal because the obvious one does not fire. When the journal is
	// missing, pushOneTransaction returns stop=true but run() still returns RunSuccess, so
	// pulse_billing_worker_last_success_timestamp_seconds keeps advancing and
	// PulseBillingBalanceSyncWorkerStale stays green while every due balance transaction
	// parks as pending indefinitely.
	MollieJournalMissing = promauto.NewGauge(prometheus.GaugeOpts{
		Name: "pulse_mollie_journal_missing",
		Help: "1 when the configured Odoo Mollie bank journal cannot be found, 0 otherwise",
	})

	// MollieFeeInvoiceFailures counts Mollie monthly fee invoices that failed to file as a
	// draft vendor bill in Odoo. The retry counter driving the in-app alert for this
	// (w.feeInvoiceFailures) is in-process memory only, so it survived no restart and had no
	// metric of any kind.
	MollieFeeInvoiceFailures = promauto.NewCounter(prometheus.CounterOpts{
		Name: "pulse_mollie_fee_invoice_failures_total",
		Help: "Mollie fee invoices that failed to file as an Odoo draft vendor bill",
	})
)

// BillingWorkerHeartbeat records a successful worker run: it stamps the
// last-success gauge with the current time for the given worker. Call it at the
// end of a successful run() so worker staleness is a simple time() - gauge.
func BillingWorkerHeartbeat(worker string) {
	BillingWorkerLastSuccess.WithLabelValues(worker).SetToCurrentTime()
}
