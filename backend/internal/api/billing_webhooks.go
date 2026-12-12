//go:build !community

package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/ciphera/pulse-backend/internal/alerts"
	"github.com/ciphera/pulse-backend/internal/billing"
	"github.com/ciphera/pulse-backend/internal/billingstate"
	"github.com/ciphera/pulse-backend/internal/config"
	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/jobs"
	"github.com/ciphera/pulse-backend/internal/messaging"
	"github.com/ciphera/pulse-backend/internal/metrics"
	"github.com/ciphera/pulse-backend/internal/notifications"
	"github.com/ciphera/pulse-backend/internal/odoosync"
	"github.com/ciphera/pulse-backend/internal/ratelimit"
	"github.com/ciphera/pulse-backend/internal/relay"
	"github.com/ciphera/pulse-backend/internal/storage"
	"github.com/gin-gonic/gin"
)

// webhookDeps bundles everything the Mollie webhook handlers need.
type webhookDeps struct {
	db      *database.Client
	cfg     *config.Config
	alerter *alerts.Alerter
	odoo    odoosync.Deps
	relay   *relay.Client
	// pageviewLimiter lets a webhook that changes entitlement re-evaluate the
	// hard-ceiling flag at once, instead of leaving a customer who has just paid
	// blocked until the usage checker's next 6h tick. Nil-safe.
	pageviewLimiter *ratelimit.PageviewLimiter
	triggerSync     func(string)
}

// refreshHardCeiling re-evaluates the org's hard-ceiling flag after a webhook has
// changed its entitlement, so a customer whose money just landed is unblocked at
// once rather than at the usage checker's next 6h tick. Best-effort and nil-safe;
// the checker corrects anything this misses.
func (d webhookDeps) refreshHardCeiling(ctx context.Context, orgID string) {
	refreshHardCeilingFlag(ctx, d.db, d.pageviewLimiter, orgID)
}

// ---------- Webhook response contract (design D4) ----------
//
// A 2xx to a payment provider means "durably accepted". The 15-08-2026 incident was
// a path that said that and accepted nothing: the renewal skip returned 200, so
// Mollie never redelivered, and the captured €8.47 left no invoice, no Odoo entry
// and no email. Every 2xx must therefore be attributable to exactly one of three
// doors, and the attribution is CHECKED at runtime rather than asserted about the
// code's shape.
//
// Doors 1 and 2 — a completed claim and a duplicate the ledger already recorded —
// are indistinguishable after the fact and deliberately collapsed into one: both
// mean the durable record says this payment is done, which is the property that
// matters. Door 3 is the closed safe-ignore list below.
const (
	ackLedgerDone   = "ledger_done"
	ackSafeIgnore   = "safe_ignore"
	ackUnattributed = "unattributed"
)

// webhookAckDoors is the full label vocabulary for pulse_billing_webhook_acks_total,
// warmed in init() so `unattributed` is scrapeable at 0 from process start — the
// first time it is ever non-zero is exactly the event the counter exists to catch,
// and a cell born at 1 is never seen by increase()>0.
var webhookAckDoors = []string{ackLedgerDone, ackSafeIgnore, ackUnattributed}

// webhookSafeIgnoreReasons is the CLOSED list of shapes we deliberately ack without
// taking responsibility for anything. Adding to it is a visible, reviewable act;
// adding a quiet 200 WITHOUT adding to it shows up as ackUnattributed, which is a
// non-zero counter and a failing test.
const (
	ignoreNoPaymentID    = "no_payment_id"
	ignoreForeignPayment = "foreign_or_gone_payment"
	ignoreNoOrg          = "no_org_for_customer"
	ignoreCanceled       = "payment_canceled"
	ignoreUnsuccessful   = "non_subscription_failure"
	ignoreUnmatchedPaid  = "unmatched_paid_payment"
	ignoreUnknownStatus  = "unhandled_payment_status"
)

// recordAck attributes one 2xx to a door and returns the door it recorded.
//
// It asks the claim LEDGER whether this payment is done rather than trusting the
// handler's own account of itself — a handler that is wrong about having persisted
// something is precisely the failure mode here. A 2xx that is neither in the ledger
// nor on the safe-ignore list is recorded as unattributed and logged at Error: it
// is a path that told a payment provider "accepted" without a durable record, which
// is how a captured payment disappears.
func (d webhookDeps) recordAck(ctx context.Context, status int, paymentID, ignoreReason string) string {
	if status < 200 || status > 299 {
		return ""
	}
	door := ackUnattributed
	switch {
	case ignoreReason != "":
		door = ackSafeIgnore
	default:
		done, err := d.db.HasCompletedClaim(ctx, paymentID)
		if err != nil {
			// Do not invent an attribution we could not verify. Counting this as
			// unattributed over-reports rather than hiding a real one.
			slog.Error("webhook ack: could not read the claim ledger to attribute a 2xx",
				"component", "billing", "error", err, "paymentID", paymentID)
		} else if done {
			door = ackLedgerDone
		}
	}
	if door == ackUnattributed {
		slog.Error("webhook ack: a 2xx was returned that is neither in the claim ledger nor on the safe-ignore list — a payment provider was told 'durably accepted' with no durable record",
			"component", "billing", "paymentID", paymentID, "status", status)
	}
	metrics.BillingWebhookAcks.WithLabelValues(door).Inc()
	return door
}

// alertOpsAttemptsThreshold is the claim-attempt count at/after which a repeatedly
// failing webhook fires an ops alert (design §3.2).
const alertOpsAttemptsThreshold = 3

// billingWebhookEventTypes is the canonical set of webhook event-type label values
// recorded on pulse_billing_webhook_events_total{event_type}. It is the single
// source of truth for the strings the claim call sites pass (billingstate.Event*)
// AND the label cells warmed in init() so increase()-based rules see a 0→1 step on
// the first-ever failure (a CounterVec cell born at 1 is never caught by
// increase(...)>0). Keeping the list here — beside the recorders — means a new
// event type is warmed the moment it is added.
var billingWebhookEventTypes = []string{
	billingstate.EventFirstPayment,
	billingstate.EventRenewal,
	billingstate.EventProration,
	billingstate.EventMandateUpdate,
	billingstate.EventFailure,
	billingstate.EventChargeback,
	billingstate.EventRefundIn,
	billingstate.EventDunningCure,
	billingstate.EventRenewalRetry,
}

// webhook processing outcomes recorded on pulse_billing_webhook_events_total{outcome}.
var billingWebhookOutcomes = []string{"claimed", "duplicate", "completed", "failed"}

// payment kinds/outcomes on pulse_billing_payments_total{kind,outcome}, and refund
// kinds on pulse_billing_refunds_total{kind} — the label domains warmed below.
var (
	billingPaymentKinds    = []string{"first", "renewal", "proration", "cure", paymentKindRenewalRetry}
	billingPaymentOutcomes = []string{"paid", "failed"}
	billingRefundKinds     = []string{"refund_in", "downgrade"}
	// 🔴 WARMED AS A CROSS-PRODUCT BELOW, and that is load-bearing. A counter
	// cell born at 1 is never seen by `increase(...) > 0` — the alert misses
	// precisely the first event it exists for. `dashboard` is the rare cell and
	// therefore the one most likely to be born mid-flight, which is exactly the
	// refund nobody at Ciphera issued.
	billingRefundOrigins = []string{"pulse", "dashboard"}
)

// init pre-warms every increase()-watched billing counter cell touched from this
// package so the series exist at 0 from the first Prometheus scrape (design FIX 3):
//   - pulse_billing_webhook_events_total{event_type,outcome} — 9 × 4
//   - pulse_billing_payments_total{kind,outcome}             — 5 × 2
//   - pulse_billing_refunds_total{kind}                      — × 2
//
// Add(0) is idempotent and creates the cell without counting. A lazily-born series
// first appearing at 1 is empirically never tripped by increase(...)>0; warming
// makes the 0→1 step observable, so PulseBillingWebhookFailures and the payment/
// refund rate panels are accurate from process start.
func init() {
	for _, et := range billingWebhookEventTypes {
		for _, oc := range billingWebhookOutcomes {
			metrics.BillingWebhookEvents.WithLabelValues(et, oc).Add(0)
		}
	}
	for _, k := range billingPaymentKinds {
		for _, oc := range billingPaymentOutcomes {
			metrics.BillingPayments.WithLabelValues(k, oc).Add(0)
		}
	}
	for _, k := range billingRefundKinds {
		for _, o := range billingRefundOrigins {
			metrics.BillingRefunds.WithLabelValues(k, o).Add(0)
		}
	}
	for _, door := range webhookAckDoors {
		metrics.BillingWebhookAcks.WithLabelValues(door).Add(0)
	}
}

// newWebhookDeps is the payment webhook's collaborators, shared by MollieWebhookHandler and MolliePaymentProcessor so the
// two run the same code with the same wiring.
func newWebhookDeps(db *database.Client, cfg *config.Config, alerter *alerts.Alerter, odooClient *billing.OdooClient, relayClient *relay.Client,
	sosClient *storage.SOSClient, triggerSync func(string), pageviewLimiter *ratelimit.PageviewLimiter) webhookDeps {
	return webhookDeps{
		db:              db,
		cfg:             cfg,
		alerter:         alerter,
		odoo:            odoosync.Deps{DB: db, Cfg: cfg, OdooClient: odooClient, Relay: relayClient, SOS: sosClient, Alerter: alerter},
		relay:           relayClient,
		pageviewLimiter: pageviewLimiter,
		triggerSync:     triggerSync,
	}
}

// MollieWebhookHandler handles payment status webhooks from Mollie.
//
// Mollie sends a form-encoded POST carrying only the payment id; we re-fetch the
// full payment server-side (the webhook payload is untrusted). Response codes are
// meaningful (design §3.10): a transient GetPayment failure returns 500 so Mollie
// retries; a genuine Mollie 404 (not ours / test residue) returns 200; a handler
// that fails to persist after claiming its event returns 500 so the claim ledger
// lets a redelivery re-apply it.
func MollieWebhookHandler(db *database.Client, cfg *config.Config, alerter *alerts.Alerter, odooClient *billing.OdooClient, relayClient *relay.Client, sosClient *storage.SOSClient, triggerSync func(string), pageviewLimiter *ratelimit.PageviewLimiter) gin.HandlerFunc {
	deps := newWebhookDeps(db, cfg, alerter, odooClient, relayClient, sosClient, triggerSync, pageviewLimiter)
	return func(c *gin.Context) {
		paymentID := c.PostForm("id")
		if paymentID == "" {
			deps.recordAck(c.Request.Context(), http.StatusOK, "", ignoreNoPaymentID)
			c.Status(http.StatusOK)
			return
		}

		ctx := c.Request.Context()
		payment, err := billing.GlobalMollieClient().GetPayment(ctx, paymentID)
		if err != nil {
			// Distinguish "not our payment / gone" (ack 200) from a transient Mollie
			// outage (500 → Mollie retries). A 404 must not be retried forever.
			if isMollieNotFound(err) {
				slog.Info("mollie webhook: payment not found at Mollie, acking", "paymentID", paymentID)
				deps.recordAck(ctx, http.StatusOK, paymentID, ignoreForeignPayment)
				c.Status(http.StatusOK)
				return
			}
			slog.Error("mollie webhook: transient GetPayment failure, asking Mollie to retry", "error", err, "paymentID", paymentID)
			c.Status(http.StatusInternalServerError)
			return
		}

		status, ignoreReason := deps.processPayment(ctx, payment)
		deps.recordAck(ctx, status, paymentID, ignoreReason)
		c.Status(status)
	}
}

// processPayment is the payment webhook's processing of one payment read at Mollie: the team resolved from its metadata
// (or, without it, its customer), then the payment routed by its economic event under the team's billing lock
// (dispatch). Returns the status the webhook answers (200 handled or safely ignored, 500 to be sent again) and the
// safe-ignore reason of a deliberate no-op. MollieWebhookHandler runs it for every delivery, and MolliePaymentProcessor
// for the billing pass.
func (d webhookDeps) processPayment(ctx context.Context, payment *billing.MolliePaymentAccessor) (int, string) {
	metadata := extractMollieMetadata(payment)
	orgID := metadata["org_id"]
	if orgID == "" && payment.CustomerID != "" {
		resolved, lerr := d.db.GetOrgIDByCustomerID(ctx, payment.CustomerID)
		if lerr != nil {
			slog.Error("mollie webhook: org lookup by customer failed", "error", lerr, "paymentID", payment.ID)
			return http.StatusInternalServerError, ""
		}
		orgID = resolved
	}
	if orgID == "" {
		slog.Warn("mollie webhook: no org_id found", "paymentID", payment.ID)
		return http.StatusOK, ignoreNoOrg
	}

	// Dispatch by economic event, checking dispute/refund signals first: a paid
	// payment that was later charged back or refunded arrives as a webhook on the
	// same payment id and must be handled as a chargeback/refund, not re-processed
	// as a fresh success.
	return d.dispatch(ctx, payment, metadata, orgID)
}

// MolliePaymentProcessor is the payment webhook's own processing of one payment read at Mollie, for a caller other than
// Mollie's delivery: the billing pass, for one of Pulse's renewal tries whose webhook has not settled it by its lease
// (jobs.RetryRenewalCharges). It runs the code MollieWebhookHandler runs (processPayment): the payment routed by its
// economic event under the team's billing lock, each handler claiming its event in billing_webhook_events, so the
// webhook arriving later, or twice, finds the event done and changes nothing. Nothing is recorded on the webhook's ack
// counter: no answer goes to Mollie.
type MolliePaymentProcessor struct {
	deps webhookDeps
}

var _ jobs.PaymentWebhook = (*MolliePaymentProcessor)(nil)

// NewMolliePaymentProcessor builds the processor with MollieWebhookHandler's collaborators.
func NewMolliePaymentProcessor(db *database.Client, cfg *config.Config, alerter *alerts.Alerter, odooClient *billing.OdooClient,
	relayClient *relay.Client, sosClient *storage.SOSClient, triggerSync func(string), pageviewLimiter *ratelimit.PageviewLimiter) *MolliePaymentProcessor {
	return &MolliePaymentProcessor{deps: newWebhookDeps(db, cfg, alerter, odooClient, relayClient, sosClient, triggerSync, pageviewLimiter)}
}

// ProcessMolliePayment processes payment as a delivered webhook would (processPayment). ignoreReason names a payment
// the webhook's code deliberately took no responsibility for; an error means it must be processed again (the webhook
// would have answered 500, and Mollie would send it again). Takes the team's billing lock itself: never call it while
// holding it.
func (p *MolliePaymentProcessor) ProcessMolliePayment(ctx context.Context, payment *billing.MolliePaymentAccessor) (string, error) {
	if payment == nil {
		return "", fmt.Errorf("process mollie payment: no payment")
	}
	status, ignoreReason := p.deps.processPayment(ctx, payment)
	if status < 200 || status > 299 {
		return ignoreReason, fmt.Errorf("the payment webhook's processing of %s answered %d; it runs again", payment.ID, status)
	}
	return ignoreReason, nil
}

// dispatch routes one webhook to the right handler and returns the HTTP status to
// reply with. 500 means "please redeliver" (a claimed event failed to persist);
// 200 means "handled or safely ignored".
//
// The whole economic-event routing runs under the per-org billing advisory lock,
// exactly like the request-side flows (checkout / change-plan / cancel). The
// claim ledger already dedups redeliveries; the lock additionally closes
// read-then-write races between a webhook and a concurrent request flow for the
// same org (e.g. a renewal landing while a downgrade is mid-flight). On a lock
// acquisition failure we return 500 so Mollie redelivers.
func (d webhookDeps) dispatch(ctx context.Context, payment *billing.MolliePaymentAccessor, metadata map[string]string, orgID string) (int, string) {
	var status int
	var ignoreReason string
	lockErr := d.db.WithBillingLock(ctx, orgID, func(ctx context.Context) error {
		status, ignoreReason = d.route(ctx, payment, metadata, orgID)
		return nil
	})
	if lockErr != nil {
		slog.Error("mollie webhook: billing lock failed", "error", lockErr, "orgID", orgID, "paymentID", payment.ID)
		return http.StatusInternalServerError, ""
	}
	return status, ignoreReason
}

// route performs the actual economic-event routing. It always runs inside the
// per-org billing lock held by dispatch, so handleMandateUpdate and
// maybeHandleRefundIn (which read-then-write org/invoice state) are serialized
// with the request-side flows too.
func (d webhookDeps) route(ctx context.Context, payment *billing.MolliePaymentAccessor, metadata map[string]string, orgID string) (int, string) {
	// Every branch below returns (status, safeIgnoreReason). A handler that took
	// responsibility returns "" — its 2xx is attributable through the claim ledger,
	// which recordAck reads. Only a deliberate no-op names a reason, and the names
	// are a closed list. That is what makes "the next quietly-acking path" impossible
	// to add without either declaring it or lighting up `unattributed`.

	// Chargeback takes priority over the payment's paid status. A parse ERROR on
	// the dispute amount must refuse, not fall through (F-A23): treating garbage
	// as absent downgraded a chargeback into an ordinary renewal reprocess —
	// every sibling parse in this file refuses to act on garbage, and this one
	// guards the most adversarial money event of them all.
	chargedBackCents, cbErr := parseMollieAmount(payment.AmountChargedBack)
	if cbErr != nil {
		slog.Error("mollie webhook: malformed amountChargedBack — refusing to route", "error", cbErr, "paymentID", payment.ID, "orgID", orgID)
		return http.StatusInternalServerError, ""
	}
	if chargedBackCents > 0 {
		return d.handleChargeback(ctx, payment, orgID, chargedBackCents), ""
	}

	switch payment.Status {
	case "paid":
		// A refund recorded against a paid payment, with no matching local credit
		// note, is a manual/dashboard refund we should mirror (P1-12 refund-in).
		// Same F-A23 rule: a malformed refund amount refuses rather than reading
		// as "no refund" and re-processing the payment as a fresh success.
		refundedCents, rfErr := parseMollieAmount(payment.AmountRefunded)
		if rfErr != nil {
			slog.Error("mollie webhook: malformed amountRefunded — refusing to route", "error", rfErr, "paymentID", payment.ID, "orgID", orgID)
			return http.StatusInternalServerError, ""
		}
		if refundedCents > 0 {
			if handled, st := d.maybeHandleRefundIn(ctx, payment, orgID, refundedCents); handled {
				return st, ""
			}
		}
		switch {
		case metadata["type"] == "mandate_update":
			return d.handleMandateUpdate(ctx, payment, orgID), ""
		case metadata["type"] == billing.PaymentTypeDunningCure:
			// Before the first-sequence case: the open amount is paid in a first payment (the card-change checkout).
			return d.handleDunningCure(ctx, payment, orgID), ""
		case metadata["type"] == billing.PaymentTypeRenewalRetry:
			// One of Pulse's own tries of a failed renewal (migration 308): the open amount, paid on a mandate.
			return d.handleRenewalRetryPaid(ctx, payment, metadata, orgID), ""
		case metadata["type"] == billing.PaymentTypeProrationUpgrade:
			return d.handleProrationPaid(ctx, payment, metadata, orgID), ""
		case payment.SequenceType == billing.MollieFirstSequence:
			return d.handleFirstPayment(ctx, payment, metadata, orgID), ""
		case payment.SubscriptionID != "":
			return d.handleRenewal(ctx, payment, orgID), ""
		default:
			slog.Info("mollie webhook: paid payment matched no handler", "paymentID", payment.ID, "orgID", orgID,
				"type", metadata["type"], "sequenceType", payment.SequenceType)
			return http.StatusOK, ignoreUnmatchedPaid
		}
	case "failed", "expired":
		if metadata["type"] == billing.PaymentTypeRenewalRetry {
			return d.handleRenewalRetryFailure(ctx, payment, metadata, orgID), ""
		}
		if payment.SubscriptionID != "" || metadata["type"] == billing.PaymentTypeProrationUpgrade {
			return d.handlePaymentFailure(ctx, payment, metadata, orgID), ""
		}
		if billing.IsPayNow(metadata) {
			// A Pay now the saved payment method did not pay (migration 321): nothing changes but the row's record of it.
			return d.endPayNow(ctx, payment, orgID), ignoreUnsuccessful
		}
		d.markCheckoutFailed(ctx, payment, orgID)
		slog.Info("mollie webhook: payment unsuccessful (non-subscription, no change to the plan)",
			"paymentID", payment.ID, "status", payment.Status, "orgID", orgID,
			"type", metadata["type"], "sequenceType", payment.SequenceType)
		return http.StatusOK, ignoreUnsuccessful
	case "canceled":
		if metadata["type"] == billing.PaymentTypeRenewalRetry {
			// A try Mollie cancelled took nothing: it is a try that did not go through, as a failed one.
			return d.handleRenewalRetryFailure(ctx, payment, metadata, orgID), ""
		}
		if billing.IsPayNow(metadata) {
			// A Pay now cancelled at Mollie took nothing, as a failed one.
			return d.endPayNow(ctx, payment, orgID), ignoreCanceled
		}
		if payment.SubscriptionID != "" {
			// A charge of the team's subscription cancelled at Mollie (its own retry of a failed renewal) took nothing:
			// the row stops recording it as being processed (migration 322).
			if st := d.endMollieRetry(ctx, payment, orgID); st != http.StatusOK {
				return st, ""
			}
		}
		d.markCheckoutFailed(ctx, payment, orgID)
		slog.Info("mollie webhook: payment canceled", "paymentID", payment.ID, "orgID", orgID)
		return http.StatusOK, ignoreCanceled
	default:
		slog.Info("mollie webhook: unhandled payment status, acking",
			"paymentID", payment.ID, "orgID", orgID, "status", payment.Status)
		return http.StatusOK, ignoreUnknownStatus
	}
}

// ---------- First payment (§3.2) ----------

func (d webhookDeps) handleFirstPayment(ctx context.Context, payment *billing.MolliePaymentAccessor, metadata map[string]string, orgID string) int {
	claimed, err := d.claimWebhookEvent(ctx, payment.ID, billingstate.EventFirstPayment, orgID)
	if err != nil {
		slog.Error("first payment: claim failed", "error", err, "orgID", orgID)
		return http.StatusInternalServerError
	}
	if !claimed {
		// Duplicate delivery → exactly one subscription (P1-2).
		return http.StatusOK
	}

	// A prior attempt may have created a Mollie subscription and then failed
	// the local apply (F-A8): cancel the recorded orphan before creating a
	// fresh one, so redeliveries CONVERGE on exactly one live subscription
	// instead of accumulating one per retry.
	if priorSub, gerr := d.db.GetWebhookCreatedSubscription(ctx, payment.ID, billingstate.EventFirstPayment); gerr != nil {
		d.failClaim(ctx, payment.ID, billingstate.EventFirstPayment, orgID, fmt.Errorf("read prior created subscription: %w", gerr))
		return http.StatusInternalServerError
	} else if priorSub != "" {
		if cerr := billing.GlobalMollieClient().CancelSubscription(ctx, payment.CustomerID, priorSub); cerr != nil && !isMollieAlreadyCanceled(cerr) {
			d.failClaim(ctx, payment.ID, billingstate.EventFirstPayment, orgID, fmt.Errorf("cancel orphaned subscription %s from a prior attempt: %w", priorSub, cerr))
			return http.StatusInternalServerError
		}
		slog.Warn("first payment: canceled orphaned subscription from a prior failed attempt", "orgID", orgID, "subscriptionID", priorSub)
	}

	// 🔴 DEFENCE IN DEPTH AGAINST A SECOND FIRST PAYMENT FOR AN ALREADY-SUBSCRIBED ORG.
	//
	// The two guards above both key on THIS payment: the claim stops a redelivery of
	// the same payment id, and the orphan-cancel cleans up a prior failed attempt at
	// the same payment id. Neither sees a DIFFERENT payment id activating a first
	// subscription for an org that already has a live one — which is exactly the shape
	// migration 159 describes: "N completed checkouts minted N Mollie subscriptions,
	// the activation upsert kept only the last id, and the earlier ones charged forever
	// with no local record".
	//
	// 159 closed that at the checkout door. Nothing closed it here, so any path that
	// reaches a first payment without passing the pending marker — a race between two
	// simultaneous checkouts, a payment created directly at Mollie, a marker that
	// failed to persist — still mints a second live subscription and silently orphans
	// the first. The customer is then charged twice, forever, and only one charge has a
	// local record.
	//
	// A guard at the door and none at the destination is a guard whose coverage depends
	// on nobody finding another route in.
	paidAt := paymentPaidAt(payment)

	existing, gerr := d.db.GetOrganizationBilling(ctx, orgID)
	if gerr != nil {
		d.failClaim(ctx, payment.ID, billingstate.EventFirstPayment, orgID, fmt.Errorf("read existing billing before first-payment activation: %w", gerr))
		return http.StatusInternalServerError
	}
	// The condition is deliberately the SAME pair the checkout guard uses
	// (`billing_handlers.go:220` — id present AND `billing.IsSubscribed(status)`), so the
	// door and the destination agree on what "already subscribed" means. An id alone is
	// not enough: a cancelled or past-due org can retain a stale
	// `billing_subscription_id`, and treating that as live would make a legitimate
	// re-subscription look like a duplicate and cancel a subscription that is not there.
	if existing != nil && existing.BillingSubscriptionID != "" && billing.IsSubscribed(existing.SubscriptionStatus) {
		// ⚠️ ORDERING IS ADJUDICATED BY MOLLIE'S CLOCK, NOT OURS. A first-payment webhook
		// can arrive long after the fact, so "there is already a subscription" does not
		// establish which payment is the current one. If THIS payment predates the one
		// that produced the live subscription, it is a late replay of a superseded
		// checkout: minting for it would replace a good subscription with an older
		// intent, and overwrite next_charge_on with a stale schedule.
		//
		// Acknowledged with 200 on purpose — a 5xx would have Mollie redeliver forever,
		// and there is nothing to retry. Nothing is created, nothing is overwritten, and
		// the alert names it because money moved for a payment we are declining to act on.
		if existing.LastPaymentAt != nil && paidAt.Before(*existing.LastPaymentAt) {
			slog.Error("first payment: STALE REPLAY for an already-subscribed org — not activating",
				"orgID", orgID, "paymentID", payment.ID, "paidAt", paidAt,
				"liveSubscriptionID", existing.BillingSubscriptionID, "lastPaymentAt", existing.LastPaymentAt)
			d.alerter.FireAsync(alerts.Alert{
				Type:     alerts.BillingWebhookFailed,
				Severity: alerts.Critical,
				Title:    "First payment replayed for an org that already has a newer subscription",
				Details: fmt.Sprintf("Organization: %s\nPayment: %s (paid %s)\nLive subscription: %s (last payment %s)\n\n"+
					"The payment was NOT activated: it predates the subscription currently on the row, so acting on it "+
					"would replace a good subscription with an older intent. Money moved for this payment — check "+
					"whether it needs refunding.",
					orgID, payment.ID, paidAt.Format(time.RFC3339),
					existing.BillingSubscriptionID, existing.LastPaymentAt.Format(time.RFC3339)),
			})
			return http.StatusOK
		}

		// This payment is at least as recent as the recorded one, so it supersedes.
		// CONVERGE on exactly one live subscription by cancelling the incumbent before
		// minting its replacement — the same order the orphan-cancel above uses, and for
		// the same reason: cancel-then-create can leave zero subscriptions on a failure
		// (recoverable, and the customer keeps their plan locally), while create-then-cancel
		// can leave two (a second live charge nobody has a record of).
		if cerr := billing.GlobalMollieClient().CancelSubscription(ctx, payment.CustomerID, existing.BillingSubscriptionID); cerr != nil && !isMollieAlreadyCanceled(cerr) {
			d.failClaim(ctx, payment.ID, billingstate.EventFirstPayment, orgID,
				fmt.Errorf("cancel superseded subscription %s before activating a second first payment: %w",
					existing.BillingSubscriptionID, cerr))
			return http.StatusInternalServerError
		}
		slog.Warn("first payment: canceled a superseded live subscription — a second first payment reached an already-subscribed org",
			"orgID", orgID, "paymentID", payment.ID, "canceledSubscriptionID", existing.BillingSubscriptionID)
		d.alerter.FireAsync(alerts.Alert{
			Type:     alerts.BillingWebhookFailed,
			Severity: alerts.Critical,
			Title:    "Second first-payment for an already-subscribed organization",
			Details: fmt.Sprintf("Organization: %s\nPayment: %s\nSuperseded subscription: %s (canceled)\n\n"+
				"A first-payment webhook activated an org that already had a live subscription, which means a "+
				"duplicate checkout got past the pending-checkout guard. Exactly one subscription is live now, but "+
				"the customer may have been charged twice — check Mollie for a refundable payment.",
				orgID, payment.ID, existing.BillingSubscriptionID),
		})
	}

	planID := metadata["plan_id"]
	interval := metadata["interval"]
	country := metadata["country"]
	vatID := metadata["vat_id"]
	limit, _ := strconv.ParseInt(metadata["limit"], 10, 64)
	offerID := metadata["offer_id"]

	// The price the SUBSCRIPTION is created at: an accepted offer's renewal price (the
	// first payment already charged its first price at checkout), else the price list's.
	// An offer that does not match this payment is refused like an unknown price: the
	// money moved, and the failed claim names it for a human.
	var offer *database.BillingOffer
	var priceCents int64
	if offerID != "" {
		o, oerr := d.db.GetBillingOffer(ctx, offerID)
		if oerr != nil {
			d.failClaim(ctx, payment.ID, billingstate.EventFirstPayment, orgID, fmt.Errorf("read offer %s: %w", offerID, oerr))
			return http.StatusInternalServerError
		}
		if o == nil || o.OrganizationID != orgID || o.PlanID != planID || o.EventLimit != limit || o.Interval != interval {
			d.failClaim(ctx, payment.ID, billingstate.EventFirstPayment, orgID,
				fmt.Errorf("offer %s does not match this payment (team, plan, limit or interval)", offerID))
			return http.StatusInternalServerError
		}
		offer = o
		priceCents = o.RenewalPriceCents
	} else {
		list, ok := billing.GetPriceCentsOK(planID, limit, interval)
		if !ok {
			d.failClaim(ctx, payment.ID, billingstate.EventFirstPayment, orgID, fmt.Errorf("unknown price for %s/%d/%s", planID, limit, interval))
			return http.StatusInternalServerError
		}
		priceCents = list
	}
	scenario := d.scenarioFor(country, vatID)
	// totalCents (catalog price + VAT) prices the recurring SUBSCRIPTION; the
	// invoice mirror's net/VAT split derives from the captured amount below.
	_, _, totalCents := billing.ChargeForListPrice(priceCents, scenario, country, d.cfg.VATOSSDestinationRates)

	mollieInterval := mollieIntervalFor(interval)
	description := fmt.Sprintf("Pulse Analytics %s %s", planID, interval)
	webhookURL := d.cfg.MollieWebhookURL()

	// Start the recurring subscription at the END of the first period — the checkout
	// first payment already covered the current period, so an immediate-start sub
	// would double-charge.
	//
	// PROPOSING that start date is legitimately ours (origination); deciding what
	// Mollie charges after it is not. So the date below is a proposal, and what gets
	// STORED is the echo Mollie sends back. Before 15-08-2026 this line computed
	// `addInterval(time.Now(), interval)` — an instant carrying the checkout's
	// time-of-day — and stored that as the schedule. Mollie's wire format is
	// date-only (CreateSubscription.StartDate is a *ShortDate), so the time-of-day
	// was discarded at the API boundary and the two clocks disagreed by up to ~24h
	// on every subscription we ever created.
	//
	// `paidAt` is resolved once, above the already-subscribed guard, because that guard
	// adjudicates ordering with it — one payment, one capture instant, read in one place.
	proposedStart := billing.AddIntervalDate(billing.ChargeDateFromTime(paidAt), interval)

	sched, err := billing.GlobalMollieClient().CreateSubscriptionWithStartDate(
		ctx, payment.CustomerID, totalCents, mollieInterval, description, webhookURL, proposedStart)
	if err != nil {
		d.failClaim(ctx, payment.ID, billingstate.EventFirstPayment, orgID, fmt.Errorf("create subscription: %w", err))
		return http.StatusInternalServerError
	}
	subscriptionID := sched.SubscriptionID
	// Durably record the created sub BEFORE the local apply (migration 160,
	// F-A8) — if the apply fails, the redelivery cancels THIS id instead of
	// minting another subscription. A failed record degrades to the old
	// behaviour with the sub named in the alert.
	if rerr := d.db.RecordWebhookCreatedSubscription(ctx, payment.ID, billingstate.EventFirstPayment, subscriptionID); rerr != nil {
		d.failClaimWithSub(ctx, payment.ID, billingstate.EventFirstPayment, orgID, subscriptionID, fmt.Errorf("record created subscription: %w", rerr))
		return http.StatusInternalServerError
	}

	// The service period this invoice covers, both boundaries from the authority:
	// the payment's own capture instant, and the date Mollie says it will charge
	// next resolved to the start of that day. A delayed webhook replay therefore
	// books the period the money was FOR, not the period it was replayed in.
	periodStart := paidAt
	periodEnd := scheduleBoundary(sched.NextChargeOn, proposedStart)

	// Refuse to act on a garbage amount on a real charge: writing a 0-total
	// invoice mirror would misstate the money. The subscription already exists, so
	// name it for manual compensation (§3.10).
	paidCents, err := parseMollieAmount(payment.Amount)
	if err != nil {
		d.failClaimWithSub(ctx, payment.ID, billingstate.EventFirstPayment, orgID, subscriptionID, fmt.Errorf("parse first payment amount: %w", err))
		return http.StatusInternalServerError
	}
	// The invoice mirror's net/VAT derive from the CAPTURED total, split at the
	// same destination-aware rate the charge used — never from the catalog. The
	// old shape wrote catalog net+VAT against the captured total (F-A2): the
	// moment the price table or VAT scenario changed after checkout, net+VAT ≠
	// total and the row booked to the wrong Odoo grid. The catalog price above
	// keeps its one legitimate job — the recurring subscription's amount.
	mirrorBaseCents, mirrorVATCents := billing.SplitGrossVAT(paidCents, scenario, country, d.cfg.VATOSSDestinationRates)
	// Under an offer below its reference price the invoice is that price minus a discount, and the mirror books the net
	// and VAT Odoo computes from those two lines: the list price (ruling D3), or for a custom offer, which has none, the
	// agreed renewal price standing in for it (ruling D11). A charge at the reference price is one ordinary line.
	var discountNetCents int64
	if offer != nil {
		if split, ok := billing.DiscountLines(offer.InvoiceReferenceCents(), paidCents, scenario, country, d.cfg.VATOSSDestinationRates); ok {
			mirrorBaseCents, mirrorVATCents, discountNetCents = split.NetCents, split.VATCents, split.DiscountNetCents
		}
	}
	if err := d.db.ApplySubscriptionActivation(ctx, database.SubscriptionActivationInput{
		OrgID:          orgID,
		CustomerID:     payment.CustomerID,
		SubscriptionID: subscriptionID,
		PlanID:         planID,
		Interval:       interval,
		PageviewLimit:  limit,
		NextChargeOn:   sched.NextChargeOn,
		MandateID:      payment.MandateID,
		LastPaymentAt:  paidAt,
		LastPaymentID:  payment.ID,
		Invoice: database.InvoiceMirrorInput{
			ProviderPaymentID: payment.ID,
			AmountCents:       int(mirrorBaseCents),
			VATCents:          int(mirrorVATCents),
			TotalCents:        int(paidCents),
			Currency:          mollieCurrency(payment),
			Status:            "paid",
			DocumentType:      "invoice",
			BillingCountry:    country,
			VATScenario:       billing.VATScenarioString(scenario),
			OdooSyncStatus:    billingstate.OdooPending,
			PeriodStart:       &periodStart,
			PeriodEnd:         &periodEnd,
			DiscountNetCents:  int(discountNetCents),
		},
		AgreedOfferID:    offerID,
		WebhookPaymentID: payment.ID,
		WebhookEventType: billingstate.EventFirstPayment,
	}); err != nil {
		// The Mollie subscription was created but the DB tx failed. The claim row
		// records the failure and the alert names the sub id for manual
		// compensation — money and state can no longer silently diverge (P0-3).
		d.failClaimWithSub(ctx, payment.ID, billingstate.EventFirstPayment, orgID, subscriptionID, fmt.Errorf("apply activation: %w", err))
		return http.StatusInternalServerError
	}
	// The composite tx committed (claim marked done inside it): event completed,
	// one first-payment collected.
	recordWebhookCompleted(billingstate.EventFirstPayment)
	recordPaymentPaid("first", paidCents)
	d.refreshHardCeiling(ctx, orgID)

	// Post-commit side effects (all best-effort, durable via the sync worker).
	firstInvoice := d.invoiceDataForOrg(ctx, orgID, payment.ID, mirrorBaseCents, mirrorVATCents, paidCents, description, scenario, &periodStart, &periodEnd)
	firstInvoice.DiscountNetCents = int(discountNetCents)
	d.odoo.Kick(odoosync.Job{
		OrgID:             orgID,
		ProviderPaymentID: payment.ID,
		Invoice:           firstInvoice,
		AmountCents:       paidCents,
		Description:       description,
	})

	if d.alerter != nil {
		d.alerter.FireAsync(alerts.Alert{
			Type:     alerts.NewSubscription,
			Severity: alerts.Info,
			Title:    "New Mollie subscription",
			Details:  fmt.Sprintf("Organization: %s\nPlan: %s (%s)", orgID, planID, interval),
		})
	}
	go triggerGSCFullResync(context.Background(), d.db, orgID, d.triggerSync)

	slog.Info("mollie webhook: first payment processed", "orgID", orgID, "subscriptionID", subscriptionID, "planID", planID)
	return http.StatusOK
}

// ---------- Renewal (§3.7) ----------

// pendingPlanChange is a team's pending plan change, empty when there is none to apply.
type pendingPlanChange struct {
	PlanID   string
	Limit    int64
	Interval string
}

// renewalPlanChange is the pending plan change a renewal applies (and the open amount paid late, which is the renewal
// that failed): a downgrade scheduled for it. An upgrade waiting on its prorated charge (billing.PendingChangeOnPayment)
// is not the renewal's to apply: it applies when that charge, or one of its retries, is paid (handleProrationPaid).
// Applying it here gave the team the larger plan on the old subscription, at the old price, with the prorated amount
// never paid; once a failed upgrade charge was retried for days, a renewal inside those days made that likely. The
// renewal now renews the current plan and leaves the upgrade pending, and the next retry is priced against the period
// this renewal paid for. A change whose timing no price decides ("") applies as before.
func renewalPlanChange(ctx context.Context, offers billing.OfferReader, ob *database.OrganizationBilling) (pendingPlanChange, error) {
	if ob == nil || ob.PendingPlanID == "" {
		return pendingPlanChange{}, nil
	}
	timing, err := billing.PendingChangeTimingOf(ctx, offers, ob)
	if err != nil {
		return pendingPlanChange{}, err
	}
	if timing == billing.PendingChangeOnPayment {
		slog.Info("mollie webhook: an upgrade waiting on its prorated charge stays pending through the renewal",
			"orgID", ob.OrganizationID, "pendingPlanID", ob.PendingPlanID, "pendingLimit", ob.PendingLimit)
		return pendingPlanChange{}, nil
	}
	return pendingPlanChange{PlanID: ob.PendingPlanID, Limit: ob.PendingLimit, Interval: ob.PendingInterval}, nil
}

func (d webhookDeps) handleRenewal(ctx context.Context, payment *billing.MolliePaymentAccessor, orgID string) int {
	orgBilling, err := d.db.GetOrganizationBilling(ctx, orgID)
	if err != nil {
		slog.Error("renewal: get billing failed", "error", err, "orgID", orgID)
		return http.StatusInternalServerError
	}
	if orgBilling == nil {
		// Money captured for an org we cannot bill is a critical inconsistency, not
		// a curiosity. This used to warn and return 200, which told Mollie the
		// charge was durably accepted by a path that accepted nothing. Claim it,
		// fail the claim so the reason is recorded, and 500 so Mollie redelivers
		// while a human is alerted.
		if _, cerr := d.claimWebhookEvent(ctx, payment.ID, billingstate.EventRenewal, orgID); cerr != nil {
			slog.Error("renewal: claim failed for org with no billing row", "error", cerr, "orgID", orgID)
		}
		d.failClaim(ctx, payment.ID, billingstate.EventRenewal, orgID,
			fmt.Errorf("renewal payment for an organization with no billing row"))
		return http.StatusInternalServerError
	}

	// 🔴 The premature-renewal guard that used to sit here is GONE (decision D3).
	//
	// It compared time.Now() against the locally-derived current_period_end and, if
	// the period looked unfinished, recorded the payment id and returned 200. On
	// 15-08-2026 that discarded a real renewal: Mollie charged at 02:50 on the
	// calendar date it schedules against, while the stored instant carried the
	// checkout's 23:24 time-of-day, so the charge arrived ~21h "early" and was
	// dropped — money captured, no invoice, and a 200 that guaranteed Mollie would
	// never redeliver.
	//
	// A wall-clock comparison was standing in for idempotency, and the correct
	// mechanism was already two lines below: the claim ledger, keyed on
	// (payment_id, event_type). A payment id is unique per charge; the clock was a
	// proxy for a question the ledger answers exactly. The test-mode quirk it was
	// written for is empty in production (a live key returns Mollie's 404 for a test
	// payment, which the envelope already acks) and in staging an immediately-fired
	// renewal is exactly what we want processed — it is the E2E fixture that proves
	// this path.
	claimed, err := d.claimWebhookEvent(ctx, payment.ID, billingstate.EventRenewal, orgID)
	if err != nil {
		slog.Error("renewal: claim failed", "error", err, "orgID", orgID)
		return http.StatusInternalServerError
	}
	if !claimed {
		return http.StatusOK
	}

	// The paying subscription must be the org's STORED one (F-A8/A25/A29). A
	// charge from any other sub is an orphan still charging the mandate: the
	// money is real and gets booked, but schedule, status and the pending plan
	// belong to the real subscription — an orphan's charge steering
	// next_charge_on, or applying a scheduled downgrade a cycle early, is the
	// F-A13 failure. Ops is paged with both ids; the fix is cancelling the
	// orphan at Mollie.
	if orgBilling.BillingSubscriptionID != "" && payment.SubscriptionID != "" &&
		payment.SubscriptionID != orgBilling.BillingSubscriptionID {
		return d.handleForeignSubscriptionCharge(ctx, payment, orgBilling, orgID)
	}

	// A prior attempt of this delivery that replaced the subscription to keep the billing day (keepRenewalDay) and then
	// failed before the apply left the replacement recorded: cancel it before deciding again, as settleOpenAmount does
	// (F-A8), so a redelivery never leaves two.
	if priorSub, gerr := d.db.GetWebhookCreatedSubscription(ctx, payment.ID, billingstate.EventRenewal); gerr != nil {
		d.failClaim(ctx, payment.ID, billingstate.EventRenewal, orgID, fmt.Errorf("read prior created subscription: %w", gerr))
		return http.StatusInternalServerError
	} else if priorSub != "" {
		if cerr := billing.GlobalMollieClient().CancelSubscription(ctx, payment.CustomerID, priorSub); cerr != nil && !isMollieAlreadyCanceled(cerr) {
			d.failClaim(ctx, payment.ID, billingstate.EventRenewal, orgID, fmt.Errorf("cancel subscription %s from a prior attempt: %w", priorSub, cerr))
			return http.StatusInternalServerError
		}
		slog.Warn("renewal: cancelled the replacement subscription of a prior failed attempt", "orgID", orgID, "subscriptionID", priorSub)
	}

	// Determine the plan the renewal bills for (a change scheduled for it applied, else current). An upgrade waiting on
	// its prorated charge is not the renewal's to apply (renewalPlanChange).
	pending, err := renewalPlanChange(ctx, d.db, orgBilling)
	if err != nil {
		d.failClaim(ctx, payment.ID, billingstate.EventRenewal, orgID, fmt.Errorf("read when the pending change applies: %w", err))
		return http.StatusInternalServerError
	}
	planID, planInterval := orgBilling.PlanID, orgBilling.BillingInterval
	if pending.PlanID != "" {
		planID, planInterval = pending.PlanID, pending.Interval
	}

	// Read the schedule from the authority BEFORE applying, so the date stored and
	// the period booked are both Mollie's values. On failure the claim is failed and
	// we 500: Mollie redelivers on its own escalating schedule and the ledger's
	// 10-minute reclaim window admits the retry. Exhaustion is backstopped by the
	// reconciler, which refreshes this same column from Mollie on every pass.
	sched, err := billing.GlobalMollieClient().GetSubscription(ctx, orgBilling.BillingCustomerID, payment.SubscriptionID)
	if err != nil {
		d.failClaim(ctx, payment.ID, billingstate.EventRenewal, orgID, fmt.Errorf("read subscription schedule: %w", err))
		return http.StatusInternalServerError
	}

	// Both boundaries are the authority's own values: the payment's capture instant
	// and the next charge date. This is what makes a delayed delivery — or a
	// deliberate replay of a dropped one — book the period the money was FOR.
	paidAt := paymentPaidAt(payment)
	periodStart, periodFrom := paidAt, billing.ChargeDateFromTime(paidAt)

	// 🔴 The month's meter starts where the renewal fell due, for every paid charge of the subscription (ruled
	// 11-12-2026; design 10-12-2026, change 4), as it does for the three ways Pulse collects a late renewal (R244). A
	// retry of Mollie's paid days after the renewal failed started the month at the payment, and the events between the
	// renewal's day and the payment were counted in no month; a direct debit marked paid days after its charge day lost
	// those days the same way (renewalPaidLate). A list Mollie does not answer fails the claim, as the cure's does, and
	// Mollie sends the webhook again.
	late, err := d.renewalPaidLate(ctx, orgBilling, payment, paidAt, planInterval)
	if err != nil {
		d.failClaim(ctx, payment.ID, billingstate.EventRenewal, orgID, fmt.Errorf("read the failed renewal's day: %w", err))
		return http.StatusInternalServerError
	}
	replaced := false
	if !late.renewalDueOn.IsZero() {
		// A retry of Mollie's paid late pays the renewal that failed: the paid period starts on its day and the team keeps
		// its billing day (R240's rule for the other three ways). Mollie documents that a paid retry moves the next charge
		// to the payment plus the interval; when the schedule it states is not one interval after the renewal's day, the
		// subscription is replaced so it is (keepRenewalDay). When Mollie keeps the day itself, nothing is replaced.
		periodStart, periodFrom = late.renewalDueOn.StartOfDayUTC(), late.renewalDueOn
		if keptDay := billing.AddIntervalDate(late.renewalDueOn, planInterval); sched.NextChargeOn != keptDay {
			next, kept, rerr := d.keepRenewalDay(ctx, payment, orgBilling, sched, planID, planInterval, late.renewalDueOn)
			if rerr != nil {
				if next.SubscriptionID != "" {
					d.failClaimWithSub(ctx, payment.ID, billingstate.EventRenewal, orgID, next.SubscriptionID, rerr)
				} else {
					d.failClaim(ctx, payment.ID, billingstate.EventRenewal, orgID, rerr)
				}
				return http.StatusInternalServerError
			}
			if kept {
				slog.Info("renewal: a retry of Mollie's was paid late; the subscription is replaced so the team keeps its billing day",
					"orgID", orgID, "paymentID", payment.ID, "renewalDueOn", late.renewalDueOn.String(),
					"mollieNextChargeOn", sched.NextChargeOn.String(), "nextChargeOn", next.NextChargeOn.String(),
					"endedSubscriptionID", payment.SubscriptionID, "subscriptionID", next.SubscriptionID)
				sched, replaced = next, true
			}
		}
	}
	periodEnd := scheduleBoundary(sched.NextChargeOn, billing.AddIntervalDate(periodFrom, planInterval))

	scenario := d.scenarioFor(orgBilling.BillingCountry, orgBilling.VatID)
	// Refuse to act on a garbage amount on a real charge — a 0-total renewal
	// mirror would misstate the money (§3.10).
	paidCents, err := parseMollieAmount(payment.Amount)
	if err != nil {
		d.failClaim(ctx, payment.ID, billingstate.EventRenewal, orgID, fmt.Errorf("parse renewal amount: %w", err))
		return http.StatusInternalServerError
	}
	// Net/VAT derive from the CAPTURED total (F-A2/F-A22): the old shape read
	// the catalog via deprecated GetPriceCents — a legacy plan id minted a
	// €0.00 invoice mirror against a real charge, and any price-table change
	// after subscription creation booked catalog net+VAT against a different
	// captured total. What Mollie captured is the only money fact here.
	mirrorBaseCents, mirrorVATCents := billing.SplitGrossVAT(paidCents, scenario, orgBilling.BillingCountry, d.cfg.VATOSSDestinationRates)
	split, discounted, err := d.agreedInvoiceSplit(ctx, orgBilling, paidCents, scenario)
	if err != nil {
		d.failClaim(ctx, payment.ID, billingstate.EventRenewal, orgID, fmt.Errorf("read agreed offer: %w", err))
		return http.StatusInternalServerError
	}
	var discountNetCents int64
	if discounted {
		mirrorBaseCents, mirrorVATCents, discountNetCents = split.NetCents, split.VATCents, split.DiscountNetCents
	}
	description := fmt.Sprintf("Pulse Analytics %s %s", planID, planInterval)

	if err := d.db.ApplyRenewal(ctx, database.RenewalInput{
		OrgID:           orgID,
		CustomerID:      orgBilling.BillingCustomerID,
		SubscriptionID:  renewedSubscriptionID(payment.SubscriptionID, sched, replaced),
		NextChargeOn:    sched.NextChargeOn,
		LastPaymentAt:   paidAt,
		LastPaymentID:   payment.ID,
		PendingPlanID:   pending.PlanID,
		PendingLimit:    pending.Limit,
		PendingInterval: pending.Interval,
		Invoice: database.InvoiceMirrorInput{
			ProviderPaymentID: payment.ID,
			AmountCents:       int(mirrorBaseCents),
			VATCents:          int(mirrorVATCents),
			TotalCents:        int(paidCents),
			Currency:          mollieCurrency(payment),
			Status:            "paid",
			DocumentType:      "invoice",
			BillingCountry:    orgBilling.BillingCountry,
			VATScenario:       billing.VATScenarioString(scenario),
			OdooSyncStatus:    billingstate.OdooPending,
			PeriodStart:       &periodStart,
			PeriodEnd:         &periodEnd,
			DiscountNetCents:  int(discountNetCents),
		},
		WebhookPaymentID: payment.ID,
		WebhookEventType: billingstate.EventRenewal,
		UsageAnchorAt:    late.usageAnchorAt,
		NewSubscription:  replaced,
	}); err != nil {
		d.failClaim(ctx, payment.ID, billingstate.EventRenewal, orgID, fmt.Errorf("apply renewal: %w", err))
		return http.StatusInternalServerError
	}
	// The composite tx committed (claim marked done inside it): event completed,
	// one renewal collected.
	recordWebhookCompleted(billingstate.EventRenewal)
	recordPaymentPaid("renewal", paidCents)
	d.refreshHardCeiling(ctx, orgID)

	// Notify + invoice (best-effort, durable).
	if notifPayload, merr := json.Marshal(notifications.BillingPlanRenewedPayload{PlanID: planID, NextBillingAt: periodEnd}); merr == nil {
		linkURL := "/settings/organization/billing"
		linkLabel := "view_billing"
		if _, _, ferr := d.db.CreateAndFanoutEvent(ctx, orgID, notifications.BillingPlanRenewed, notifPayload, &linkURL, &linkLabel,
			messaging.ProduceOpts{DedupKey: "billing_plan_renewed:" + orgID + ":" + payment.ID}); ferr != nil {
			slog.Error("renewal: fan out notification failed", "error", ferr, "orgID", orgID)
		}
	}
	renewalInvoice := d.invoiceDataForOrg(ctx, orgID, payment.ID, mirrorBaseCents, mirrorVATCents, paidCents, description, scenario, &periodStart, &periodEnd)
	renewalInvoice.DiscountNetCents = int(discountNetCents)
	d.odoo.Kick(odoosync.Job{
		OrgID:             orgID,
		ProviderPaymentID: payment.ID,
		Invoice:           renewalInvoice,
		AmountCents:       paidCents,
		Description:       description,
	})

	slog.Info("mollie webhook: renewal processed", "orgID", orgID, "paymentID", payment.ID)
	return http.StatusOK
}

// handleForeignSubscriptionCharge books a paid charge whose subscription is NOT
// the org's stored one (see the call site in handleRenewal). Mirror + Odoo only
// — the org row is not touched — plus the divergence counter and a Critical
// alert naming both subscriptions.
func (d webhookDeps) handleForeignSubscriptionCharge(ctx context.Context, payment *billing.MolliePaymentAccessor, orgBilling *database.OrganizationBilling, orgID string) int {
	paidCents, err := parseMollieAmount(payment.Amount)
	if err != nil {
		d.failClaim(ctx, payment.ID, billingstate.EventRenewal, orgID, fmt.Errorf("parse foreign-subscription amount: %w", err))
		return http.StatusInternalServerError
	}
	scenario := d.scenarioFor(orgBilling.BillingCountry, orgBilling.VatID)
	baseCents, vatCents := billing.SplitGrossVAT(paidCents, scenario, orgBilling.BillingCountry, d.cfg.VATOSSDestinationRates)
	description := "Pulse Analytics charge (unrecognized subscription)"
	paidAt := paymentPaidAt(payment)
	if err := d.db.ApplyInvoiceMirrorOnly(ctx, orgID, database.InvoiceMirrorInput{
		ProviderPaymentID: payment.ID,
		AmountCents:       int(baseCents),
		VATCents:          int(vatCents),
		TotalCents:        int(paidCents),
		Currency:          mollieCurrency(payment),
		Status:            "paid",
		DocumentType:      "invoice",
		BillingCountry:    orgBilling.BillingCountry,
		VATScenario:       billing.VATScenarioString(scenario),
		OdooSyncStatus:    billingstate.OdooPending,
		PeriodStart:       &paidAt,
	}, payment.ID, billingstate.EventRenewal); err != nil {
		d.failClaim(ctx, payment.ID, billingstate.EventRenewal, orgID, fmt.Errorf("book foreign-subscription charge: %w", err))
		return http.StatusInternalServerError
	}
	recordWebhookCompleted(billingstate.EventRenewal)
	recordPaymentPaid("renewal", paidCents)
	metrics.BillingStateDivergence.Inc()

	d.odoo.Kick(odoosync.Job{
		OrgID:             orgID,
		ProviderPaymentID: payment.ID,
		Invoice:           invoiceDataFromBilling(orgBilling, payment.ID, baseCents, vatCents, paidCents, description, scenario, time.Now(), &paidAt, nil),
		AmountCents:       paidCents,
		Description:       description,
	})
	if d.alerter != nil {
		d.alerter.FireAsync(alerts.Alert{
			Type:     alerts.BillingWebhookFailed,
			Severity: alerts.Critical,
			Title:    "Charge from a subscription we have no record of",
			Details: fmt.Sprintf("Organization: %s\nPayment: %s\nPaying subscription: %s\nStored subscription: %s\nThe money is booked; the paying subscription is an ORPHAN still charging the mandate — cancel it at Mollie.",
				orgID, payment.ID, payment.SubscriptionID, orgBilling.BillingSubscriptionID),
		})
	}
	slog.Error("mollie webhook: charge from an unrecognized subscription — booked, org state untouched",
		"orgID", orgID, "paymentID", payment.ID, "payingSub", payment.SubscriptionID, "storedSub", orgBilling.BillingSubscriptionID)
	return http.StatusOK
}

// ---------- Upgrade proration paid/failed (§3.3) ----------

func (d webhookDeps) handleProrationPaid(ctx context.Context, payment *billing.MolliePaymentAccessor, metadata map[string]string, orgID string) int {
	claimed, err := d.claimWebhookEvent(ctx, payment.ID, billingstate.EventProration, orgID)
	if err != nil {
		slog.Error("proration: claim failed", "error", err, "orgID", orgID)
		return http.StatusInternalServerError
	}
	if !claimed {
		return http.StatusOK
	}

	// Same F-A8 convergence as handleFirstPayment: cancel a prior failed
	// attempt's recorded subscription before creating a replacement.
	if priorSub, gerr := d.db.GetWebhookCreatedSubscription(ctx, payment.ID, billingstate.EventProration); gerr != nil {
		d.failClaim(ctx, payment.ID, billingstate.EventProration, orgID, fmt.Errorf("read prior created subscription: %w", gerr))
		return http.StatusInternalServerError
	} else if priorSub != "" {
		if cerr := billing.GlobalMollieClient().CancelSubscription(ctx, payment.CustomerID, priorSub); cerr != nil && !isMollieAlreadyCanceled(cerr) {
			d.failClaim(ctx, payment.ID, billingstate.EventProration, orgID, fmt.Errorf("cancel orphaned subscription %s from a prior attempt: %w", priorSub, cerr))
			return http.StatusInternalServerError
		}
		slog.Warn("proration: canceled orphaned subscription from a prior failed attempt", "orgID", orgID, "subscriptionID", priorSub)
	}

	orgBilling, err := d.db.GetOrganizationBilling(ctx, orgID)
	if err != nil || orgBilling == nil {
		d.failClaim(ctx, payment.ID, billingstate.EventProration, orgID, fmt.Errorf("get billing: %w", err))
		return http.StatusInternalServerError
	}

	// The new plan comes from the payment metadata (set in handleUpgrade).
	newPlanID := metadata["plan_id"]
	newInterval := metadata["interval"]
	newLimit, _ := strconv.ParseInt(metadata["limit"], 10, 64)
	if newPlanID == "" || newInterval == "" || newLimit == 0 {
		// Fall back to the pending change recorded at request time.
		newPlanID, newInterval, newLimit = orgBilling.PendingPlanID, orgBilling.PendingInterval, orgBilling.PendingLimit
	}
	if newPlanID == "" {
		d.failClaim(ctx, payment.ID, billingstate.EventProration, orgID, fmt.Errorf("no target plan for proration upgrade"))
		return http.StatusInternalServerError
	}

	scenario := d.scenarioFor(orgBilling.BillingCountry, orgBilling.VatID)
	// GetPriceCentsOK, never the deprecated 0-sentinel variant (F-A22): a miss
	// here would mint a REPLACEMENT Mollie subscription charging €0.00 every
	// cycle — a real customer on a free ride and a mirror full of zeros.
	newPriceCents, ok := billing.GetPriceCentsOK(newPlanID, newLimit, newInterval)
	if !ok {
		d.failClaim(ctx, payment.ID, billingstate.EventProration, orgID,
			fmt.Errorf("no catalog price for %s/%d/%s — refusing to create a €0 subscription", newPlanID, newLimit, newInterval))
		return http.StatusInternalServerError
	}
	_, _, newTotalCents := billing.ChargeForListPrice(newPriceCents, scenario, orgBilling.BillingCountry, d.cfg.VATOSSDestinationRates)

	// Cancel the old Mollie subscription (tolerate already-gone), then create the
	// new future-dated subscription — grant follows money.
	if orgBilling.BillingCustomerID != "" && orgBilling.BillingSubscriptionID != "" {
		if cerr := billing.GlobalMollieClient().CancelSubscription(ctx,
			orgBilling.BillingCustomerID, orgBilling.BillingSubscriptionID); cerr != nil && !isMollieAlreadyCanceled(cerr) {
			d.failClaim(ctx, payment.ID, billingstate.EventProration, orgID, fmt.Errorf("cancel old subscription: %w", cerr))
			return http.StatusInternalServerError
		}
	}
	mollieInterval := mollieIntervalFor(newInterval)
	description := fmt.Sprintf("Pulse Analytics %s %s", newPlanID, newInterval)
	webhookURL := d.cfg.MollieWebhookURL()
	// The proposed first charge date for the replacement subscription — origination,
	// legitimately ours. What gets STORED is the echo Mollie returns, and the
	// invoice period runs from the payment's own capture instant to that date.
	paidAt := paymentPaidAt(payment)
	proposedNextCycle := billing.AddIntervalDate(billing.ChargeDateFromTime(paidAt), newInterval)
	sched, err := billing.GlobalMollieClient().CreateSubscriptionWithStartDate(
		ctx, orgBilling.BillingCustomerID, newTotalCents, mollieInterval, description, webhookURL, proposedNextCycle)
	if err != nil {
		d.failClaim(ctx, payment.ID, billingstate.EventProration, orgID, fmt.Errorf("create new subscription: %w", err))
		return http.StatusInternalServerError
	}
	newSubID := sched.SubscriptionID
	// Durable orphan record BEFORE the apply (F-A8), as in handleFirstPayment.
	if rerr := d.db.RecordWebhookCreatedSubscription(ctx, payment.ID, billingstate.EventProration, newSubID); rerr != nil {
		d.failClaimWithSub(ctx, payment.ID, billingstate.EventProration, orgID, newSubID, fmt.Errorf("record created subscription: %w", rerr))
		return http.StatusInternalServerError
	}
	periodStart := paidAt
	nextCycle := scheduleBoundary(sched.NextChargeOn, proposedNextCycle)

	// Split the proration payment gross into net + VAT for the invoice mirror,
	// at the same destination-aware rate the charge used.
	paidCents, err := parseMollieAmount(payment.Amount)
	if err != nil {
		d.failClaim(ctx, payment.ID, billingstate.EventProration, orgID, fmt.Errorf("parse proration amount: %w", err))
		return http.StatusInternalServerError
	}
	baseCents, vatCents := billing.SplitGrossVAT(paidCents, scenario, orgBilling.BillingCountry, d.cfg.VATOSSDestinationRates)
	prorationDesc := "Pulse Analytics upgrade proration"

	if err := d.db.ApplyUpgrade(ctx, database.UpgradeInput{
		OrgID:          orgID,
		CustomerID:     orgBilling.BillingCustomerID,
		SubscriptionID: newSubID,
		PlanID:         newPlanID,
		Interval:       newInterval,
		PageviewLimit:  newLimit,
		NextChargeOn:   sched.NextChargeOn,
		LastPaymentID:  payment.ID,
		Invoice: database.InvoiceMirrorInput{
			ProviderPaymentID: payment.ID,
			AmountCents:       int(baseCents),
			VATCents:          int(vatCents),
			TotalCents:        int(paidCents),
			Currency:          "EUR",
			Status:            "paid",
			DocumentType:      "invoice",
			BillingCountry:    orgBilling.BillingCountry,
			VATScenario:       billing.VATScenarioString(scenario),
			OdooSyncStatus:    billingstate.OdooPending,
			PeriodStart:       &periodStart,
			PeriodEnd:         &nextCycle,
		},
		WebhookPaymentID: payment.ID,
		WebhookEventType: billingstate.EventProration,
	}); err != nil {
		d.failClaimWithSub(ctx, payment.ID, billingstate.EventProration, orgID, newSubID, fmt.Errorf("apply upgrade: %w", err))
		return http.StatusInternalServerError
	}
	// The composite tx committed (claim marked done inside it): event completed,
	// one proration payment collected. ApplyUpgrade cleared the pending change and,
	// with it, the upgrade's retry state (migration 301): a paid retry ends the retries.
	recordWebhookCompleted(billingstate.EventProration)
	recordPaymentPaid("proration", paidCents)
	if orgBilling.UpgradeRetries > 0 {
		metrics.BillingUpgradeRetries.WithLabelValues(metrics.UpgradeRetryPaid).Inc()
	}
	d.refreshHardCeiling(ctx, orgID)

	d.odoo.Kick(odoosync.Job{
		OrgID:             orgID,
		ProviderPaymentID: payment.ID,
		Invoice:           invoiceDataFromBilling(orgBilling, payment.ID, baseCents, vatCents, paidCents, prorationDesc, scenario, time.Now(), &periodStart, &nextCycle),
		AmountCents:       paidCents,
		Description:       prorationDesc,
	})
	// A tier upgrade just landed → GSC full resync.
	go triggerGSCFullResync(context.Background(), d.db, orgID, d.triggerSync)

	slog.Info("mollie webhook: proration upgrade applied", "orgID", orgID, "paymentID", payment.ID, "newPlanID", newPlanID)
	return http.StatusOK
}

// ---------- Payment failure / dunning (§3.8) ----------

func (d webhookDeps) handlePaymentFailure(ctx context.Context, payment *billing.MolliePaymentAccessor, metadata map[string]string, orgID string) int {
	// A failed upgrade charge (the first one or a retry) grants nothing, so there is nothing to reverse (design §3.3):
	// it schedules the next retry or drops the upgrade (handleUpgradeChargeFailure).
	if metadata["type"] == billing.PaymentTypeProrationUpgrade {
		claimed, err := d.claimWebhookEvent(ctx, payment.ID, billingstate.EventFailure, orgID)
		if err != nil {
			slog.Error("proration failure: claim failed", "error", err, "orgID", orgID)
			return http.StatusInternalServerError
		}
		if !claimed {
			return http.StatusOK
		}
		return d.handleUpgradeChargeFailure(ctx, payment, metadata, orgID)
	}

	claimed, err := d.claimWebhookEvent(ctx, payment.ID, billingstate.EventFailure, orgID)
	if err != nil {
		slog.Error("payment failure: claim failed", "error", err, "orgID", orgID)
		return http.StatusInternalServerError
	}
	if !claimed {
		return http.StatusOK
	}

	// A failure that happened before the workspace's last successful payment is superseded: that payment (a later
	// renewal, or the open amount paid at a card change) settled what this one left open. As the first-payment path's
	// stale-replay guard, Mollie's clock adjudicates; applying it would put a paid workspace back into dunning.
	orgBilling, err := d.db.GetOrganizationBilling(ctx, orgID)
	if err != nil {
		d.failClaim(ctx, payment.ID, billingstate.EventFailure, orgID, fmt.Errorf("read billing before applying a failure: %w", err))
		return http.StatusInternalServerError
	}
	if failedAt := paymentFailedAt(payment); orgBilling != nil && orgBilling.LastPaymentAt != nil && failedAt.Before(*orgBilling.LastPaymentAt) {
		// Whatever else it is, it is no longer a payment Mollie holds (migration 322): forgotten if the row records it.
		if _, err := d.db.EndMollieRetryPayment(ctx, orgID, payment.ID); err != nil {
			d.failClaim(ctx, payment.ID, billingstate.EventFailure, orgID, fmt.Errorf("forget a superseded failure as Mollie's retry: %w", err))
			return http.StatusInternalServerError
		}
		if err := d.db.CompleteWebhookEvent(ctx, payment.ID, billingstate.EventFailure); err != nil {
			d.failClaim(ctx, payment.ID, billingstate.EventFailure, orgID, fmt.Errorf("complete a superseded failure: %w", err))
			return http.StatusInternalServerError
		}
		recordWebhookCompleted(billingstate.EventFailure)
		slog.Warn("mollie webhook: payment failure predates the last successful payment, not applied",
			"orgID", orgID, "paymentID", payment.ID, "failedAt", failedAt, "lastPaymentAt", orgBilling.LastPaymentAt)
		return http.StatusOK
	}

	// The first failed renewal of an episode is the one the team hears about. Mollie then retries the charge up to five
	// times, once a day, and each retry is a new payment that lands here when it fails too; until 06-12-2026 each one
	// sent the dunning email again (up to six in six days, billing audit 06-12-2026 F13). Read before the apply: the apply
	// sets payment_failed_at once per episode, and the payment that ends the episode clears it.
	startsEpisode := failureStartsEpisode(orgBilling)

	// active → past_due, set-once payment_failed_at. Entitlements kept during the
	// dunning grace window; the lifecycle worker cancels after BILLING_DUNNING_DAYS.
	if err := d.db.ApplyPaymentFailure(ctx, orgID, time.Now(), payment.ID, billingstate.EventFailure); err != nil {
		d.failClaim(ctx, payment.ID, billingstate.EventFailure, orgID, fmt.Errorf("apply payment failure: %w", err))
		return http.StatusInternalServerError
	}
	// The composite tx committed (claim marked done inside it): failure event
	// processed; the recurring subscription charge failed → a renewal payment failed.
	recordWebhookCompleted(billingstate.EventFailure)
	metrics.BillingPayments.WithLabelValues("renewal", "failed").Inc()
	// What the failed renewal tried to take is the open amount the Billing page shows and a Pay now asks for (migration
	// 321), stored once per failure.
	d.recordOpenAmount(ctx, payment, orgID)

	// Mollie ends a card subscription at its first declined renewal, and a SEPA one after its own retries: from then on
	// Pulse tries the renewal itself (ruling R163). The failure is applied and its claim completed above, so this sends
	// nothing and changes no answer to Mollie. 🔴 Before the email: the email names the next try only when one is
	// scheduled when it goes out (ruling R237), and the team joins the tries here.
	d.startRenewalRetries(ctx, orgID)
	if !startsEpisode {
		metrics.BillingDunningEmails.WithLabelValues(dunningSkippedRetry).Inc()
		slog.Info("mollie webhook: a retry of an open failed renewal failed too; the team was told at the first failure",
			"paymentID", payment.ID, "status", payment.Status, "orgID", orgID)
	} else {
		d.notifyPaymentFailed(ctx, payment, orgID, dunningKindRenewal)
		slog.Warn("mollie webhook: payment failed — org moved to past_due", "paymentID", payment.ID, "status", payment.Status, "orgID", orgID)
	}
	return http.StatusOK
}

// startRenewalRetries lets a team whose renewal just failed join Pulse's own tries, once Mollie has ended its
// subscription (jobs.JoinRenewalRetries, billing.StartRenewalRetries): a declined card ends it at once, a SEPA renewal
// after Mollie's own retries. While the subscription is live Mollie retries the renewal itself and Pulse schedules
// nothing: never two parties charging one period. Runs under the dispatch's billing lock after the failure is applied,
// and is best-effort: a subscription Mollie did not tell us about, or a write that failed, is left to the reconciler,
// which reads every past-due team's subscription each hour and lets the team join the same way.
func (d webhookDeps) startRenewalRetries(ctx context.Context, orgID string) {
	ob, err := d.db.GetOrganizationBilling(ctx, orgID)
	if err != nil {
		metrics.BillingRenewalRetries.WithLabelValues(metrics.RenewalRetryError).Inc()
		slog.Error("renewal retries: reading the billing row after a failed renewal failed; the reconciler checks within the hour",
			"error", err, "orgID", orgID)
		return
	}
	if ok, why := billing.RenewalRetriesMayStart(ob); !ok {
		slog.Debug("renewal retries: the team does not join", "orgID", orgID, "reason", why)
		return
	}
	client := billing.GlobalMollieClient()
	sched, err := client.GetSubscription(ctx, ob.BillingCustomerID, ob.BillingSubscriptionID)
	if err != nil {
		metrics.BillingRenewalRetries.WithLabelValues(metrics.RenewalRetryDeferred).Inc()
		slog.Warn("renewal retries: Mollie did not say whether it ended the subscription; the reconciler reads it within the hour",
			"error", err, "orgID", orgID, "subscriptionID", ob.BillingSubscriptionID)
		return
	}
	if _, err := jobs.JoinRenewalRetries(ctx, d.db, client, ob, sched, time.Now(), "payment webhook"); err != nil {
		metrics.BillingRenewalRetries.WithLabelValues(metrics.RenewalRetryError).Inc()
		slog.Error("renewal retries: the team could not join; the reconciler tries again within the hour", "error", err, "orgID", orgID)
	}
}

// dunningSkippedRetry is the dunning email counter's outcome for a failed renewal that sends nothing because it is a
// retry of an episode the team was already told about (failureStartsEpisode).
const dunningSkippedRetry = "skipped_retry"

// failureStartsEpisode reports whether a failed renewal opens a failure episode, read from the team's billing row as
// it was before the failure is applied: no open failure (payment_failed_at is set once per episode and cleared by the
// payment that ends it, a renewal, a retry that succeeds or the open amount paid at a card change). A row that cannot
// be read counts as a new episode: telling a team twice beats telling it never.
func failureStartsEpisode(before *database.OrganizationBilling) bool {
	return before == nil || before.PaymentFailedAt == nil
}

// handleUpgradeChargeFailure settles a failed upgrade charge, the first one or a retry, its claim already held (migration
// 301). Mollie never retries a one-off payment, so Pulse does, as Mollie retries a renewal (billing.NextUpgradeFailureStep):
//   - retries left: the plan and the pending upgrade stay, and the next retry is due a day after the failure, charged by
//     the billing pass. The team is told once, at the upgrade's first failure, where the payment-failed email's "We'll
//     try the charge again automatically" is then true; a failed retry sends nothing (the same episode idea as a
//     renewal's, failureStartsEpisode).
//   - the last retry failed: the upgrade is dropped as a failed charge always dropped it (ApplyProrationFailure: the
//     pending change and its retry state cleared, the plan kept), with no new message.
//   - not the charge the pending upgrade waits on (no upgrade is pending, another change is, or the upgrade waits on
//     another charge): nothing changes and nobody is told.
//
// Every path completes the claim in the transaction that writes its outcome, or fails it.
func (d webhookDeps) handleUpgradeChargeFailure(ctx context.Context, payment *billing.MolliePaymentAccessor, metadata map[string]string, orgID string) int {
	ob, err := d.db.GetOrganizationBilling(ctx, orgID)
	if err != nil {
		d.failClaim(ctx, payment.ID, billingstate.EventFailure, orgID, fmt.Errorf("read billing before settling an upgrade charge failure: %w", err))
		return http.StatusInternalServerError
	}
	step := billing.NextUpgradeFailureStep(ob, payment.ID, metadata, paymentFailedAt(payment))
	// What the failed charge asked for: kept while the retries run and named by the retries-ended email when they end. An
	// amount Mollie states in a form that does not parse names none (0), and the email then names the one kept before.
	failedCents, aerr := parseMollieAmount(payment.Amount)
	if aerr != nil {
		slog.Warn("mollie webhook: a failed upgrade charge's amount does not parse; the retries-ended email names the one kept before",
			"orgID", orgID, "paymentID", payment.ID, "error", aerr)
		failedCents = 0
	}
	switch step.Action {
	case billing.UpgradeFailureRetry:
		scheduled, err := d.db.ScheduleUpgradeRetry(ctx, database.UpgradeRetrySchedule{
			OrgID:             orgID,
			Retries:           step.Retries,
			PaymentID:         payment.ID,
			DueAt:             step.RetryAt,
			ClaimPaymentID:    payment.ID,
			ClaimEventType:    billingstate.EventFailure,
			FailedAmountCents: failedCents,
		})
		if err != nil {
			d.failClaim(ctx, payment.ID, billingstate.EventFailure, orgID, fmt.Errorf("schedule the upgrade's next retry: %w", err))
			return http.StatusInternalServerError
		}
		recordWebhookCompleted(billingstate.EventFailure)
		metrics.BillingPayments.WithLabelValues("proration", "failed").Inc()
		if !scheduled {
			// The row moved between the read and the write, which the billing lock should make impossible: nothing was
			// scheduled, and nobody is told of a retry that will not happen.
			slog.Error("mollie webhook: an upgrade charge failed and its retry could not be scheduled; the billing row changed under the lock",
				"orgID", orgID, "paymentID", payment.ID, "retries", step.Retries)
			return http.StatusOK
		}
		metrics.BillingUpgradeRetries.WithLabelValues(metrics.UpgradeRetryScheduled).Inc()
		if step.Notify {
			d.notifyPaymentFailed(ctx, payment, orgID, dunningKindUpgrade)
		} else {
			metrics.BillingDunningEmails.WithLabelValues(dunningSkippedRetry).Inc()
		}
		slog.Info("mollie webhook: an upgrade charge failed; plan and pending upgrade kept, next retry scheduled",
			"orgID", orgID, "paymentID", payment.ID, "retriesMade", step.Retries, "retryAt", step.RetryAt, "notified", step.Notify)
		return http.StatusOK
	case billing.UpgradeFailureGiveUp:
		// One tx (F-A16): clear-pending and claim-completion used to be two
		// statements — a crash between them registered the redelivery's 200 as
		// `unattributed`, a false CRITICAL on writes that were idempotent.
		if err := d.db.ApplyProrationFailure(ctx, orgID, payment.ID, billingstate.EventFailure, failedCents); err != nil {
			d.failClaim(ctx, payment.ID, billingstate.EventFailure, orgID, fmt.Errorf("clear pending: %w", err))
			return http.StatusInternalServerError
		}
		recordWebhookCompleted(billingstate.EventFailure)
		metrics.BillingPayments.WithLabelValues("proration", "failed").Inc()
		metrics.BillingUpgradeRetries.WithLabelValues(metrics.UpgradeRetryGivenUp).Inc()
		metrics.BillingDunningEmails.WithLabelValues(dunningSkippedRetry).Inc()
		slog.Warn("mollie webhook: the last retry of an upgrade charge failed; upgrade dropped, plan kept, its owner is told by the billing pass",
			"orgID", orgID, "paymentID", payment.ID, "retriesMade", step.Retries)
		return http.StatusOK
	default:
		if err := d.db.CompleteWebhookEvent(ctx, payment.ID, billingstate.EventFailure); err != nil {
			d.failClaim(ctx, payment.ID, billingstate.EventFailure, orgID, fmt.Errorf("complete an upgrade charge failure that changes nothing: %w", err))
			return http.StatusInternalServerError
		}
		recordWebhookCompleted(billingstate.EventFailure)
		metrics.BillingPayments.WithLabelValues("proration", "failed").Inc()
		slog.Info("mollie webhook: a failed upgrade charge the pending upgrade does not wait on; nothing changed",
			"orgID", orgID, "paymentID", payment.ID, "reason", step.Reason)
		return http.StatusOK
	}
}

// markCheckoutFailed records that a checkout's payment did not go through (failed, expired or cancelled at Mollie), so
// the page the person returns to after paying can say so at once (database.MarkCheckoutFailed; billing audit
// 06-12-2026, fault 9). Only the payment the team's checkout marker names is marked; any other unsuccessful payment
// (a payment-method check, a cure, a payment of an older checkout) changes nothing. Best-effort: a failed write leaves
// the page to its confirmation window, as before.
func (d webhookDeps) markCheckoutFailed(ctx context.Context, payment *billing.MolliePaymentAccessor, orgID string) {
	if d.db == nil || orgID == "" || payment == nil {
		return
	}
	marked, err := d.db.MarkCheckoutFailed(ctx, orgID, payment.ID)
	if err != nil {
		slog.Error("mollie webhook: recording a checkout's unsuccessful payment failed", "error", err, "paymentID", payment.ID, "orgID", orgID)
		return
	}
	if marked {
		slog.Info("mollie webhook: a checkout's payment did not go through", "paymentID", payment.ID, "status", payment.Status, "orgID", orgID)
	}
}

// endPayNow forgets a team's Pay now whose payment did not go through (failed, expired or canceled at Mollie), so the
// Billing page no longer says a payment is being processed and a Pay now, a try or the card change's open amount may go
// ahead again (database.EndPayNow; migration 321). Nothing else changes: the team stays past due, and nobody is told
// here (the route that made the payment answers the person, and the payment-failed email went at the renewal's
// failure). Only the payment the row names is forgotten, so the webhook after the route's own wait, or twice, changes
// nothing. A write that fails answers 500, and Mollie sends the payment again.
func (d webhookDeps) endPayNow(ctx context.Context, payment *billing.MolliePaymentAccessor, orgID string) int {
	ended, err := d.db.EndPayNow(ctx, orgID, payment.ID)
	if err != nil {
		slog.Error("mollie webhook: a Pay now that did not go through could not be forgotten; Mollie sends it again",
			"error", err, "paymentID", payment.ID, "orgID", orgID)
		return http.StatusInternalServerError
	}
	slog.Info("mollie webhook: a Pay now did not go through", "paymentID", payment.ID, "status", payment.Status,
		"orgID", orgID, "forgotten", ended)
	return http.StatusOK
}

// endMollieRetry forgets a charge of the team's subscription that Mollie cancelled, when the row records it as Mollie's
// own retry of the failed renewal (database.EndMollieRetryPayment, migration 322), so the Billing page no longer says a
// payment is being processed and a Pay now may go ahead. Only the payment the row names is forgotten, so a redelivery
// changes nothing. A failed or expired charge is forgotten by the failure's own apply (database.ApplyPaymentFailure). A
// write that fails answers 500, and Mollie sends the payment again.
func (d webhookDeps) endMollieRetry(ctx context.Context, payment *billing.MolliePaymentAccessor, orgID string) int {
	ended, err := d.db.EndMollieRetryPayment(ctx, orgID, payment.ID)
	if err != nil {
		slog.Error("mollie webhook: a cancelled charge of the subscription could not be forgotten as Mollie's retry; Mollie sends it again",
			"error", err, "paymentID", payment.ID, "orgID", orgID)
		return http.StatusInternalServerError
	}
	if ended {
		slog.Info("mollie webhook: Mollie's retry of a failed renewal was cancelled; no longer shown as being processed",
			"paymentID", payment.ID, "orgID", orgID)
	}
	return http.StatusOK
}

// recordOpenAmount stores a failed renewal's amount as the team's open amount, while none is known for its failure
// (database.SetOpenAmountIfUnknown; migration 321): what the Billing page shows and a Pay now asks for. Best-effort,
// after the failure is applied: an amount not stored here is filled by the reconciler's next read of the team's
// subscription.
func (d webhookDeps) recordOpenAmount(ctx context.Context, payment *billing.MolliePaymentAccessor, orgID string) {
	cents, err := parseMollieAmount(payment.Amount)
	currency := mollieCurrency(payment)
	if err != nil || cents <= 0 {
		slog.Warn("mollie webhook: the failed renewal states no amount; the open amount waits for the reconciler",
			"error", err, "paymentID", payment.ID, "orgID", orgID)
		return
	}
	if _, err := d.db.SetOpenAmountIfUnknown(ctx, orgID, cents, currency); err != nil {
		slog.Error("mollie webhook: the open amount of a failed renewal could not be stored; the reconciler fills it",
			"error", err, "paymentID", payment.ID, "orgID", orgID)
	}
}

// notifyPaymentFailed sends the dunning email + in-app notification (best-effort). The email goes to the team's owner
// by user id (ruling R141, 07-12-2026), the in-app notice to every member, as before. kind is the payment that
// failed (dunningKindRenewal, dunningKindUpgrade): it decides which next try the email names.
func (d webhookDeps) notifyPaymentFailed(ctx context.Context, payment *billing.MolliePaymentAccessor, orgID, kind string) {
	amountCents, _ := parseMollieAmount(payment.Amount)
	// Through Dittofeed when the dunning email's send key moves (plan "The four
	// direct billing emails through Dittofeed"): routed here, and sent by
	// RoutedDunningEmailSender when its journey hands it back. Its recipient and its next try are read when it goes out.
	if d.relay != nil && routeDunningEmail(ctx, d.db, orgID, payment.ID, amountCents, kind) {
		sendDunningEmail(ctx, d.db, d.relay, amountCents, d.cfg.FrontendURL, orgID, kind)
	}
	if payloadJSON, merr := json.Marshal(notifications.BillingPaymentFailedPayload{Amount: amountCents, Currency: mollieCurrency(payment)}); merr == nil {
		linkURL := "/settings/organization/billing"
		linkLabel := "update_payment_method"
		if _, _, ferr := d.db.CreateAndFanoutEvent(ctx, orgID, notifications.BillingPaymentFailed, payloadJSON, &linkURL, &linkLabel,
			messaging.ProduceOpts{DedupKey: "billing_payment_failed:" + orgID + ":" + payment.ID}); ferr != nil {
			slog.Error("payment failed: fan out notification failed", "error", ferr, "orgID", orgID)
		}
	}
}

// dunningEmail is what the dunning email's routed message carries: the amount and the kind of payment that failed, and
// no recipient (the team's owner, and the next try the email names, are read when the email goes out).
type dunningEmail struct {
	AmountCents int64 `json:"amount_cents"`
	// Kind is dunningKindRenewal or dunningKindUpgrade; "" in a message routed before it was carried, which is read as
	// the row tells (dunningNextTry).
	Kind string `json:"kind,omitempty"`
}

// The kinds of payment the dunning email is sent for (dunningEmail.Kind): a renewal of the subscription, or an upgrade's
// prorated charge (its first failure only: billing.NextUpgradeFailureStep's Notify).
const (
	dunningKindRenewal = "renewal"
	dunningKindUpgrade = "upgrade"
)

// dunningEmailStore is what sending the dunning email reads (*database.Client): the team's owner, its recipient, and the
// team's billing row, for the next try the email names.
type dunningEmailStore interface {
	database.TeamOwnerReader
	GetOrganizationBilling(ctx context.Context, orgID string) (*database.OrganizationBilling, error)
}

// sendRouter is the route decision a send asks before it goes out (*database.Client).
type sendRouter interface {
	RouteSend(ctx context.Context, key notifications.NotificationType, orgID, messageID string, request json.RawMessage) bool
}

// routeDunningEmail reports whether a failed payment's dunning email goes out
// now (database.RouteSend). False: it is routed through Dittofeed, and
// RoutedDunningEmailSender sends it when its journey hands it back. Keyed by the
// payment, which the webhook claim in front of notifyPaymentFailed handles once.
func routeDunningEmail(ctx context.Context, r sendRouter, orgID, paymentID string, amountCents int64, kind string) bool {
	req, err := json.Marshal(dunningEmail{AmountCents: amountCents, Kind: kind})
	if err != nil {
		return true
	}
	key := database.SendPaymentFailedEmail
	return r.RouteSend(ctx, key, orgID, string(key)+":"+orgID+":"+paymentID, req)
}

// The dunning email's outcomes beside "sent", "failed" and dunningSkippedRetry (metrics.BillingDunningEmails).
const (
	// dunningSkippedNoOwner: the team has no owner, or no longer exists, so the email has nobody to go to.
	dunningSkippedNoOwner = "skipped_no_owner"
	// dunningSkippedRecipientUnknown: Iris holds no address for the owner (relay.ErrRecipientUnknown), a state, not a
	// failed delivery.
	dunningSkippedRecipientUnknown = "skipped_recipient_unknown"
	// dunningSkippedSuppressed: Iris withheld the email (relay.ErrSuppressed). The template is transactional and Iris
	// never suppresses it; counted apart if it ever did, as neither sent nor failed.
	dunningSkippedSuppressed = "skipped_suppressed"
)

// sendDunningEmail sends the dunning email to the team's owner, by user id, and counts the outcome.
//
// 🔴 THE TEAM'S OWNER AND NOBODY ELSE (ruling R141, 07-12-2026), read when the email goes out. Iris resolves the
// address from the user id: Pulse holds none. Until then it went to the billing email the team typed at checkout, a
// stored address the ruling removes (R138); there is no fallback to it, or to any address. A team with no owner sends
// nothing and is counted (dunningSkippedNoOwner).
//
// The Letterhead change (02-09-2026): the dunning email is Iris's
// pulse_payment_failed template — subject, layout and legal footer live there,
// in the one shell every estate email shares. The raw HTML this replaced
// (billing.RenderPaymentFailedEmail) predated Facet and built its logo from
// FrontendURL, which 404s in production. The matching billing_payment_failed
// EVENT stays in-app-only on the iris side (migration 023 dedicated_email), so
// this send is THE email.
//
// F-A31 ride-along: the failure branch used to be one slog line and nothing
// else. There is still NO retry here — Mollie was already acked, so a failed
// dunning email is a LOST dunning email; the counter (and the
// PulseBillingDunningEmailFailed rule reading it) is what makes that loss
// visible instead of silent. A failed read of the owner is counted the same way.
//
// The next try (ruling R237): the email names it ("We'll try the charge again on 10 December.") only when one is
// scheduled when the email goes out, read from the team's billing row then (dunningNextTry), whichever path sends it:
// the payment webhook at once, or Dittofeed's journey later. Without one, the email asks to pay now.
func sendDunningEmail(ctx context.Context, store dunningEmailStore, rc *relay.Client, amountCents int64, frontendURL, orgID, kind string) {
	ownerID, err := database.BillingRecipient(ctx, store, orgID)
	if err != nil {
		slog.Error("payment failed: read the team's owner for the dunning email failed", "error", err, "orgID", orgID)
		metrics.BillingDunningEmails.WithLabelValues("failed").Inc()
		return
	}
	if ownerID == "" {
		slog.Error("payment failed: the team has no owner, so the dunning email is not sent", "orgID", orgID)
		metrics.BillingDunningEmails.WithLabelValues(dunningSkippedNoOwner).Inc()
		return
	}
	amount := fmt.Sprintf("€%.2f", float64(amountCents)/100)
	data := map[string]interface{}{
		"amount":     amount,
		"update_url": frontendURL + "/settings/organization/billing",
	}
	if nextTry, ok := dunningNextTry(ctx, store, orgID, kind, time.Now()); ok {
		data["next_try"] = nextTry
	}
	// An upgrade's failed charge (ruling R243): Iris keeps the email's button "Update payment method" and its footer for
	// it, because Billing offers Pay now to past-due teams only and an upgrade's failure leaves the team active. Only
	// the kind decides it: a message routed before the kind was carried reads as a renewal, as before.
	if kind == dunningKindUpgrade {
		data["upgrade"] = true
	}
	err = rc.Notify(ctx, ownerID, relay.TemplatePaymentFailed, data)
	switch {
	case errors.Is(err, relay.ErrRecipientUnknown):
		slog.Warn("payment failed: Iris holds no address for the team's owner; the dunning email is not sent", "orgID", orgID)
		metrics.BillingDunningEmails.WithLabelValues(dunningSkippedRecipientUnknown).Inc()
	case errors.Is(err, relay.ErrSuppressed):
		slog.Warn("payment failed: Iris withheld the dunning email", "orgID", orgID)
		metrics.BillingDunningEmails.WithLabelValues(dunningSkippedSuppressed).Inc()
	case err != nil:
		slog.Error("payment failed: send dunning email failed", "error", err, "orgID", orgID)
		metrics.BillingDunningEmails.WithLabelValues("failed").Inc()
	default:
		metrics.BillingDunningEmails.WithLabelValues("sent").Inc()
	}
}

// dunningNextTry is the next try the dunning email names (ruling R237), read from the team's billing row when the email
// goes out and worded as a day (emailDay: "10 December"); ok only while one is scheduled:
//   - a renewal's: Pulse's next try of the failed renewal (billing.NextRenewalTry). None for a team whose subscription
//     Mollie still charges (Mollie retries it on days Pulse does not know), one recorded with no try (its fixed mandate
//     gone: renewal_retries at the limit, nothing due), one whose tries are used, over or in flight, or one no longer
//     past due;
//   - an upgrade charge's: the charge's next retry (billing.NextUpgradeRetry);
//   - a message routed before the kind was carried: whichever the row holds (a past-due team's renewal tries, an active
//     team's upgrade retry; never both).
//
// A due time already past is named as today: the billing pass makes a due try within the hour. A row that cannot be read
// names none, and the email asks to pay now, which is true either way.
func dunningNextTry(ctx context.Context, store dunningEmailStore, orgID, kind string, now time.Time) (string, bool) {
	ob, err := store.GetOrganizationBilling(ctx, orgID)
	if err != nil {
		slog.Warn("payment failed: the billing row could not be read for the dunning email's next try; the email names none",
			"error", err, "orgID", orgID)
		return "", false
	}
	var at time.Time
	var ok bool
	switch kind {
	case dunningKindRenewal:
		at, ok = billing.NextRenewalTry(ob)
	case dunningKindUpgrade:
		at, ok = billing.NextUpgradeRetry(ob)
	default:
		if at, ok = billing.NextRenewalTry(ob); !ok {
			at, ok = billing.NextUpgradeRetry(ob)
		}
	}
	if !ok {
		return "", false
	}
	if at.Before(now) {
		at = now
	}
	return emailDay(at, now), true
}

// emailDay words a day as Pulse's emails do: "10 December", with the year when it is not now's ("2 January 2027"). Days
// are UTC days, as the Billing page shows them.
func emailDay(t, now time.Time) string {
	t = t.UTC()
	if t.Year() != now.UTC().Year() {
		return t.Format("2 January 2006")
	}
	return t.Format("2 January")
}

// replaceEndedSubscription starts a new subscription for a past-due team whose open amount was just paid after Mollie
// had ended its subscription: the amount the ended one charged (what the missed renewal tried to take, and what this
// payment paid: dunningOpenAmount), the plan's interval, first charged one interval after anchor (the failed renewal's
// day, so the billing day stays (ruling R240); the day of this payment when that day is not known),
// on mandateID (openAmountMandateFor: the mandate this payment was made on, or a newer one the team set while a try of
// Pulse's was at Mollie). It is recorded under eventType before anything else, so a redelivery cancels it instead of
// starting a second one (F-A8), then pinned to that mandate, so it never charges the method that failed. An error after
// the start returns the started schedule with it, so the claim names the subscription.
func (d webhookDeps) replaceEndedSubscription(ctx context.Context, payment *billing.MolliePaymentAccessor, ob *database.OrganizationBilling,
	ended billing.MollieSchedule, planID, interval string, anchor billing.ChargeDate, eventType, mandateID string) (billing.MollieSchedule, error) {
	if ended.AmountCents <= 0 || ended.Currency != "EUR" {
		return billing.MollieSchedule{}, fmt.Errorf("ended subscription %s states no EUR amount (%d %q)", ended.SubscriptionID, ended.AmountCents, ended.Currency)
	}
	if mandateID == "" {
		return billing.MollieSchedule{}, fmt.Errorf("open amount paid without a mandate: no payment method to start a subscription on")
	}
	client := billing.GlobalMollieClient()
	start := billing.AddIntervalDate(anchor, interval)
	next, err := client.CreateSubscriptionWithStartDate(ctx, ob.BillingCustomerID, ended.AmountCents, mollieIntervalFor(interval),
		fmt.Sprintf("Pulse Analytics %s %s", planID, interval), d.cfg.MollieWebhookURL(), start)
	if err != nil {
		return billing.MollieSchedule{}, fmt.Errorf("start the replacement subscription: %w", err)
	}
	if err := d.db.RecordWebhookCreatedSubscription(ctx, payment.ID, eventType, next.SubscriptionID); err != nil {
		return next, fmt.Errorf("record the replacement subscription: %w", err)
	}
	if err := client.SetSubscriptionMandate(ctx, ob.BillingCustomerID, next.SubscriptionID, mandateID); err != nil {
		return next, fmt.Errorf("pin the replacement subscription to the new mandate: %w", err)
	}
	return next, nil
}

// RoutedDunningEmailSender is the routed sender for the dunning email,
// registered at boot: the email a failed payment asked for, sent when Dittofeed
// (or the safety net) hands it back, to the team's owner as it is then, naming
// the next try the team's billing row holds then (dunningNextTry). No
// retry, as before it moved: every outcome (sent, failed, no owner) is counted by
// sendDunningEmail.
func RoutedDunningEmailSender(store dunningEmailStore, rc *relay.Client, frontendURL string) database.RoutedSender {
	return func(ctx context.Context, m *database.DittofeedMessage) error {
		var req dunningEmail
		if err := json.Unmarshal(m.Request, &req); err != nil {
			return fmt.Errorf("routed dunning email %s: decode request: %w", m.MessageID, err)
		}
		if rc == nil {
			return fmt.Errorf("routed dunning email %s: no relay to send with", m.MessageID)
		}
		sendDunningEmail(ctx, store, rc, req.AmountCents, frontendURL, m.OrgID, req.Kind)
		return nil
	}
}

// ---------- Chargeback / refund-in (§3.9) ----------

func (d webhookDeps) handleChargeback(ctx context.Context, payment *billing.MolliePaymentAccessor, orgID string, chargedBackCents int64) int {
	claimed, err := d.claimWebhookEvent(ctx, payment.ID, billingstate.EventChargeback, orgID)
	if err != nil {
		slog.Error("chargeback: claim failed", "error", err, "orgID", orgID)
		return http.StatusInternalServerError
	}
	if !claimed {
		return http.StatusOK
	}

	orgBilling, err := d.db.GetOrganizationBilling(ctx, orgID)
	if err != nil {
		d.failClaim(ctx, payment.ID, billingstate.EventChargeback, orgID, fmt.Errorf("get billing: %w", err))
		return http.StatusInternalServerError
	}

	// Cancel the Mollie subscription (tolerate already-gone) — a customer who
	// charged back should not keep being billed.
	if orgBilling != nil && orgBilling.BillingCustomerID != "" && orgBilling.BillingSubscriptionID != "" {
		if cerr := billing.GlobalMollieClient().CancelSubscription(ctx,
			orgBilling.BillingCustomerID, orgBilling.BillingSubscriptionID); cerr != nil && !isMollieAlreadyCanceled(cerr) {
			slog.Error("chargeback: cancel subscription failed (continuing to downgrade)", "error", cerr, "orgID", orgID)
		}
	}

	if err := d.db.ApplyChargeback(ctx, database.ChargebackInput{
		OrgID:                orgID,
		Free:                 database.FreeEntitlements{PlanID: freePlanID, PageviewLimit: billing.FreeEventLimit},
		ChargedBackPaymentID: payment.ID,
		WebhookPaymentID:     payment.ID,
		WebhookEventType:     billingstate.EventChargeback,
	}); err != nil {
		d.failClaim(ctx, payment.ID, billingstate.EventChargeback, orgID, fmt.Errorf("apply chargeback: %w", err))
		return http.StatusInternalServerError
	}
	// The composite tx committed (claim marked done inside it): chargeback event
	// processed, one chargeback recorded.
	recordWebhookCompleted(billingstate.EventChargeback)
	metrics.BillingChargebacks.Inc()

	if d.alerter != nil {
		d.alerter.FireAsync(alerts.Alert{
			Type:     alerts.Chargeback,
			Severity: alerts.Critical,
			Title:    "Chargeback received",
			Details:  fmt.Sprintf("Organization: %s\nPayment: %s\nAmount: €%.2f\nSubscription canceled, entitlements dropped to free.", orgID, payment.ID, float64(chargedBackCents)/100),
		})
	}
	slog.Warn("mollie webhook: chargeback processed", "orgID", orgID, "paymentID", payment.ID, "amount", chargedBackCents)
	return http.StatusOK
}

// maybeHandleRefundIn mirrors a Mollie refund that has no matching local credit
// note (e.g. a manual dashboard refund) and alerts ops. Returns handled=false when
// the refund is one we already booked (a downgrade credit note exists), so the
// caller falls through to normal paid-payment handling.
func (d webhookDeps) maybeHandleRefundIn(ctx context.Context, payment *billing.MolliePaymentAccessor, orgID string, refundedCents int64) (bool, int) {
	// 🔴 EVERY KEY HERE IS A REFUND ID, NEVER THE PAYMENT ID, AND THAT IS THE
	// WHOLE FIX.
	//
	// This used to key on `refund_in_<paymentID>`. A payment can be refunded many
	// times, so the second partial refund matched the first one's row and was
	// dropped — silently: no row, no metric, no alert, HTTP 200 back to Mollie.
	// Three payment-scoped guards each stopped it independently, and because
	// `payment.amountRefunded` is CUMULATIVE the one credit note that did get
	// written recorded the first refund's total forever while Mollie's kept
	// growing.
	//
	// Worse, the old prefix check also matched a downgrade's own
	// `refund_<pid>_<ts>` key, so after any proration refund the FIRST manual
	// refund on that payment was dropped too.
	//
	// Mollie's refund id is the only per-refund identity that exists, so it is
	// what everything below keys on: the mirror row, the claim ledger, and Odoo.
	refunds, lerr := billing.GlobalMollieClient().ListPaymentRefunds(ctx, payment.ID)
	if lerr != nil {
		// Fail CLOSED with a 500 so Mollie redelivers. Falling through to the
		// paid-payment path would ack a refund we have not booked, and the old
		// behaviour proves nothing else would ever notice.
		slog.Error("refund-in: could not list refunds", "error", lerr, "orgID", orgID, "paymentID", payment.ID)
		return true, http.StatusInternalServerError
	}

	unmirrored := make([]billing.MollieRefund, 0, len(refunds))
	for _, r := range refunds {
		// A failed refund moved no money and must not become a credit note.
		if r.Status == "failed" {
			// 🔴 IT MUST ALSO STOP BEING SUBTRACTED. An intent left in flight
			// forever would make the payment permanently un-refundable — the
			// mirror image of the defect refund_intents exists to fix. Best
			// effort: a failure here is a stuck row to clean up, never a reason
			// to refuse Mollie's webhook.
			if ferr := d.db.FailRefundIntent(ctx, r.ID); ferr != nil {
				slog.Error("refund-in: could not release the intent for a failed refund",
					"error", ferr, "orgID", orgID, "refundID", r.ID)
			}
			continue
		}
		mirrored, merr := d.db.HasCreditNoteForRefund(ctx, r.ID)
		if merr != nil {
			slog.Error("refund-in: lookup existing credit note failed", "error", merr, "orgID", orgID, "refundID", r.ID)
			return true, http.StatusInternalServerError
		}
		if !mirrored {
			unmirrored = append(unmirrored, r)
		}
	}
	if len(unmirrored) == 0 {
		// Everything Mollie holds is already booked — including our own downgrade
		// refunds, which now carry their refund id too. Fall through to ordinary
		// paid handling, as before.
		return false, http.StatusOK
	}

	// One webhook can reveal several unbooked refunds (a redelivery after an
	// outage, or a payment refunded twice before we were called). Each is booked
	// on its own key, so a failure part-way leaves the earlier ones recorded and
	// the rest re-driven by the next delivery.
	status := http.StatusOK
	for _, r := range unmirrored {
		if code := d.mirrorOneRefund(ctx, payment, orgID, r); code != http.StatusOK {
			status = code
		}
	}
	return true, status
}

// mirrorOneRefund books exactly one Mollie refund as a credit note.
//
// Split out from maybeHandleRefundIn because the loop above needs each refund to
// succeed or fail on its own: a shared claim would make one bad refund block
// every other refund on the same payment, for all time, which is the failure mode
// this whole change exists to remove.
func (d webhookDeps) mirrorOneRefund(
	ctx context.Context,
	payment *billing.MolliePaymentAccessor,
	orgID string,
	refund billing.MollieRefund,
) int {
	refundRef := refundMirrorKey(refund.ID)

	// The claim is keyed on the REFUND id, so "refund_in" can be claimed once per
	// refund rather than once per payment.
	claimed, err := d.claimWebhookEvent(ctx, refund.ID, billingstate.EventRefundIn, orgID)
	if err != nil {
		slog.Error("refund-in: claim failed", "error", err, "orgID", orgID, "refundID", refund.ID)
		return http.StatusInternalServerError
	}
	if !claimed {
		return http.StatusOK
	}

	orgBilling, err := d.db.GetOrganizationBilling(ctx, orgID)
	if err != nil {
		d.failClaim(ctx, refund.ID, billingstate.EventRefundIn, orgID, fmt.Errorf("get billing: %w", err))
		return http.StatusInternalServerError
	}

	// 🔑 THIS refund's amount, not the payment's cumulative total. Booking the
	// cumulative figure per refund would over-credit by the sum of the earlier
	// ones.
	refundedCents := refund.AmountCents
	if refundedCents <= 0 {
		// Mollie stated an amount that would not parse, or zero. Refuse rather
		// than book a zero credit note that would look like a settled refund.
		d.failClaim(ctx, refund.ID, billingstate.EventRefundIn, orgID,
			fmt.Errorf("refund %s carries no usable amount", refund.ID))
		return http.StatusInternalServerError
	}

	// Pin the credit note's VAT scenario + billing country to the ORIGINAL invoice
	// this refund reverses (§5): a credit note must reduce the same VAT grid the
	// original invoice booked, even if the org's country/VAT-validity has since
	// changed. The original invoice mirror is keyed on the refunded charge's
	// payment id. We deliberately do NOT re-validate VAT against VIES on the refund
	// path — a refund must never block or shift on current VIES state.
	scenario, country := d.pinnedRefundScenario(ctx, payment.ID, orgBilling)
	baseCents, vatCents := billing.SplitGrossVAT(refundedCents, scenario, country, d.cfg.VATOSSDestinationRates)

	// Mirror the refund as a credit note (negative amounts), pending Odoo sync,
	// and mark the claim done in the SAME tx (F-A16). Refunds carry no service
	// period, so period columns stay NULL.
	if err := d.db.ApplyRefundInMirror(ctx, orgID, database.InvoiceMirrorInput{
		ProviderPaymentID: refundRef,
		AmountCents:       int(-baseCents),
		VATCents:          int(-vatCents),
		TotalCents:        int(-refundedCents),
		Currency:          mollieCurrency(payment),
		Status:            "refunded",
		DocumentType:      "credit_note",
		BillingCountry:    country,
		VATScenario:       billing.VATScenarioString(scenario),
		OdooSyncStatus:    billingstate.OdooPending,
		// The payment this credit note reverses, as a column rather than as a
		// substring of the key. It is what makes "how much has been credited back
		// against this payment" a plain sum the reconciler can compare to
		// Mollie's cumulative amountRefunded.
		SourcePaymentID: payment.ID,
	}, refund.ID, billingstate.EventRefundIn); err != nil {
		d.failClaim(ctx, refund.ID, billingstate.EventRefundIn, orgID, fmt.Errorf("mirror credit note: %w", err))
		return http.StatusInternalServerError
	}
	// The credit note now exists, so the in-flight record has done its job and
	// must stop being subtracted — otherwise the payment would be reduced twice,
	// once by the intent and once by the credit note, and look un-refundable.
	//
	// ⚠️ Not an error when it matches nothing: a refund made in the MOLLIE
	// DASHBOARD has no intent row here, and its credit note must still be booked.
	// "No intent" means "pulse did not issue this", not "failure".
	//
	// 🔑 Whether it MATCHED is also the origin of this refund. An intent row
	// exists only for a refund pulse issued itself, so a match means "ours" and
	// a miss means somebody refunded in the Mollie dashboard — which is the case
	// PulseBillingRefundUnreconciled was actually built for. Before migration
	// 173 the two were indistinguishable, so an operator's own deliberate refund
	// was announced as an anomaly.
	wasOurs, serr := d.db.SettleRefundIntent(ctx, refund.ID)
	if serr != nil {
		slog.Error("refund-in: credit note booked but the intent was not settled",
			"error", serr, "orgID", orgID, "refundID", refund.ID)
	}
	origin := "dashboard"
	if wasOurs {
		origin = "pulse"
	}

	// Credit note mirrored + claim marked done: refund-in event processed, one
	// refund of kind refund_in recorded.
	recordWebhookCompleted(billingstate.EventRefundIn)
	metrics.BillingRefunds.WithLabelValues("refund_in", origin).Inc()

	if orgBilling != nil {
		d.odoo.Kick(odoosync.Job{
			OrgID:             orgID,
			ProviderPaymentID: refundRef,
			Invoice:           invoiceDataFromBilling(orgBilling, refundRef, baseCents, vatCents, refundedCents, "Refund", scenario, time.Now(), nil, nil),
			IsCreditNote:      true,
			AmountCents:       refundedCents,
			Description:       "Refund",
		})
	}

	// The "Refund recorded from Mollie" email was removed 04-08-2026 and replaced by
	// PulseBillingRefundUnreconciled, on pulse_billing_refunds_total{kind="refund_in"}
	// which is incremented above. The org and payment IDs the email carried are NOT in
	// that metric — its only label is `kind` — so the rule's description carries the SQL
	// to recover them, and this log line keeps them in Loki. Acceptable only because an
	// unreconciled refund is a same-week bookkeeping task, not a page.
	slog.Info("mollie webhook: refund-in mirrored",
		"orgID", orgID, "paymentID", payment.ID, "refundID", refund.ID,
		"amount", refundedCents, "origin", origin)
	return http.StatusOK
}

// refundMirrorKey is the ONE place a refund's mirror key is constructed.
//
// 🔴 It is a function rather than an inline concatenation because the old defect
// was two different keying conventions for the same economic object — the
// webhook wrote `refund_in_<paymentID>` while a downgrade wrote
// `refund_<paymentID>_<unixTimestamp>` — linked only by a `LIKE` prefix match
// that also happened to be mis-built (`_` is an unescaped LIKE wildcard).
//
// Both paths now call this, so there is exactly one convention and nothing has
// to pattern-match across it.
func refundMirrorKey(refundID string) string { return "refund_in_" + refundID }

// ---------- Mandate update ----------

func (d webhookDeps) handleMandateUpdate(ctx context.Context, payment *billing.MolliePaymentAccessor, orgID string) int {
	// Claimed like every other event (F-A1). This was the one handler whose 200
	// never touched the ledger, so EVERY routine payment-method update landed in
	// the ack contract's `unattributed` door — firing the CRITICAL built for the
	// 15-08 incident class on the first customer who changed a card, and
	// training the one detector for that class into noise.
	claimed, err := d.claimWebhookEvent(ctx, payment.ID, billingstate.EventMandateUpdate, orgID)
	if err != nil {
		slog.Error("mandate update: claim failed", "error", err, "orgID", orgID)
		return http.StatusInternalServerError
	}
	if !claimed {
		return http.StatusOK
	}
	// The billing row, read once before anything is written: the subscription to move, and the payment method this
	// replaces.
	ob, err := d.db.GetOrganizationBilling(ctx, orgID)
	if err != nil {
		d.failClaim(ctx, payment.ID, billingstate.EventMandateUpdate, orgID, fmt.Errorf("load billing: %w", err))
		return http.StatusInternalServerError
	}
	// * The subscription must charge the NEW card. Pointed BEFORE the mandate is stored: a failure fails the claim
	// * and Mollie's redelivery retries both, and pointing a subscription at the mandate it already has is a no-op.
	if err := d.pointSubscriptionAtMandate(ctx, ob, orgID, payment.MandateID); err != nil {
		d.failClaim(ctx, payment.ID, billingstate.EventMandateUpdate, orgID, fmt.Errorf("point subscription at the new mandate: %w", err))
		return http.StatusInternalServerError
	}
	if err := d.db.ApplyMandateUpdate(ctx, orgID, payment.MandateID, payment.ID, billingstate.EventMandateUpdate); err != nil {
		d.failClaim(ctx, payment.ID, billingstate.EventMandateUpdate, orgID, fmt.Errorf("persist mandate: %w", err))
		return http.StatusInternalServerError
	}
	recordWebhookCompleted(billingstate.EventMandateUpdate)
	slog.Info("mollie webhook: mandate updated", "orgID", orgID, "mandateID", payment.MandateID)
	// The team is told only of a change: the apply stores an empty mandate id as it stores any other, and the same
	// card set up again is the method it had. No billing row means nothing was stored.
	if ob != nil && paymentMethodChanged(ob.BillingMandateID, payment.MandateID) {
		announcePaymentMethodUpdated(ctx, d.db, orgID, payment.ID, paymentPaidAt(payment))
	}
	return http.StatusOK
}

// pointSubscriptionAtMandate moves the organisation's Mollie subscription to the mandate a card change just created.
// Without it the next renewal charges whichever of the customer's valid mandates Mollie picks (Mollie's
// create-subscription reference), which can be the old card: "Update payment method" stored the new mandate and told
// Mollie nothing until 05-11-2026. Nothing to do without a mandate, a customer, a subscription, or with a canceled one
// (Mollie refuses to update a canceled subscription). A structured refusal is logged and not retried: the card is still
// stored, and failing the claim would only replay the same refusal. Anything else (a network error, a 5xx, a 429) is
// returned, so the claim fails and Mollie's redelivery retries. ob is the organisation's billing row as the caller
// read it, nil when it has none.
func (d webhookDeps) pointSubscriptionAtMandate(ctx context.Context, ob *database.OrganizationBilling, orgID, mandateID string) error {
	if mandateID == "" {
		slog.Warn("mandate update: paid without a mandate id, subscription left as is", "orgID", orgID)
		return nil
	}
	if ob == nil || ob.BillingCustomerID == "" || ob.BillingSubscriptionID == "" || ob.SubscriptionStatus == billingstate.StatusCanceled {
		return nil
	}
	err := billing.GlobalMollieClient().SetSubscriptionMandate(ctx, ob.BillingCustomerID, ob.BillingSubscriptionID, mandateID)
	if err != nil && billing.IsMollieRefusal(err) {
		slog.Warn("mandate update: Mollie refused to move the subscription to the new mandate", "orgID", orgID, "mandateID", mandateID, "error", err)
		return nil
	}
	if err == nil {
		slog.Info("mollie webhook: subscription moved to the new mandate", "orgID", orgID, "mandateID", mandateID)
	}
	return err
}

// ---------- Dunning cure: the open amount paid at a card change ----------

// handleDunningCure books a past-due workspace's open amount, paid in the card-change checkout
// (UpdatePaymentMethodHandler asks for it while the workspace is past_due). It is the renewal that failed, paid late,
// with a new payment method: the subscription is pointed at that method (as a card change does), then
// ApplyDunningCure returns the workspace to active and books the renewal, in one transaction with the claim. A cure
// that arrives after the dunning expiry, for a workspace that is no longer past due, or for one that chose to cancel at
// the period's end, revives nothing and starts no subscription: the money is booked and ops is alerted to refund it (or
// reinstate the plan by hand).
func (d webhookDeps) handleDunningCure(ctx context.Context, payment *billing.MolliePaymentAccessor, orgID string) int {
	claimed, err := d.claimWebhookEvent(ctx, payment.ID, billingstate.EventDunningCure, orgID)
	if err != nil {
		slog.Error("dunning cure: claim failed", "error", err, "orgID", orgID)
		return http.StatusInternalServerError
	}
	if !claimed {
		return http.StatusOK
	}
	return d.settleOpenAmount(ctx, payment, orgID, openAmountSettlement{
		eventType:      billingstate.EventDunningCure,
		paymentKind:    "cure",
		announceMethod: true,
		paidKind:       "Open amount",
		unpaidWhat:     "The customer paid the open amount in the card-change checkout",
	})
}

// ---------- Renewal retries: Pulse's own tries of a failed renewal (migration 308) ----------

// paymentKindRenewalRetry is pulse_billing_payments_total's kind for Pulse's tries of a failed renewal.
const paymentKindRenewalRetry = "renewal_retry"

// handleRenewalRetryPaid books one of Pulse's tries of a past-due team's failed renewal, paid (ruling R163): the open
// amount, paid on the mandate the renewal was declined on (ruling R171). It restores the plan as the dunning cure does
// (settleOpenAmount): active again, the failure cleared with its tries, the missed renewal booked, and when Mollie had
// ended the subscription (the reason the tries exist) a new one at the same amount and interval, first charged one
// interval after the failed renewal's day so the team keeps its billing day, pinned to the mandate the try was paid
// with, or to a newer one the team set while the try was at Mollie (openAmountMandateFor: a paid try never takes back a
// card changed during it). A try paid after the team stopped being past due, or once it chose to cancel at the period's
// end, revives nothing and starts no subscription: the money is booked and ops is alerted, as for the cure.
func (d webhookDeps) handleRenewalRetryPaid(ctx context.Context, payment *billing.MolliePaymentAccessor, metadata map[string]string, orgID string) int {
	claimed, err := d.claimWebhookEvent(ctx, payment.ID, billingstate.EventRenewalRetry, orgID)
	if err != nil {
		slog.Error("renewal retry: claim failed", "error", err, "orgID", orgID)
		return http.StatusInternalServerError
	}
	if !claimed {
		return http.StatusOK
	}
	dueOn, ok := billing.RenewalRetryDueOn(metadata)
	if !ok {
		// Every try names it (billing.RenewalRetryMetadata). Without it the day is found at Mollie, as the cure's is
		// (settleOpenAmount), and only failing that is the new subscription dated from this payment.
		slog.Warn("renewal retry: the paid try names no renewal day; it is looked for among the customer's payments",
			"orgID", orgID, "paymentID", payment.ID)
	}
	how := openAmountSettlement{
		eventType:    billingstate.EventRenewalRetry,
		paymentKind:  paymentKindRenewalRetry,
		renewalDueOn: dueOn,
		renewalRetry: true,
		paidKind:     "Renewal try",
		unpaidWhat:   "One of Pulse's tries of a failed renewal was paid",
	}
	if mandateAtClaim, named := billing.RenewalRetryTeamMandate(metadata); named {
		how.teamMandateAtClaim = &mandateAtClaim
	} else {
		// Every try names it (billing.RenewalRetryMetadata). Without it a stored mandate other than the try's own is kept:
		// nothing tells whether it is newer.
		slog.Warn("renewal retry: the paid try names no payment method the team had when it was claimed",
			"orgID", orgID, "paymentID", payment.ID)
	}
	return d.settleOpenAmount(ctx, payment, orgID, how)
}

// handleRenewalRetryFailure settles one of Pulse's tries that did not go through (failed, expired, or canceled at
// Mollie), its claim not yet held (billing.NextRenewalRetryFailureStep):
//   - tries left: the next is due a day after the failure, charged by the billing pass;
//   - the last try failed: nothing more is charged (the tries end, given up), and the team stays past due: the day-7
//     reminder and the day-14 move to the free plan run as before;
//   - not the try the team waits on (no longer past due, another try, none at all): nothing changes.
//
// 🔴 None of them tells the team anything: the payment-failed email went at the renewal's first failure, and a try's
// failure is the same failure. Every path completes the claim in the transaction that writes its outcome, or fails it.
func (d webhookDeps) handleRenewalRetryFailure(ctx context.Context, payment *billing.MolliePaymentAccessor, metadata map[string]string, orgID string) int {
	claimed, err := d.claimWebhookEvent(ctx, payment.ID, billingstate.EventFailure, orgID)
	if err != nil {
		slog.Error("renewal retry failure: claim failed", "error", err, "orgID", orgID)
		return http.StatusInternalServerError
	}
	if !claimed {
		return http.StatusOK
	}
	ob, err := d.db.GetOrganizationBilling(ctx, orgID)
	if err != nil {
		d.failClaim(ctx, payment.ID, billingstate.EventFailure, orgID, fmt.Errorf("read billing before settling a failed renewal try: %w", err))
		return http.StatusInternalServerError
	}
	step := billing.NextRenewalRetryFailureStep(ob, payment.ID, metadata, paymentFailedAt(payment))
	switch step.Action {
	case billing.RenewalRetryFailureNext:
		scheduled, err := d.db.ScheduleNextRenewalRetry(ctx, database.RenewalRetryNext{
			OrgID:          orgID,
			Retries:        step.Retries,
			PaymentID:      payment.ID,
			DueAt:          step.NextAt,
			ClaimPaymentID: payment.ID,
			ClaimEventType: billingstate.EventFailure,
		})
		if err != nil {
			d.failClaim(ctx, payment.ID, billingstate.EventFailure, orgID, fmt.Errorf("schedule the next renewal try: %w", err))
			return http.StatusInternalServerError
		}
		d.recordRenewalRetryFailed()
		if !scheduled {
			// The row moved between the read and the write, which the billing lock should make impossible.
			metrics.BillingRenewalRetries.WithLabelValues(metrics.RenewalRetryError).Inc()
			slog.Error("mollie webhook: a renewal try failed and the next could not be scheduled; the billing row changed under the lock",
				"orgID", orgID, "paymentID", payment.ID, "triesUsed", step.Retries)
			return http.StatusOK
		}
		metrics.BillingRenewalRetries.WithLabelValues(metrics.RenewalRetryScheduled).Inc()
		slog.Info("mollie webhook: a renewal try failed; the next is scheduled, nobody told",
			"orgID", orgID, "paymentID", payment.ID, "triesUsed", step.Retries, "nextAt", step.NextAt)
		return http.StatusOK
	case billing.RenewalRetryFailureGiveUp:
		ended, err := d.db.EndRenewalRetries(ctx, database.RenewalRetryEnd{
			OrgID:          orgID,
			Retries:        step.Retries,
			PaymentID:      payment.ID,
			MaxRetries:     billing.RenewalRetryLimit,
			ClaimPaymentID: payment.ID,
			ClaimEventType: billingstate.EventFailure,
			// The tries are over: the billing pass tells the team's owner (the retries-ended email), once.
			Notify: true,
		})
		if err != nil {
			d.failClaim(ctx, payment.ID, billingstate.EventFailure, orgID, fmt.Errorf("end the renewal tries: %w", err))
			return http.StatusInternalServerError
		}
		d.recordRenewalRetryFailed()
		if ended {
			metrics.BillingRenewalRetries.WithLabelValues(metrics.RenewalRetryGivenUp).Inc()
		}
		slog.Warn("mollie webhook: the last renewal try failed; nothing more is charged, the team stays past due, its owner is told by the billing pass",
			"orgID", orgID, "paymentID", payment.ID, "triesUsed", step.Retries)
		return http.StatusOK
	default:
		if err := d.db.CompleteWebhookEvent(ctx, payment.ID, billingstate.EventFailure); err != nil {
			d.failClaim(ctx, payment.ID, billingstate.EventFailure, orgID, fmt.Errorf("complete a renewal try failure that changes nothing: %w", err))
			return http.StatusInternalServerError
		}
		d.recordRenewalRetryFailed()
		slog.Info("mollie webhook: a failed renewal try the team does not wait on; nothing changed",
			"orgID", orgID, "paymentID", payment.ID, "reason", step.Reason)
		return http.StatusOK
	}
}

// recordRenewalRetryFailed counts a failed try, its claim completed: the event, the payment, and the dunning email it
// does not send (a try's failure is the renewal's failure, which the team heard about once).
func (d webhookDeps) recordRenewalRetryFailed() {
	recordWebhookCompleted(billingstate.EventFailure)
	metrics.BillingPayments.WithLabelValues(paymentKindRenewalRetry, "failed").Inc()
	metrics.BillingDunningEmails.WithLabelValues(dunningSkippedRetry).Inc()
}

// ---------- The open amount paid: the cure and the renewal tries ----------

// openAmountSettlement is how a past-due team's open amount came to be paid, and what that changes in settleOpenAmount:
// in the card-change checkout (the dunning cure), or by one of Pulse's tries of the failed renewal.
type openAmountSettlement struct {
	// eventType is the claim ledger's event, under which a replacement subscription is recorded too.
	eventType string
	// paymentKind is pulse_billing_payments_total's kind.
	paymentKind string
	// renewalDueOn is the day the failed renewal was due, as a try names it. The paid period starts on it and a
	// replacement subscription is first charged one interval after it, so the team keeps its billing day. Zero for the
	// cure (and a try that names none): settleOpenAmount finds the day in the customer's payments at Mollie
	// (failedRenewalDay), and only when Mollie lists no failed renewal is the period dated from the payment.
	renewalDueOn billing.ChargeDate
	// announceMethod: the team changed its payment method in the checkout, and hears of it (the cure). A try only
	// charges a mandate the team already had, and sends nothing.
	announceMethod bool
	// renewalRetry: a paid try, counted on pulse_billing_renewal_retries_total.
	renewalRetry bool
	// teamMandateAtClaim is the payment method the team had stored when the try was claimed, as the try's metadata names
	// it ("" for none); nil for the cure, or a try that names none. openAmountMandateFor compares it with the row's.
	teamMandateAtClaim *string
	// paidKind ("Open amount", "Renewal try") and unpaidWhat word the alert when the money arrives with nothing to
	// restore: nothing past due any more, or a team cancelling at the period's end.
	paidKind, unpaidWhat string
}

// openAmountMandateFor is the payment method a team's next renewals charge once its open amount is paid, and the one the
// apply stores: the mandate the payment was made on (paidOn), the card the checkout set up for the cure, the declined
// renewal's own for one of Pulse's tries. 🔴 A paid try never takes back a newer one: when the team's stored mandate is
// no longer the one it had when the try was claimed (a card changed in the checkout while the try was at Mollie, which a
// direct debit is for days), the stored one stays, and the replacement subscription is pinned to it. A try whose
// metadata names no mandate of the team keeps a stored one other than its own too: nothing tells a newer one from an
// older one, and the stored one is what the team last chose. ob is the team's billing row, read under its billing lock.
func openAmountMandateFor(ob *database.OrganizationBilling, how openAmountSettlement, paidOn string) string {
	if !how.renewalRetry || ob == nil || ob.BillingMandateID == "" || ob.BillingMandateID == paidOn {
		return paidOn
	}
	if how.teamMandateAtClaim != nil && *how.teamMandateAtClaim == ob.BillingMandateID {
		// Unchanged since the try was claimed: the next renewals charge the mandate that just paid.
		return paidOn
	}
	return ob.BillingMandateID
}

// settleOpenAmount books a past-due team's open amount, paid, its claim held: the renewal that failed, paid late. The
// next renewals must charge the method this was paid with (or, for a try, a newer one the team set while it was at
// Mollie: openAmountMandateFor): a subscription Mollie still charges is pointed at it, one Mollie has ended is replaced
// (replaceEndedSubscription); then ApplyDunningCure returns the team to active and books the renewal, in one
// transaction with the claim. A payment for a team that is no longer past due revives nothing: the
// money is booked and ops is alerted to refund it or reinstate the plan by hand. A team cancelling at the period's end
// gets no subscription started, replaced or moved, and nothing restored: the money is booked and ops is alerted to
// refund it.
func (d webhookDeps) settleOpenAmount(ctx context.Context, payment *billing.MolliePaymentAccessor, orgID string, how openAmountSettlement) int {
	// A prior attempt of this delivery that started a replacement subscription and then failed before the apply left
	// it recorded: cancel it before deciding again, as handleProrationPaid does (F-A8), so a redelivery never leaves two.
	if priorSub, gerr := d.db.GetWebhookCreatedSubscription(ctx, payment.ID, how.eventType); gerr != nil {
		d.failClaim(ctx, payment.ID, how.eventType, orgID, fmt.Errorf("read prior created subscription: %w", gerr))
		return http.StatusInternalServerError
	} else if priorSub != "" {
		if cerr := billing.GlobalMollieClient().CancelSubscription(ctx, payment.CustomerID, priorSub); cerr != nil && !isMollieAlreadyCanceled(cerr) {
			d.failClaim(ctx, payment.ID, how.eventType, orgID, fmt.Errorf("cancel subscription %s from a prior attempt: %w", priorSub, cerr))
			return http.StatusInternalServerError
		}
		slog.Warn("open amount: cancelled the replacement subscription of a prior failed attempt", "orgID", orgID,
			"subscriptionID", priorSub, "eventType", how.eventType)
	}
	orgBilling, err := d.db.GetOrganizationBilling(ctx, orgID)
	if err != nil {
		d.failClaim(ctx, payment.ID, how.eventType, orgID, fmt.Errorf("get billing: %w", err))
		return http.StatusInternalServerError
	}
	if orgBilling == nil {
		// Money captured for an organisation with no billing row: as handleRenewal, fail the claim and 500 so the reason
		// is recorded and Mollie redelivers while a human looks.
		d.failClaim(ctx, payment.ID, how.eventType, orgID, fmt.Errorf("open amount paid with no billing row"))
		return http.StatusInternalServerError
	}

	// The plan the missed renewal billed for, as handleRenewal decides it: a change scheduled for it, else the current
	// plan (an upgrade waiting on its prorated charge stays pending: renewalPlanChange).
	pending, err := renewalPlanChange(ctx, d.db, orgBilling)
	if err != nil {
		d.failClaim(ctx, payment.ID, how.eventType, orgID, fmt.Errorf("read when the pending change applies: %w", err))
		return http.StatusInternalServerError
	}
	planID, planInterval := orgBilling.PlanID, orgBilling.BillingInterval
	if pending.PlanID != "" {
		planID, planInterval = pending.PlanID, pending.Interval
	}
	// The schedule from the authority, as the renewal reads it. No subscription (the workspace lost it since the
	// payment started) leaves the date empty; the apply then cures nothing but books the money.
	var sched billing.MollieSchedule
	if orgBilling.BillingSubscriptionID != "" {
		sched, err = billing.GlobalMollieClient().GetSubscription(ctx, orgBilling.BillingCustomerID, orgBilling.BillingSubscriptionID)
		if err != nil {
			d.failClaim(ctx, payment.ID, how.eventType, orgID, fmt.Errorf("read subscription schedule: %w", err))
			return http.StatusInternalServerError
		}
	}
	paidAt := paymentPaidAt(payment)
	// 🔴 The open amount pays the failed renewal, so the team keeps its billing day (ruling R240): the paid period starts
	// on the failed renewal's day and a replacement subscription is first charged one interval after it (renewal due
	// 8 Dec, paid 10 Dec: next charge 8 Jan). A try names that day in its metadata. For the open amount paid in the
	// card change's checkout or by a Pay now (both the cure), it is found in the customer's payments at Mollie as the
	// tries find it (billing.FailedRenewalOf). A list Mollie does not answer fails the claim, as the subscription read
	// above does, and Mollie sends the webhook again.
	renewalDueOn := how.renewalDueOn
	if renewalDueOn.IsZero() && openAmountRestores(orgBilling) {
		day, found, ferr := d.failedRenewalDay(ctx, orgBilling)
		if ferr != nil {
			d.failClaim(ctx, payment.ID, how.eventType, orgID, fmt.Errorf("read the failed renewal's day: %w", ferr))
			return http.StatusInternalServerError
		}
		if found {
			renewalDueOn = day
		} else {
			// The safe fallback: dated from this payment, as the cure was before. The billing day moves to the day it
			// was paid, a full interval is paid for, and nothing is charged twice.
			slog.Warn("open amount: the failed renewal is not among the customer's payments at Mollie; the next charges count from the payment",
				"orgID", orgID, "paymentID", payment.ID, "subscriptionID", orgBilling.BillingSubscriptionID, "failedAt", orgBilling.PaymentFailedAt)
		}
	}
	// Where the paid period starts, and the day the next charges count from: the failed renewal's (the open amount pays
	// the renewal it failed, so the billing day stays), or the payment's when that day is not known. 🔴 The event meter
	// follows the period (ruling R244): from the renewal (usageAnchorAt, billing.OpenAmountUsageAnchor) when the period
	// starts there, else from the payment (nil: last_payment_at, as for any payment). Read from the row as it was
	// before this payment: the failure it records is the renewal's.
	periodStart, anchor := paidAt, billing.ChargeDateFromTime(paidAt)
	var usageAnchorAt *time.Time
	if !renewalDueOn.IsZero() {
		periodStart, anchor = renewalDueOn.StartOfDayUTC(), renewalDueOn
		usageAnchorAt = billing.OpenAmountUsageAnchor(renewalDueOn, orgBilling.PaymentFailedAt)
		if !billing.AddIntervalDate(anchor, planInterval).StartOfDayUTC().After(paidAt) {
			// A renewal day so old that one interval after it has passed: the next charge would be due already. Dated
			// from the payment instead.
			slog.Warn("open amount: the failed renewal's day is more than an interval ago; the next charges count from the payment",
				"orgID", orgID, "paymentID", payment.ID, "renewalDueOn", renewalDueOn.String())
			periodStart, anchor = paidAt, billing.ChargeDateFromTime(paidAt)
			usageAnchorAt = nil
		}
	}

	// The next renewals must charge the method this was paid with, unless a try was paid after the team set a newer one
	// (openAmountMandateFor): a card changed while the try was at Mollie is never taken back by it.
	mandateID := openAmountMandateFor(orgBilling, how, payment.MandateID)
	if mandateID != payment.MandateID {
		slog.Info("open amount: a paid try leaves the team's stored payment method in place (stored after the try was claimed, or not named by it); its next renewals charge that one",
			"orgID", orgID, "paymentID", payment.ID, "paidOnMandateID", payment.MandateID, "keptMandateID", mandateID)
	}
	// A subscription Mollie still charges is pointed at that method, as for any card change. One Mollie has ended (its
	// retries of the failed renewal ran out, or the failure's reason cancels at once) cannot be: for a team still past
	// due a new one is started on it, so paying the open amount keeps the plan at any point of the failed-payment window
	// (billing audit 06-12-2026, F15). A passing Mollie failure fails the claim, and the redelivery does it again.
	//
	// 🔴 A team that chose to cancel at the period's end is leaving: no subscription is started, replaced or moved for
	// it, whatever paid. A try or a checkout started before the cancel and paid after it would otherwise start a
	// subscription that charges a team on the free plan a period later. ApplyDunningCure restores nothing for it either,
	// and the payment is booked and alerted for a refund below.
	subscriptionID, replaced := orgBilling.BillingSubscriptionID, false
	switch step := openAmountSubscriptionStepFor(orgBilling, sched); step {
	case openAmountLeaveSubscription:
		slog.Warn("open amount: paid by a team cancelling at the period's end; no subscription started or moved",
			"orgID", orgID, "paymentID", payment.ID, "eventType", how.eventType, "subscriptionID", orgBilling.BillingSubscriptionID)
	case openAmountReplaceSubscription, openAmountEndAndReplaceSubscription:
		if step == openAmountEndAndReplaceSubscription {
			// 🔴 Only one party may charge the renewal: Mollie's live subscription is ended before the new one starts.
			if cerr := billing.EndMollieRetries(ctx, billing.GlobalMollieClient(), orgBilling.BillingCustomerID, orgBilling.BillingSubscriptionID); cerr != nil {
				d.failClaim(ctx, payment.ID, how.eventType, orgID, fmt.Errorf("end the live subscription before replacing it: %w", cerr))
				return http.StatusInternalServerError
			}
			slog.Warn("open amount: paid while Mollie's subscription was still live; it is ended and replaced, so Mollie cannot charge the renewal again",
				"orgID", orgID, "paymentID", payment.ID, "eventType", how.eventType, "subscriptionID", orgBilling.BillingSubscriptionID,
				"mollieStatus", sched.Status)
			sched.Status = "canceled"
		}
		next, rerr := d.replaceEndedSubscription(ctx, payment, orgBilling, sched, planID, planInterval, anchor, how.eventType, mandateID)
		if rerr != nil {
			if next.SubscriptionID != "" {
				d.failClaimWithSub(ctx, payment.ID, how.eventType, orgID, next.SubscriptionID, rerr)
			} else {
				d.failClaim(ctx, payment.ID, how.eventType, orgID, rerr)
			}
			return http.StatusInternalServerError
		}
		slog.Info("open amount: Mollie had ended the subscription; a new one starts",
			"orgID", orgID, "eventType", how.eventType, "endedSubscriptionID", orgBilling.BillingSubscriptionID,
			"subscriptionID", next.SubscriptionID, "nextChargeOn", next.NextChargeOn.String(), "mandateID", mandateID)
		sched, subscriptionID, replaced = next, next.SubscriptionID, true
	case openAmountPointSubscription:
		if err := d.pointSubscriptionAtMandate(ctx, orgBilling, orgID, mandateID); err != nil {
			d.failClaim(ctx, payment.ID, how.eventType, orgID, fmt.Errorf("point subscription at the new mandate: %w", err))
			return http.StatusInternalServerError
		}
	}
	periodEnd := scheduleBoundary(sched.NextChargeOn, billing.AddIntervalDate(anchor, planInterval))
	paidCents, err := parseMollieAmount(payment.Amount)
	if err != nil {
		d.failClaim(ctx, payment.ID, how.eventType, orgID, fmt.Errorf("parse open amount: %w", err))
		return http.StatusInternalServerError
	}
	scenario := d.scenarioFor(orgBilling.BillingCountry, orgBilling.VatID)
	baseCents, vatCents := billing.SplitGrossVAT(paidCents, scenario, orgBilling.BillingCountry, d.cfg.VATOSSDestinationRates)
	// The missed renewal, paid late: drawn as the renewal itself would have been (agreedInvoiceSplit).
	split, discounted, err := d.agreedInvoiceSplit(ctx, orgBilling, paidCents, scenario)
	if err != nil {
		d.failClaim(ctx, payment.ID, how.eventType, orgID, fmt.Errorf("read agreed offer: %w", err))
		return http.StatusInternalServerError
	}
	var discountNetCents int64
	if discounted {
		baseCents, vatCents, discountNetCents = split.NetCents, split.VATCents, split.DiscountNetCents
	}
	description := fmt.Sprintf("Pulse Analytics %s %s", planID, planInterval)

	applied, err := d.db.ApplyDunningCure(ctx, database.DunningCureInput{
		RenewalInput: database.RenewalInput{
			OrgID:           orgID,
			CustomerID:      orgBilling.BillingCustomerID,
			SubscriptionID:  subscriptionID,
			NextChargeOn:    sched.NextChargeOn,
			LastPaymentAt:   paidAt,
			LastPaymentID:   payment.ID,
			PendingPlanID:   pending.PlanID,
			PendingLimit:    pending.Limit,
			PendingInterval: pending.Interval,
			Invoice: database.InvoiceMirrorInput{
				ProviderPaymentID: payment.ID,
				AmountCents:       int(baseCents),
				VATCents:          int(vatCents),
				TotalCents:        int(paidCents),
				Currency:          mollieCurrency(payment),
				Status:            "paid",
				DocumentType:      "invoice",
				BillingCountry:    orgBilling.BillingCountry,
				VATScenario:       billing.VATScenarioString(scenario),
				OdooSyncStatus:    billingstate.OdooPending,
				PeriodStart:       &periodStart,
				PeriodEnd:         &periodEnd,
				DiscountNetCents:  int(discountNetCents),
			},
			WebhookPaymentID: payment.ID,
			WebhookEventType: how.eventType,
		},
		MandateID:            mandateID,
		SubscriptionReplaced: replaced,
		UsageAnchorAt:        usageAnchorAt,
	})
	if err != nil {
		d.failClaim(ctx, payment.ID, how.eventType, orgID, fmt.Errorf("apply dunning cure: %w", err))
		return http.StatusInternalServerError
	}
	recordWebhookCompleted(how.eventType)
	recordPaymentPaid(how.paymentKind, paidCents)
	// The apply stored the payment method the open amount was paid with, whether or not the workspace was cured, so a
	// team that changed it hears of the change either way. Deferred so it goes out last, after the money, the plan and
	// the hard ceiling: a slow Iris delays none of them.
	if how.announceMethod && paymentMethodChanged(orgBilling.BillingMandateID, payment.MandateID) {
		defer announcePaymentMethodUpdated(ctx, d.db, orgID, payment.ID, paidAt)
	}
	openInvoice := d.invoiceDataForOrg(ctx, orgID, payment.ID, baseCents, vatCents, paidCents, description, scenario, &periodStart, &periodEnd)
	openInvoice.DiscountNetCents = int(discountNetCents)
	d.odoo.Kick(odoosync.Job{
		OrgID:             orgID,
		ProviderPaymentID: payment.ID,
		Invoice:           openInvoice,
		AmountCents:       paidCents,
		Description:       description,
	})
	if !applied {
		// Paid, booked, and nothing to cure: the dunning expiry ran between the payment's start and its end, the
		// workspace is active again, or it chose to cancel at the period's end. The customer paid for a plan the row no
		// longer shows, or one it is leaving.
		if replaced {
			// The replacement started for this payment belongs to a plan the row no longer shows: it must never charge.
			if cerr := billing.GlobalMollieClient().CancelSubscription(ctx, orgBilling.BillingCustomerID, subscriptionID); cerr != nil && !isMollieAlreadyCanceled(cerr) {
				slog.Error("open amount: the replacement subscription for a team with nothing to cure could not be cancelled",
					"orgID", orgID, "subscriptionID", subscriptionID, "error", cerr)
			}
		}
		metrics.BillingStateDivergence.Inc()
		slog.Error("mollie webhook: open amount paid with nothing to restore; booked, plan not restored",
			"orgID", orgID, "paymentID", payment.ID, "status", orgBilling.SubscriptionStatus,
			"cancelAtPeriodEnd", orgBilling.CancelAtPeriodEnd, "eventType", how.eventType)
		if d.alerter != nil {
			d.alerter.FireAsync(openAmountUnrestoredAlert(how, orgBilling, payment.ID, paidAt))
		}
		return http.StatusOK
	}
	if how.renewalRetry {
		metrics.BillingRenewalRetries.WithLabelValues(metrics.RenewalRetryPaid).Inc()
	}
	d.refreshHardCeiling(ctx, orgID)
	slog.Info("mollie webhook: open amount paid, subscription active again", "orgID", orgID, "paymentID", payment.ID,
		"eventType", how.eventType, "subscriptionID", subscriptionID, "nextChargeOn", sched.NextChargeOn.String(),
		"eventsCountFrom", usageAnchorAt)
	return http.StatusOK
}

// openAmountRestores reports whether a paid open amount restores ob's plan, as ApplyDunningCure decides it: the team
// still past due with its failure recorded, not cancelling, with a subscription. Only then does the failed renewal's day
// date anything.
func openAmountRestores(ob *database.OrganizationBilling) bool {
	return ob != nil && ob.SubscriptionStatus == billingstate.StatusPastDue && ob.PaymentFailedAt != nil &&
		!ob.CancelAtPeriodEnd && ob.BillingSubscriptionID != ""
}

// failedRenewalDay is the day ob's failed renewal was due: the charge of its subscription that did not go through, made
// last before the failure was recorded, as Pulse's tries find it (billing.FailedRenewalOf) in the customer's payments at
// Mollie. found is false when Mollie lists no such charge (or the customer is not Mollie's); an error means Mollie did
// not answer.
func (d webhookDeps) failedRenewalDay(ctx context.Context, ob *database.OrganizationBilling) (day billing.ChargeDate, found bool, err error) {
	if !billing.IsMollieCustomerID(ob.BillingCustomerID) {
		return billing.ChargeDate{}, false, nil
	}
	payments, err := billing.GlobalMollieClient().ListCustomerPayments(ctx, ob.BillingCustomerID, time.Now().Add(-billing.OpenAmountPaymentsLookback))
	if err != nil {
		return billing.ChargeDate{}, false, err
	}
	failed, ok := billing.FailedRenewalOf(payments, ob.BillingSubscriptionID, *ob.PaymentFailedAt)
	if !ok {
		return billing.ChargeDate{}, false, nil
	}
	return failed.DueOn, true, nil
}

// openAmountSubscriptionStep is what settleOpenAmount does to a team's Mollie subscription when its open amount is paid
// (openAmountSubscriptionStepFor).
type openAmountSubscriptionStep int

const (
	// openAmountPointSubscription: the subscription Mollie still charges (or none) is pointed at the mandate the
	// payment was made on, as for any card change (pointSubscriptionAtMandate does nothing without one).
	openAmountPointSubscription openAmountSubscriptionStep = iota
	// openAmountReplaceSubscription: Mollie has ended the subscription of a team still past due; a new one starts on the
	// payment's method (replaceEndedSubscription), so paying keeps the plan.
	openAmountReplaceSubscription
	// openAmountEndAndReplaceSubscription: the subscription of a team still past due is live, so Mollie may still retry
	// the failed renewal on it, and that retry would charge the same period again. It is ended first (the cancellation a
	// Pay now makes), then replaced as an ended one is (design 10-12-2026, change 3): a checkout opened before the card
	// change took the renewal over, or a race.
	openAmountEndAndReplaceSubscription
	// openAmountLeaveSubscription: the team chose to cancel at the period's end and is leaving: no subscription is
	// started, replaced or moved, whatever paid.
	openAmountLeaveSubscription
)

// openAmountSubscriptionStepFor decides openAmountSubscriptionStep from the team's billing row (read under its billing
// lock) and its subscription as Mollie states it. 🔴 A team cancelling at the period's end comes first: a try or a
// checkout started before the cancel and paid after it must never start a subscription that charges the team again a
// period later on the free plan.
func openAmountSubscriptionStepFor(ob *database.OrganizationBilling, sched billing.MollieSchedule) openAmountSubscriptionStep {
	switch {
	case ob.CancelAtPeriodEnd:
		return openAmountLeaveSubscription
	case ob.SubscriptionStatus == billingstate.StatusPastDue && ob.BillingSubscriptionID != "" && sched.Ended():
		return openAmountReplaceSubscription
	case ob.SubscriptionStatus == billingstate.StatusPastDue && ob.PaymentFailedAt != nil && ob.BillingSubscriptionID != "" &&
		sched.SubscriptionID != "":
		return openAmountEndAndReplaceSubscription
	}
	return openAmountPointSubscription
}

// openAmountUnrestoredAlert is the alert for an open amount paid with nothing to restore (ApplyDunningCure applied
// nothing): the same critical billing alert for each reason, worded for it. The team is no longer past due (refund it,
// or reinstate the plan by hand), or it chose to cancel at the period's end (no subscription was started: refund it).
// The money and the invoice are booked either way.
func openAmountUnrestoredAlert(how openAmountSettlement, ob *database.OrganizationBilling, paymentID string, paidAt time.Time) alerts.Alert {
	title := how.paidKind + " paid while nothing was past due"
	why := "the subscription was no longer past due, so its plan was not restored"
	todo := "refund the payment, or reinstate the plan by hand"
	if ob.CancelAtPeriodEnd {
		title = how.paidKind + " paid by a team cancelling at the period's end"
		why = "the team had chosen to cancel at the end of its period, so no subscription was started and its plan was not restored"
		todo = "refund the payment"
	}
	return alerts.Alert{
		Type:     alerts.BillingWebhookFailed,
		Severity: alerts.Critical,
		Title:    title,
		Details: fmt.Sprintf("Org: %s\nPayment: %s (paid %s)\nStatus when paid: %s\n\n"+
			"%s, but %s. The money and the invoice are booked: %s.",
			ob.OrganizationID, paymentID, paidAt.Format(time.RFC3339), ob.SubscriptionStatus, how.unpaidWhat, why, todo),
	}
}

// ---------- claim helpers ----------

// claimWebhookEvent claims (paymentID, eventType) and records the outcome on
// pulse_billing_webhook_events_total exactly once per delivery: claimed on a
// fresh/reclaimed event, duplicate on a redelivery of an already-handled one. A
// claim I/O error is not an event outcome (the DB is unreachable, the event is
// neither claimed nor a duplicate) and is left to the caller to surface. The
// terminal outcomes (completed / failed) are recorded by recordWebhookCompleted
// and failClaim/failClaimWithSub, so every claimed event lands exactly one of
// them.
func (d webhookDeps) claimWebhookEvent(ctx context.Context, paymentID, eventType, orgID string) (bool, error) {
	claimed, err := d.db.ClaimWebhookEvent(ctx, paymentID, eventType, orgID)
	if err != nil {
		return false, err
	}
	if claimed {
		metrics.BillingWebhookEvents.WithLabelValues(eventType, "claimed").Inc()
	} else {
		metrics.BillingWebhookEvents.WithLabelValues(eventType, "duplicate").Inc()
	}
	return claimed, nil
}

// recordWebhookCompleted counts a webhook event that finished processing (its
// claim was marked done, whether the underlying payment was paid or failed). Call
// it once, after the composite tx / explicit CompleteWebhookEvent succeeds.
func recordWebhookCompleted(eventType string) {
	metrics.BillingWebhookEvents.WithLabelValues(eventType, "completed").Inc()
}

// recordPaymentPaid counts a money-in event: one payment of the given kind plus
// its gross amount in cents. Call it once, after the paid composite tx commits.
func recordPaymentPaid(kind string, grossCents int64) {
	metrics.BillingPayments.WithLabelValues(kind, "paid").Inc()
	if grossCents > 0 {
		metrics.BillingPaymentAmountCents.WithLabelValues(kind).Add(float64(grossCents))
	}
}

// failClaim records a post-claim failure and fires an ops alert once attempts
// cross the threshold, so a webhook stuck failing repeatedly is surfaced.
func (d webhookDeps) failClaim(ctx context.Context, paymentID, eventType, orgID string, cause error) {
	metrics.BillingWebhookEvents.WithLabelValues(eventType, "failed").Inc()
	slog.Error("webhook: post-claim failure", "error", cause, "orgID", orgID, "paymentID", paymentID, "event", eventType)
	if err := d.db.FailWebhookEvent(ctx, paymentID, eventType, cause.Error()); err != nil {
		slog.Error("webhook: mark failed failed", "error", err, "orgID", orgID, "paymentID", paymentID)
	}
	d.maybeAlertRepeatedFailure(ctx, paymentID, eventType, orgID, cause, "")
}

// failClaimWithSub is failClaim for the case where a Mollie subscription was
// created but the DB apply failed — the alert names the sub id for manual
// compensation (P0-3).
func (d webhookDeps) failClaimWithSub(ctx context.Context, paymentID, eventType, orgID, subscriptionID string, cause error) {
	metrics.BillingWebhookEvents.WithLabelValues(eventType, "failed").Inc()
	// A subscription exists at Mollie with no local record — that IS the state
	// divergence, on attempt 1, whether or not an email later fires (F-A29:
	// the maybeAlert threshold meant attempts 1-2 produced no signal anywhere,
	// while a comment claimed this counter was incremented).
	metrics.BillingStateDivergence.Inc()
	slog.Error("webhook: post-claim failure with orphaned Mollie subscription", "error", cause, "orgID", orgID, "paymentID", paymentID, "event", eventType, "subscriptionID", subscriptionID)
	if err := d.db.FailWebhookEvent(ctx, paymentID, eventType, fmt.Sprintf("%v (mollie sub %s)", cause, subscriptionID)); err != nil {
		slog.Error("webhook: mark failed failed", "error", err, "orgID", orgID, "paymentID", paymentID)
	}
	d.maybeAlertRepeatedFailure(ctx, paymentID, eventType, orgID, cause, subscriptionID)
}

// maybeAlertRepeatedFailure emails ops when a claim that has failed
// alertOpsAttemptsThreshold or more times ALSO left an orphaned Mollie subscription
// behind. It is deliberately narrower than its name suggests since 04-08-2026: the
// generic repeated-webhook-failure case is covered by PulseBillingWebhookFailures,
// which fires on the first failure in 15m rather than waiting for the Nth. Callers
// passing an empty subscriptionID therefore get no email — see the body.
func (d webhookDeps) maybeAlertRepeatedFailure(ctx context.Context, paymentID, eventType, orgID string, cause error, subscriptionID string) {
	if d.alerter == nil {
		return
	}
	attempts, err := d.db.GetWebhookEventAttempts(ctx, paymentID, eventType)
	if err != nil {
		slog.Error("webhook: read attempts for alert failed", "error", err, "paymentID", paymentID)
		return
	}
	if attempts < alertOpsAttemptsThreshold {
		return
	}
	// The generic "Billing webhook repeatedly failing" email was removed 04-08-2026:
	// PulseBillingWebhookFailures (alerts.yml:1063/:1072) watches
	// pulse_billing_webhook_events_total{outcome="failed"} and fires on the FIRST failure
	// in 15m, escalating to critical past 3 — where this waited for
	// alertOpsAttemptsThreshold. Prometheus is strictly faster and strictly broader.
	//
	// ⚠️ THE ORPHANED-SUBSCRIPTION CASE STILL EMAILS, deliberately. That is not "a webhook
	// failed", it is "a subscription exists at Mollie that we have no local record of and
	// the customer may be billed for" — and the Mollie subscription ID is the whole
	// payload. No metric label can carry it at bounded cardinality, so the email stays.
	// pulse_billing_state_divergence_total counts the same event for
	// PulseBillingStateDivergence; the counter tells you it happened, the email tells you
	// which subscription to go cancel.
	if subscriptionID == "" {
		return
	}
	details := fmt.Sprintf("Organization: %s\nPayment: %s\nEvent: %s\nAttempts: %d\nError: %v", orgID, paymentID, eventType, attempts, cause)
	details += fmt.Sprintf("\nOrphaned Mollie subscription: %s (manual compensation may be needed)", subscriptionID)
	d.alerter.FireAsync(alerts.Alert{
		Type:     alerts.BillingWebhookFailed,
		Severity: alerts.Critical,
		Title:    "Billing webhook failing with orphaned Mollie subscription",
		Details:  details,
	})
}

// ---------- small helpers ----------

// scenarioFor derives the VAT scenario OFFLINE from checkout-validated state.
//
// No live VIES call, deliberately (F-A3). The old shape called VIES inside the
// webhook handlers — inside the per-org advisory lock, on a held DB conn — and
// DISCARDED the error, so a VIES outage silently rebooked a reverse-charge
// customer's invoice as domestic 21% VAT that was never charged. The refund
// path (pinnedRefundScenario) already refused to do this; the asymmetry was
// the bug, not a decision.
//
// Trusting `vatID != ""` is sound because a stored VAT id IS a validated one:
// checkout and PATCH /settings both validate fail-closed BEFORE persisting
// (F-A33), and invalid ids are refused rather than stored. Fail-closed here
// would be the wrong shape anyway — the money is already captured, and
// refusing to book it during a VIES outage strands a paying customer.
func (d webhookDeps) scenarioFor(country, vatID string) billing.VATScenario {
	return billing.DetermineVATScenario(country, vatID, vatID != "")
}

// pinnedRefundScenario resolves the VAT scenario + billing country a credit note
// must inherit from the ORIGINAL invoice it reverses (§5). It looks up the invoice
// mirror keyed on the refunded charge's payment id and returns that row's pinned
// values. When no original mirror exists (e.g. a legacy charge with no mirror), it
// falls back to the org's current billing country and its STORED VAT id — which
// was VIES-validated at checkout — with a VIES-free scenario determination, and
// logs a Warning. Trusting the stored VAT id keeps an EU B2B reverse charge as
// reverse charge on the credit note instead of silently downgrading it to domestic
// 21%; there is still NO live VIES call, so a refund never blocks or shifts on
// current VIES state.
func (d webhookDeps) pinnedRefundScenario(ctx context.Context, originalPaymentID string, orgBilling *database.OrganizationBilling) (billing.VATScenario, string) {
	original, err := d.db.GetInvoiceMirrorByPaymentID(ctx, originalPaymentID)
	if err != nil {
		slog.Error("refund-in: resolve original invoice for scenario pin failed", "error", err, "paymentID", originalPaymentID)
	} else if original != nil {
		return billing.ParseVATScenario(original.VATScenario), original.BillingCountry
	}

	// No original mirror — fall back to the org's current country and stored VAT id
	// without a VIES call. The stored VAT id was validated at checkout, so we treat
	// it as valid (vatValid = VatID != "") rather than degrading a reverse-charge
	// refund to domestic.
	country := ""
	vatID := ""
	if orgBilling != nil {
		country = orgBilling.BillingCountry
		vatID = orgBilling.VatID
	}
	slog.Warn("refund-in: no original invoice mirror to pin VAT scenario, recomputing from stored VAT id without VIES",
		"paymentID", originalPaymentID, "country", country)
	return billing.DetermineVATScenario(country, vatID, vatID != ""), country
}

// invoiceDataForOrg builds Odoo InvoiceData by reading the org billing row for the
// partner/address fields. Used by first-payment and renewal where the caller does
// not already hold a fresh billing row with all fields. periodStart/periodEnd carry
// the service period the invoice covers (deferred revenue, §4).
func (d webhookDeps) invoiceDataForOrg(ctx context.Context, orgID, providerPaymentID string, baseCents, vatCents, totalCents int64, description string, scenario billing.VATScenario, periodStart, periodEnd *time.Time) billing.InvoiceData {
	ob, err := d.db.GetOrganizationBilling(ctx, orgID)
	if err != nil || ob == nil {
		if err != nil {
			slog.Error("webhook: read billing for invoice data failed", "error", err, "orgID", orgID)
		}
		return billing.InvoiceData{
			ID: providerPaymentID, SubTotal: int(baseCents), Tax: int(vatCents), Total: int(totalCents),
			Currency: "EUR", Description: description, Date: time.Now(), VATScenario: scenario,
			PeriodStart: periodStart, PeriodEnd: periodEnd,
		}
	}
	return invoiceDataFromBilling(ob, providerPaymentID, baseCents, vatCents, totalCents, description, scenario, time.Now(), periodStart, periodEnd)
}

// extractMollieMetadata extracts key/value metadata from a Mollie payment (billing.MetadataStrings, which the billing
// pass also reads payment lists with).
func extractMollieMetadata(payment *billing.MolliePaymentAccessor) map[string]string {
	if payment == nil {
		return make(map[string]string)
	}
	return billing.MetadataStrings(payment.Metadata)
}

// parseMollieAmount parses a Mollie Amount value (decimal string) into cents. A
// nil amount is 0 with no error; a malformed value returns an error rather than a
// silent 0, so callers on a money path can refuse to act on garbage (§3.10).
func parseMollieAmount(amount *billing.MollieAmountAccessor) (int64, error) {
	if amount == nil {
		return 0, nil
	}
	f, err := strconv.ParseFloat(strings.TrimSpace(amount.Value), 64)
	if err != nil {
		return 0, fmt.Errorf("parse mollie amount %q: %w", amount.Value, err)
	}
	return int64(math.Round(f * 100)), nil
}

// mollieCurrency returns the payment's own currency, EUR when Mollie sent none.
// The invoice mirrors and the payment-failed payload used to hardcode "EUR"
// regardless of what was captured (F-A2/F-E1) — everything billed today IS EUR,
// but a record must state the currency of the money it records.
func mollieCurrency(payment *billing.MolliePaymentAccessor) string {
	if payment != nil && payment.Amount != nil && payment.Amount.Currency != "" {
		return payment.Amount.Currency
	}
	return "EUR"
}

// mollieIntervalFor maps our interval string to Mollie's interval format.
func mollieIntervalFor(interval string) string {
	if interval == "year" {
		return "12 months"
	}
	return "1 month"
}

// paymentPaidAt returns the instant Mollie captured a payment.
//
// It is the authority's own value (Payment.paidAt), and using it instead of
// time.Now() is what makes a delayed webhook — or a deliberate replay of one that
// was dropped — book the period the money was actually FOR rather than the period
// it happened to be reprocessed in. That property is what phase 4's replay of
// tr_JXadytM6YKFz2iytd2QVJ rests on.
//
// Falls back to now only when Mollie sent no paidAt, which cannot happen for a
// payment whose status is "paid" — the only status that reaches these handlers.
func paymentPaidAt(payment *billing.MolliePaymentAccessor) time.Time {
	if payment != nil && payment.PaidAt != nil && !payment.PaidAt.IsZero() {
		return payment.PaidAt.UTC()
	}
	slog.Warn("mollie webhook: paid payment carried no paidAt; falling back to now",
		"component", "billing", "paymentID", payment.ID)
	return time.Now().UTC()
}

// paymentFailedAt is when Mollie says a payment stopped being payable: failedAt, expiredAt or canceledAt, else its
// creation (a failed payment was attempted no earlier than it was created). Mollie's clock, never ours, as
// paymentPaidAt.
func paymentFailedAt(payment *billing.MolliePaymentAccessor) time.Time {
	for _, t := range []*time.Time{payment.FailedAt, payment.ExpiredAt, payment.CanceledAt, payment.CreatedAt} {
		if t != nil && !t.IsZero() {
			return t.UTC()
		}
	}
	slog.Warn("mollie webhook: failed payment carried no timestamp; falling back to now",
		"component", "billing", "paymentID", payment.ID)
	return time.Now().UTC()
}

// scheduleBoundary resolves a charge date to the instant an invoice service period
// ENDS: the start of that day, in UTC.
//
// Start-of-day and not end-of-day, deliberately: a period boundary and a deadline
// are different questions (internal/billingstate.ChargeDate documents both). An
// invoice running to the last nanosecond of a day would print an end date one day
// after the day it means.
//
// fallback is the date we proposed to Mollie, used only if Mollie stated no next
// charge date — possible on a subscription it considers completed. It is still a
// calendar date from the same conversation, not an invented time-of-day, and the
// substitution is logged because a missing schedule on a live subscription is
// something the reconciler should be correcting.
func scheduleBoundary(next, fallback billing.ChargeDate) time.Time {
	if !next.IsZero() {
		return next.StartOfDayUTC()
	}
	slog.Warn("mollie webhook: subscription carried no nextPaymentDate; using the proposed start date for the invoice period",
		"component", "billing", "fallback", fallback.String())
	return fallback.StartOfDayUTC()
}

// agreedInvoiceSplit draws a renewal-type charge (a renewal, or a failed one paid late) as the list price minus a
// discount (ruling D3) when the team's subscription was created at an accepted offer's price below the list price and
// no plan change is pending: a pending change means the charge is for a new subscription at the new plan's list price,
// which the old offer's list price says nothing about. false is an ordinary single-line invoice. A custom offer (no list
// price: a size the list does not hold, or a site limit) always renews as one line at its renewal price (ruling D11), so
// it is false here by design. An agreement whose offer cannot be read is an error, so the claim fails and the payment
// is redelivered rather than booked half-known.
func (d webhookDeps) agreedInvoiceSplit(ctx context.Context, ob *database.OrganizationBilling, paidCents int64, scenario billing.VATScenario) (billing.DiscountSplit, bool, error) {
	if ob == nil || ob.AgreedOfferID == "" || ob.PendingPlanID != "" {
		return billing.DiscountSplit{}, false, nil
	}
	offer, err := d.db.GetBillingOffer(ctx, ob.AgreedOfferID)
	if err != nil {
		return billing.DiscountSplit{}, false, err
	}
	if offer == nil {
		return billing.DiscountSplit{}, false, fmt.Errorf("agreed offer %s not found", ob.AgreedOfferID)
	}
	if offer.ListPriceCents == nil {
		return billing.DiscountSplit{}, false, nil
	}
	split, ok := billing.DiscountLines(*offer.ListPriceCents, paidCents, scenario, ob.BillingCountry, d.cfg.VATOSSDestinationRates)
	return split, ok, nil
}
