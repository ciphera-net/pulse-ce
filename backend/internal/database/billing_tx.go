//go:build !community

package database

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"hash/fnv"
	"time"

	"github.com/lib/pq"

	"github.com/ciphera/pulse-backend/internal/billingstate"
	"github.com/ciphera/pulse-backend/internal/plans"
)

// billing_tx.go holds the composite, all-or-nothing billing operations that the
// webhook handlers and lifecycle worker invoke. Each groups several
// organization_billing / invoices / billing_webhook_events writes into one short
// BeginTx so a partial failure rolls back cleanly — no half-applied subscription
// state, and no entitlement change that outlives the money that justified it.
//
// Design principle (15-07-2026-billing-hardening §0.1): a transaction never wraps
// a network call. All Mollie/Odoo I/O happens in the handler BEFORE/AFTER these
// functions; what runs here is purely local SQL.

// ---------------------------------------------------------------------------
// Per-org advisory lock
// ---------------------------------------------------------------------------

// billingLockKey derives a stable 64-bit advisory-lock key from an org UUID,
// namespaced so it cannot collide with advisory locks taken elsewhere.
func billingLockKey(orgID string) int64 {
	h := fnv.New64a()
	_, _ = h.Write([]byte("billing:" + orgID))
	// pg_advisory_lock takes a signed bigint; reinterpret the unsigned hash bits.
	return int64(h.Sum64())
}

// WithBillingLock runs fn while holding a session-level Postgres advisory lock
// keyed on orgID, on a single dedicated connection. Concurrent duplicate flows
// for the same org serialize: the second caller blocks until the first releases,
// then re-reads state and no-ops. The lock is always released (even on panic)
// because it rides the same *sql.Conn we close in the deferred cleanup, and we
// additionally issue an explicit pg_advisory_unlock.
//
// The lock is acquired with the caller's ctx so a cancelled/timed-out context
// aborts the blocking acquire instead of hanging.
func (c *Client) WithBillingLock(ctx context.Context, orgID string, fn func(ctx context.Context) error) error {
	if orgID == "" {
		return errors.New("WithBillingLock: empty orgID")
	}
	key := billingLockKey(orgID)

	conn, err := c.getDB().Conn(ctx)
	if err != nil {
		return fmt.Errorf("billing lock: acquire conn: %w", err)
	}
	// Closing the conn returns it to the pool; a session-level advisory lock is
	// released when the session ends, but we unlock explicitly first so the same
	// pooled backend does not carry the lock forward.
	defer conn.Close()

	if _, err := conn.ExecContext(ctx, `SELECT pg_advisory_lock($1)`, key); err != nil {
		return fmt.Errorf("billing lock: acquire: %w", err)
	}
	defer func() {
		// Best-effort unlock on a short, independent context so a cancelled caller
		// ctx cannot leave the lock held. Errors are non-fatal: worst case the
		// session-level lock is dropped when the conn closes.
		unlockCtx, cancel := context.WithTimeout(context.Background(), FastQueryTimeout)
		defer cancel()
		_, _ = conn.ExecContext(unlockCtx, `SELECT pg_advisory_unlock($1)`, key)
	}()

	return fn(ctx)
}

// ---------------------------------------------------------------------------
// Webhook claim ledger
// ---------------------------------------------------------------------------

// reclaimWindow is how long a 'processing' claim may sit before a redelivery is
// allowed to reclaim it (the original handler is assumed dead/stuck).
const reclaimWindow = 10 * time.Minute

// ClaimWebhookEvent attempts to claim (paymentID, eventType) for processing.
//
// Returns claimed=true exactly once per logical event under normal operation:
//   - fresh row: INSERT wins → claimed.
//   - existing 'failed' row, or 'processing' row older than reclaimWindow: a
//     conditional UPDATE reclaims it (attempts++), → claimed.
//   - existing 'done' row, or a fresh 'processing' row: → claimed=false, meaning
//     "duplicate delivery, do nothing, ack 200".
//
// The whole decision is a single statement so it is race-free under concurrent
// duplicate deliveries: at most one caller observes claimed=true.
func (c *Client) ClaimWebhookEvent(ctx context.Context, paymentID, eventType, orgID string) (bool, error) {
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()

	var orgArg interface{}
	if orgID != "" {
		orgArg = orgID
	}

	// INSERT the claim; on conflict, reclaim only when the prior attempt failed or
	// a processing attempt has gone stale (claimed_at older than the reclaim
	// window, passed as whole seconds and multiplied into a Postgres interval).
	// The RETURNING row is present iff we own the claim (either the INSERT or the
	// reclaiming UPDATE fired).
	const q = `
		INSERT INTO billing_webhook_events (payment_id, event_type, org_id, status, attempts, claimed_at)
		VALUES ($1, $2, $3, 'processing', 1, NOW())
		ON CONFLICT (payment_id, event_type) DO UPDATE
			SET status     = 'processing',
			    attempts   = billing_webhook_events.attempts + 1,
			    org_id     = COALESCE(EXCLUDED.org_id, billing_webhook_events.org_id),
			    last_error = '',
			    claimed_at = NOW()
			WHERE billing_webhook_events.status = 'failed'
			   OR (billing_webhook_events.status = 'processing'
			       AND billing_webhook_events.claimed_at < NOW() - ($4 * interval '1 second'))
		RETURNING payment_id
	`
	var returned string
	err := c.getDB().QueryRowContext(ctx, q, paymentID, eventType, orgArg, int64(reclaimWindow.Seconds())).Scan(&returned)
	if errors.Is(err, sql.ErrNoRows) {
		// Conflict hit but the WHERE excluded reclaim: already done or freshly processing.
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("claim webhook event: %w", err)
	}
	return true, nil
}

// CompleteWebhookEvent marks a claimed event as successfully handled.
func (c *Client) CompleteWebhookEvent(ctx context.Context, paymentID, eventType string) error {
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()
	return completeWebhookEventTx(ctx, c.getDB(), paymentID, eventType)
}

func completeWebhookEventTx(ctx context.Context, q dbtx, paymentID, eventType string) error {
	const stmt = `
		UPDATE billing_webhook_events
		SET status = 'done', last_error = '', completed_at = NOW()
		WHERE payment_id = $1 AND event_type = $2`
	if _, err := q.ExecContext(ctx, stmt, paymentID, eventType); err != nil {
		return fmt.Errorf("complete webhook event: %w", err)
	}
	return nil
}

// FailWebhookEvent marks a claimed event as failed so a redelivery can reclaim it
// (once past the reclaim window) and so ops alerting can key off repeated failure.
func (c *Client) FailWebhookEvent(ctx context.Context, paymentID, eventType, errMsg string) error {
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()
	const stmt = `
		UPDATE billing_webhook_events
		SET status = 'failed', last_error = $3
		WHERE payment_id = $1 AND event_type = $2`
	if _, err := c.getDB().ExecContext(ctx, stmt, paymentID, eventType, errMsg); err != nil {
		return fmt.Errorf("fail webhook event: %w", err)
	}
	return nil
}

// GetWebhookEventAttempts returns the current attempt count for a claim row, or 0
// when the row is absent. Used by ops-alerting to decide when a repeatedly-failing
// webhook warrants a page.
func (c *Client) GetWebhookEventAttempts(ctx context.Context, paymentID, eventType string) (int, error) {
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()
	var attempts int
	err := c.getDB().QueryRowContext(ctx,
		`SELECT attempts FROM billing_webhook_events WHERE payment_id = $1 AND event_type = $2`,
		paymentID, eventType).Scan(&attempts)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, nil
	}
	if err != nil {
		return 0, fmt.Errorf("get webhook event attempts: %w", err)
	}
	return attempts, nil
}

// ---------------------------------------------------------------------------
// Composite subscription operations (one tx each)
// ---------------------------------------------------------------------------

// InvoiceMirrorInput carries the invoice-mirror fields written inside a composite
// billing transaction. AmountCents/VATCents/TotalCents are net/VAT/gross.
type InvoiceMirrorInput struct {
	ProviderPaymentID string
	AmountCents       int
	VATCents          int
	TotalCents        int
	Currency          string
	Status            string // paid | failed | refunded | voided
	DocumentType      string // invoice | credit_note
	BillingCountry    string
	VATScenario       string
	OdooSyncStatus    string // pending for new rows, synced for already-synced
	// PeriodStart/PeriodEnd are the service period the invoice covers (deferred
	// revenue). Nullable — set on charge mirrors, left NULL on refund/credit-note
	// mirrors and where the period is unknown.
	PeriodStart *time.Time
	PeriodEnd   *time.Time
	// SourcePaymentID is the Mollie payment a CREDIT NOTE reverses.
	//
	// Empty on ordinary invoices. It exists because a credit note's key is now
	// `refund_in_<refundID>` — unique per refund, and therefore no longer able to
	// carry the payment id the way the old per-payment key did. Written as SQL
	// NULL when empty, so "cannot be compared" is distinguishable from "nothing
	// was refunded".
	SourcePaymentID string
	// DiscountNetCents is the discount line's net (negative) when the invoice is drawn as the list price minus a
	// discount (billing.DiscountLines); 0 is an ordinary single line. AmountCents and VATCents are then the whole
	// invoice's net and VAT as Odoo computes them from the two lines.
	DiscountNetCents int
}

// SubscriptionActivationInput is the first-payment activation payload.
type SubscriptionActivationInput struct {
	OrgID          string
	CustomerID     string
	SubscriptionID string
	PlanID         string
	Interval       string
	PageviewLimit  int64
	// NextChargeOn is Mollie's own next-charge date, echoed back from the created
	// subscription. Not derived here, and not an instant — see
	// internal/billingstate.ChargeDate.
	NextChargeOn  billingstate.ChargeDate
	MandateID     string
	LastPaymentAt time.Time
	LastPaymentID string
	Invoice       InvoiceMirrorInput
	// AgreedOfferID is the offer this first payment accepted (billing_offers, migration 286), or "" for a checkout at
	// the price list. Written either way: a team that re-subscribes at the list price leaves any old agreement.
	AgreedOfferID string
	// WebhookPaymentID/WebhookEventType identify the claim row to mark done.
	WebhookPaymentID string
	WebhookEventType string
}

// ApplySubscriptionActivation applies a first successful payment atomically:
// upsert the org subscription to active, record the setup's plan step as passed,
// record mandate + last payment, write the invoice mirror (pending Odoo sync), and
// mark the webhook claim done.
func (c *Client) ApplySubscriptionActivation(ctx context.Context, p SubscriptionActivationInput) error {
	ctx, cancel := withTimeout(ctx, MediumQueryTimeout)
	defer cancel()
	return c.withTx(ctx, func(tx *sql.Tx) error {
		if err := updateOrgSubscriptionTx(ctx, tx, p.OrgID, p.CustomerID, p.SubscriptionID,
			billingstate.StatusActive, p.PlanID, p.Interval, p.PageviewLimit, p.NextChargeOn); err != nil {
			return err
		}
		// A paying team has chosen its plan, so the setup's plan step is done (setup_completed_at, migration 304,
		// ruling R146), in the transaction that changes the plan: the step never shows again once this payment is
		// confirmed, and an activation that rolls back records nothing. An earlier stamp stays (the owner passed the
		// step before paying, or the team paid before).
		if _, err := completeOrganizationSetup(ctx, tx, p.OrgID); err != nil {
			return err
		}
		if err := setAgreedOfferTx(ctx, tx, p.OrgID, p.AgreedOfferID); err != nil {
			return err
		}
		if p.AgreedOfferID != "" {
			if err := acceptBillingOfferTx(ctx, tx, p.OrgID, p.AgreedOfferID, p.LastPaymentID); err != nil {
				return err
			}
		}
		// The payment this activation settles is by definition no longer a
		// pending checkout (migration 159) — clear the duplicate-checkout
		// marker in the same tx so the guard can never refuse a customer over
		// a payment that already activated their plan.
		if err := clearCheckoutPendingTx(ctx, tx, p.OrgID); err != nil {
			return err
		}
		// A successful FIRST payment also clears any historical dunning stamp.
		// payment_failed_at is set-once (WHERE ... IS NULL) and was previously
		// cleared only by a renewal — an org that was ever dunned out and later
		// re-subscribed carried a years-old date, so its NEXT failure skipped
		// the entire dunning grace window and cancelled on the first miss (F-A6).
		if err := clearPaymentFailedAtTx(ctx, tx, p.OrgID); err != nil {
			return err
		}
		if p.MandateID != "" {
			if err := updateBillingMandateIDTx(ctx, tx, p.OrgID, p.MandateID); err != nil {
				return err
			}
		}
		if err := updateOrgLastPaymentAtTx(ctx, tx, p.OrgID, p.LastPaymentAt); err != nil {
			return err
		}
		if err := updateLastPaymentIDTx(ctx, tx, p.OrgID, p.LastPaymentID); err != nil {
			return err
		}
		if err := upsertInvoiceMirrorInputTx(ctx, tx, p.OrgID, p.Invoice); err != nil {
			return err
		}
		return completeWebhookEventTx(ctx, tx, p.WebhookPaymentID, p.WebhookEventType)
	})
}

// RenewalInput is the recurring-payment renewal payload. When PendingPlanID != ""
// a deferred plan change (downgrade) is applied on this cycle; otherwise the
// period is advanced in place.
type RenewalInput struct {
	OrgID          string
	CustomerID     string
	SubscriptionID string
	// NextChargeOn is read from Mollie (GetSubscription) before this tx opens, so
	// the date stored is the authority's and not our arithmetic.
	NextChargeOn  billingstate.ChargeDate
	LastPaymentAt time.Time
	LastPaymentID string

	// Pending plan application (all three set together, or all empty/zero).
	PendingPlanID   string
	PendingLimit    int64
	PendingInterval string

	Invoice InvoiceMirrorInput

	WebhookPaymentID string
	WebhookEventType string

	// NewSubscription: the subscription the renewal was paid on was replaced so the team keeps its billing day (a retry
	// of Mollie's paid late), and SubscriptionID is the replacement, which the row then stores. Read by ApplyRenewal only.
	NewSubscription bool

	// UsageAnchorAt is where the event meter counts from after this renewal (usage_anchor_at, migration 326) when that
	// is not the payment: where the renewal fell due (the failed renewal's day for a retry of Mollie's paid late,
	// billing.OpenAmountUsageAnchor; the charge's own creation for a direct debit that settled days after it). nil: the
	// meter counts from LastPaymentAt, as for any payment. Read by ApplyRenewal only: ApplyDunningCure has its own.
	UsageAnchorAt *time.Time
}

// ApplyRenewal applies a successful renewal atomically: either apply the pending
// plan change or advance the period, clear payment_failed_at, force status active,
// write the invoice mirror, and mark the webhook claim done. The event meter counts
// from UsageAnchorAt when one is given, written after last_payment_at (whose write
// clears it) in the same transaction.
func (c *Client) ApplyRenewal(ctx context.Context, p RenewalInput) error {
	ctx, cancel := withTimeout(ctx, MediumQueryTimeout)
	defer cancel()
	return c.withTx(ctx, func(tx *sql.Tx) error {
		if p.PendingPlanID != "" {
			// Deferred plan change takes effect now.
			if err := updateOrgSubscriptionTx(ctx, tx, p.OrgID, p.CustomerID, p.SubscriptionID,
				billingstate.StatusActive, p.PendingPlanID, p.PendingInterval, p.PendingLimit, p.NextChargeOn); err != nil {
				return err
			}
			if err := clearPendingPlanChangeTx(ctx, tx, p.OrgID); err != nil {
				return err
			}
			// The scheduled plan change takes effect, and with it the price list (its subscription was created at it).
			if err := setAgreedOfferTx(ctx, tx, p.OrgID, ""); err != nil {
				return err
			}
			if err := updateOrgLastPaymentAtTx(ctx, tx, p.OrgID, p.LastPaymentAt); err != nil {
				return err
			}
		} else {
			// Ordinary renewal: advance the period end and last payment timestamp.
			if err := advanceScheduleTx(ctx, tx, p.OrgID, p.NextChargeOn, p.LastPaymentAt); err != nil {
				return err
			}
			// A renewal on a previously past_due sub returns it to active.
			if err := updateSubscriptionStatusTx(ctx, tx, p.OrgID, billingstate.StatusActive); err != nil {
				return err
			}
			// The pending branch stores the subscription id with the plan; this one only when it was replaced.
			if p.NewSubscription && p.SubscriptionID != "" {
				if _, err := tx.ExecContext(ctx, `
					UPDATE organization_billing SET billing_subscription_id = $2, updated_at = NOW()
					WHERE organization_id = $1`, p.OrgID, p.SubscriptionID); err != nil {
					return fmt.Errorf("apply renewal: store the replacement subscription: %w", err)
				}
			}
		}
		// Both branches wrote last_payment_at above, which cleared the meter's own anchor (migration 326): the meter
		// would count from this payment. When the renewal fell due before it was paid, it counts from there instead.
		if p.UsageAnchorAt != nil {
			if _, err := tx.ExecContext(ctx, `
				UPDATE organization_billing SET usage_anchor_at = $2, updated_at = NOW()
				WHERE organization_id = $1`, p.OrgID, *p.UsageAnchorAt); err != nil {
				return fmt.Errorf("apply renewal: store where the event meter counts from: %w", err)
			}
		}
		if err := clearPaymentFailedAtTx(ctx, tx, p.OrgID); err != nil {
			return err
		}
		if err := updateLastPaymentIDTx(ctx, tx, p.OrgID, p.LastPaymentID); err != nil {
			return err
		}
		if err := upsertInvoiceMirrorInputTx(ctx, tx, p.OrgID, p.Invoice); err != nil {
			return err
		}
		return completeWebhookEventTx(ctx, tx, p.WebhookPaymentID, p.WebhookEventType)
	})
}

// DunningCureInput is a past-due workspace paying its open amount in the card-change checkout. The payment is the
// renewal that failed, paid late, so it books as ApplyRenewal does; MandateID is the payment method it was paid with.
type DunningCureInput struct {
	RenewalInput
	MandateID string
	// SubscriptionReplaced: Mollie had ended the team's subscription, and RenewalInput.SubscriptionID is the new one the
	// cure started (handleDunningCure). A cured team then stores it; a team with nothing to cure keeps its row.
	SubscriptionReplaced bool
	// UsageAnchorAt is where the event meter counts from once the team is cured (usage_anchor_at, migration 326): set
	// when the paid period starts on the failed renewal's day (billing.OpenAmountUsageAnchor, ruling R244). nil: the
	// period is dated from this payment, and the meter follows it, as it follows any payment. Written only for a team
	// that is cured, as last_payment_at is.
	UsageAnchorAt *time.Time
}

// ApplyDunningCure applies a paid open amount atomically, and reports whether the workspace was cured.
//
// Only a workspace still past_due and not cancelling is cured: it returns to active, the renewal it missed is booked as
// ApplyRenewal books one (the pending plan change applied, else the schedule advanced), the event meter counts from
// UsageAnchorAt when one is given, and payment_failed_at is cleared. A workspace the dunning expiry already moved to the
// free plan is never revived (its Mollie subscription is canceled), an active one has nothing open, and one that chose
// to cancel at the period's end is leaving: for each, applied is false and the row's plan, status and cancellation are
// left alone. The payment method, the invoice mirror (the money was captured either way) and the claim are written in
// every case.
func (c *Client) ApplyDunningCure(ctx context.Context, p DunningCureInput) (bool, error) {
	ctx, cancel := withTimeout(ctx, MediumQueryTimeout)
	defer cancel()
	var applied bool
	err := c.withTx(ctx, func(tx *sql.Tx) error {
		res, err := tx.ExecContext(ctx, `
			UPDATE organization_billing
			SET subscription_status = $2, updated_at = NOW()
			WHERE organization_id = $1 AND subscription_status = $3 AND NOT COALESCE(cancel_at_period_end, FALSE)`,
			p.OrgID, billingstate.StatusActive, billingstate.StatusPastDue)
		if err != nil {
			return fmt.Errorf("apply dunning cure: %w", err)
		}
		n, err := res.RowsAffected()
		if err != nil {
			return fmt.Errorf("apply dunning cure: rows affected: %w", err)
		}
		applied = n == 1
		if applied {
			if p.PendingPlanID != "" {
				if err := updateOrgSubscriptionTx(ctx, tx, p.OrgID, p.CustomerID, p.SubscriptionID,
					billingstate.StatusActive, p.PendingPlanID, p.PendingInterval, p.PendingLimit, p.NextChargeOn); err != nil {
					return err
				}
				if err := clearPendingPlanChangeTx(ctx, tx, p.OrgID); err != nil {
					return err
				}
				// As in ApplyRenewal: the scheduled plan change takes effect, and with it the price list.
				if err := setAgreedOfferTx(ctx, tx, p.OrgID, ""); err != nil {
					return err
				}
				if err := updateOrgLastPaymentAtTx(ctx, tx, p.OrgID, p.LastPaymentAt); err != nil {
					return err
				}
			} else {
				if err := advanceScheduleTx(ctx, tx, p.OrgID, p.NextChargeOn, p.LastPaymentAt); err != nil {
					return err
				}
				// The pending branch stores the subscription id with the plan; this one only when it changed.
				if p.SubscriptionReplaced {
					if _, err := tx.ExecContext(ctx, `
						UPDATE organization_billing SET billing_subscription_id = $2, updated_at = NOW()
						WHERE organization_id = $1`, p.OrgID, p.SubscriptionID); err != nil {
						return fmt.Errorf("apply dunning cure: store the replacement subscription: %w", err)
					}
				}
			}
			// Both branches wrote last_payment_at above, which cleared the meter's own anchor: the meter would count
			// from this payment. When the paid period starts on the failed renewal's day, it counts from there too.
			if p.UsageAnchorAt != nil {
				if _, err := tx.ExecContext(ctx, `
					UPDATE organization_billing SET usage_anchor_at = $2, updated_at = NOW()
					WHERE organization_id = $1`, p.OrgID, *p.UsageAnchorAt); err != nil {
					return fmt.Errorf("apply dunning cure: store where the event meter counts from: %w", err)
				}
			}
			if err := clearPaymentFailedAtTx(ctx, tx, p.OrgID); err != nil {
				return err
			}
			if err := updateLastPaymentIDTx(ctx, tx, p.OrgID, p.LastPaymentID); err != nil {
				return err
			}
		}
		if p.MandateID != "" {
			if err := updateBillingMandateIDTx(ctx, tx, p.OrgID, p.MandateID); err != nil {
				return err
			}
		}
		// What the card change's checkout did, for the page the person returns to (migration 331): when the payment
		// booked here is the team's latest payment method update, the plan came back or it did not. A Pay now or one of
		// Pulse's tries is not that payment and writes nothing; a replayed webhook finds the claim done and never gets
		// here.
		outcome := PaymentMethodUpdateNotRestored
		if applied {
			outcome = PaymentMethodUpdateRestored
		}
		if _, err := tx.ExecContext(ctx, `
			UPDATE organization_billing SET payment_method_update_outcome = $3, updated_at = NOW()
			 WHERE organization_id = $1 AND payment_method_update_payment_id = $2`,
			p.OrgID, p.WebhookPaymentID, outcome); err != nil {
			return fmt.Errorf("apply dunning cure: record the card change's outcome: %w", err)
		}
		if err := upsertInvoiceMirrorInputTx(ctx, tx, p.OrgID, p.Invoice); err != nil {
			return err
		}
		return completeWebhookEventTx(ctx, tx, p.WebhookPaymentID, p.WebhookEventType)
	})
	if err != nil {
		return false, err
	}
	return applied, nil
}

// UpgradeInput is the proration-paid upgrade payload (applied from the proration
// webhook, after the new Mollie subscription has been created out-of-band).
type UpgradeInput struct {
	OrgID          string
	CustomerID     string
	SubscriptionID string
	PlanID         string
	Interval       string
	PageviewLimit  int64
	// NextChargeOn is the created subscription's echoed next-charge date.
	NextChargeOn  billingstate.ChargeDate
	LastPaymentID string
	Invoice       InvoiceMirrorInput

	WebhookPaymentID string
	WebhookEventType string
}

// ApplyUpgrade applies a paid upgrade atomically: set the new plan/interval/limit/
// period, clear any pending change, record last payment, write the invoice mirror,
// and mark the webhook claim done.
func (c *Client) ApplyUpgrade(ctx context.Context, p UpgradeInput) error {
	ctx, cancel := withTimeout(ctx, MediumQueryTimeout)
	defer cancel()
	return c.withTx(ctx, func(tx *sql.Tx) error {
		if err := updateOrgSubscriptionTx(ctx, tx, p.OrgID, p.CustomerID, p.SubscriptionID,
			billingstate.StatusActive, p.PlanID, p.Interval, p.PageviewLimit, p.NextChargeOn); err != nil {
			return err
		}
		if err := clearPendingPlanChangeTx(ctx, tx, p.OrgID); err != nil {
			return err
		}
		// A plan change the team makes itself moves it to the price list: the new subscription was created at it.
		if err := setAgreedOfferTx(ctx, tx, p.OrgID, ""); err != nil {
			return err
		}
		if err := updateLastPaymentIDTx(ctx, tx, p.OrgID, p.LastPaymentID); err != nil {
			return err
		}
		if err := upsertInvoiceMirrorInputTx(ctx, tx, p.OrgID, p.Invoice); err != nil {
			return err
		}
		return completeWebhookEventTx(ctx, tx, p.WebhookPaymentID, p.WebhookEventType)
	})
}

// ApplyCancelAtPeriodEnd records an at-period-end cancellation: set the flag,
// stamp when the downgrade takes effect, and clear any pending plan change (P1-1)
// so a queued downgrade cannot fire alongside the cancel. A past-due team's tries
// of its failed renewal end with it (renewalRetryResetSet): a team that is leaving
// is charged nothing more. Entitlements are NOT touched here — the lifecycle
// worker applies free entitlements at effectiveAt.
func (c *Client) ApplyCancelAtPeriodEnd(ctx context.Context, orgID string, effectiveAt time.Time) error {
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()
	return c.withTx(ctx, func(tx *sql.Tx) error {
		const stmt = `
			UPDATE organization_billing
			SET cancel_at_period_end = TRUE,
			    cancel_effective_at = $2,
			    ` + clearPendingChangeSet + renewalRetryResetSet + `
			    updated_at = NOW()
			WHERE organization_id = $1`
		if _, err := tx.ExecContext(ctx, stmt, orgID, effectiveAt); err != nil {
			return fmt.Errorf("apply cancel at period end: %w", err)
		}
		return nil
	})
}

// FreeEntitlements is the plan/limit an org falls back to once its subscription
// ends. Passed in by the caller so the free-tier values live in one place
// (config/plans) rather than being hardcoded in the DB layer.
type FreeEntitlements struct {
	PlanID        string
	PageviewLimit int64
}

// planEndRetentionHoldSet starts the plan-end retention hold (ruling D16, 06-11-2026): the team keeps the
// retention of the plan it leaves for plans.PlanEndRetentionHoldDays, read by siteHeldPlanSQL. Every writer that moves
// a team to the free plan puts it in the SET list of the SAME statement that changes plan_id: there, plan_id on the
// right-hand side is still the row's old value, the plan being left. A row already on the free plan keeps whatever
// hold it has.
var planEndRetentionHoldSet = fmt.Sprintf(`retention_hold_plan_id = CASE WHEN COALESCE(plan_id, '') NOT IN ('', 'free')
			        THEN plan_id ELSE retention_hold_plan_id END,
			    retention_hold_until = CASE WHEN COALESCE(plan_id, '') NOT IN ('', 'free')
			        THEN NOW() + INTERVAL '%d days' ELSE retention_hold_until END,`, plans.PlanEndRetentionHoldDays)

// ApplyImmediateCancel ends a subscription now: status canceled, entitlements set
// to the free tier, and all pending/cancel flags cleared. One tx.
func (c *Client) ApplyImmediateCancel(ctx context.Context, orgID string, free FreeEntitlements) error {
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()
	return c.withTx(ctx, func(tx *sql.Tx) error {
		stmt := `
			UPDATE organization_billing
			SET subscription_status = $2,
			    plan_id = $3,
			    pageview_limit = $4,
			    ` + planEndRetentionHoldSet + `
			    billing_interval = '',
			    cancel_at_period_end = FALSE,
			    cancel_effective_at = NULL,
			    ` + clearPendingChangeSet + renewalRetryResetSet + `
			    agreed_offer_id = NULL,
			    updated_at = NOW()
			WHERE organization_id = $1`
		if _, err := tx.ExecContext(ctx, stmt, orgID, billingstate.StatusCanceled, free.PlanID, free.PageviewLimit); err != nil {
			return fmt.Errorf("apply immediate cancel: %w", err)
		}
		return nil
	})
}

// ApplyDowngradeSchedule records a scheduled downgrade atomically: point
// next_charge_on at the new subscription's first charge date, store the pending
// plan change that the next renewal will apply, and point the billing row at the
// new (future-dated) Mollie subscription. The current plan/entitlements stay
// untouched until the renewal webhook applies the pending change. One tx.
//
// nextChargeOn is the date passed to Mollie when the replacement subscription was
// created, so the stored value and the provider's schedule agree from the first
// instant. The reconciler re-reads it from Mollie on its next pass regardless.
func (c *Client) ApplyDowngradeSchedule(ctx context.Context, orgID string, nextChargeOn billingstate.ChargeDate, pendingPlanID string, pendingLimit int64, pendingInterval, customerID, newSubID string) error {
	ctx, cancel := withTimeout(ctx, MediumQueryTimeout)
	defer cancel()
	return c.withTx(ctx, func(tx *sql.Tx) error {
		if err := updateNextChargeOnTx(ctx, tx, orgID, nextChargeOn); err != nil {
			return err
		}
		if err := setPendingPlanChangeTx(ctx, tx, orgID, pendingPlanID, pendingLimit, pendingInterval); err != nil {
			return err
		}
		return updateBillingIDsTx(ctx, tx, orgID, customerID, newSubID)
	})
}

// ApplyResume reactivates a subscription that was flagged to cancel at period end:
// clear the cancel flags + pending change, set the new Mollie subscription id, and
// force status active. One tx.
func (c *Client) ApplyResume(ctx context.Context, orgID, newSubID string) error {
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()
	return c.withTx(ctx, func(tx *sql.Tx) error {
		stmt := `
			UPDATE organization_billing
			SET cancel_at_period_end = FALSE,
			    cancel_effective_at = NULL,
			    ` + clearPendingChangeSet + renewalRetryResetSet + `
			    billing_subscription_id = $2,
			    ` + newSubscriptionEndsGrantSet("$2", "") + `
			    subscription_status = $3,
			    updated_at = NOW()
			WHERE organization_id = $1`
		if _, err := tx.ExecContext(ctx, stmt, orgID, newSubID, billingstate.StatusActive); err != nil {
			return fmt.Errorf("apply resume: %w", err)
		}
		return nil
	})
}

// ApplyPaymentFailure moves an active subscription to past_due and stamps
// payment_failed_at (set-once), then marks the webhook claim done. Entitlements
// are kept during the dunning grace window. If the sub is not currently active
// (e.g. already past_due), only the set-once timestamp guard applies.
//
// The failed payment is no longer one Mollie holds in progress: when the team's row records it as Mollie's own retry
// of its failed renewal (mollie_retry_payment_id, migration 322), it is forgotten in the same transaction as the claim's
// completion, so the Billing page stops saying a payment is being processed once it has failed, and a redelivery finds
// nothing left to do.
func (c *Client) ApplyPaymentFailure(ctx context.Context, orgID string, at time.Time, webhookPaymentID, webhookEventType string) error {
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()
	return c.withTx(ctx, func(tx *sql.Tx) error {
		if err := setPaymentFailedAtTx(ctx, tx, orgID, at); err != nil {
			return err
		}
		// active → past_due; leave past_due/canceled untouched.
		const stmt = `
			UPDATE organization_billing
			SET subscription_status = $2, updated_at = NOW()
			WHERE organization_id = $1 AND subscription_status = $3`
		if _, err := tx.ExecContext(ctx, stmt, orgID, billingstate.StatusPastDue, billingstate.StatusActive); err != nil {
			return fmt.Errorf("apply payment failure: %w", err)
		}
		if webhookPaymentID != "" {
			if _, err := endMollieRetryPaymentTx(ctx, tx, orgID, webhookPaymentID); err != nil {
				return err
			}
			return completeWebhookEventTx(ctx, tx, webhookPaymentID, webhookEventType)
		}
		return nil
	})
}

// ChargebackInput is the chargeback payload. ChargedBackPaymentID identifies the
// original invoice mirror row whose status is flipped to 'refunded' — its amounts
// are NOT rewritten, so the historical invoice figures stay intact.
type ChargebackInput struct {
	OrgID                string
	Free                 FreeEntitlements
	ChargedBackPaymentID string

	WebhookPaymentID string
	WebhookEventType string
}

// ApplyChargeback handles a chargeback atomically: status canceled, entitlements
// to free, mark the affected invoice mirror refunded (status only — amounts are
// preserved), and complete the webhook claim.
func (c *Client) ApplyChargeback(ctx context.Context, p ChargebackInput) error {
	ctx, cancel := withTimeout(ctx, MediumQueryTimeout)
	defer cancel()
	return c.withTx(ctx, func(tx *sql.Tx) error {
		stmt := `
			UPDATE organization_billing
			SET subscription_status = $2,
			    plan_id = $3,
			    pageview_limit = $4,
			    ` + planEndRetentionHoldSet + `
			    billing_interval = '',
			    cancel_at_period_end = FALSE,
			    cancel_effective_at = NULL,
			    ` + clearPendingChangeSet + renewalRetryResetSet + `
			    agreed_offer_id = NULL,
			    updated_at = NOW()
			WHERE organization_id = $1`
		if _, err := tx.ExecContext(ctx, stmt, p.OrgID, billingstate.StatusCanceled, p.Free.PlanID, p.Free.PageviewLimit); err != nil {
			return fmt.Errorf("apply chargeback: %w", err)
		}
		if p.ChargedBackPaymentID != "" {
			// Status-only update; leave amount columns untouched so the original
			// invoice figures survive. No-op if the invoice was never mirrored.
			if _, err := tx.ExecContext(ctx,
				`UPDATE invoices SET status = 'refunded', updated_at = NOW() WHERE provider_payment_id = $1 AND org_id = $2`,
				p.ChargedBackPaymentID, p.OrgID); err != nil {
				return fmt.Errorf("apply chargeback: mark invoice refunded: %w", err)
			}
		}
		return completeWebhookEventTx(ctx, tx, p.WebhookPaymentID, p.WebhookEventType)
	})
}

// upsertInvoiceMirrorInputTx writes an InvoiceMirrorInput inside an open tx.
func upsertInvoiceMirrorInputTx(ctx context.Context, q dbtx, orgID string, in InvoiceMirrorInput) error {
	if in.ProviderPaymentID == "" {
		return nil
	}
	return upsertInvoiceMirrorTx(ctx, q, orgID, in)
}

// ---------------------------------------------------------------------------
// Lifecycle worker operations
// ---------------------------------------------------------------------------

// FinalizeCanceledSubscriptions applies free entitlements to every org whose
// at-period-end cancellation is now due (cancel_at_period_end AND
// cancel_effective_at <= now). Returns the affected org IDs for notification.
// One statement, RETURNING the rows it changed — inherently idempotent (already
// -canceled rows no longer match cancel_at_period_end = TRUE after the first run).
func (c *Client) FinalizeCanceledSubscriptions(ctx context.Context, now time.Time, free FreeEntitlements) ([]string, error) {
	ctx, cancel := withTimeout(ctx, MediumQueryTimeout)
	defer cancel()

	stmt := `
		UPDATE organization_billing
		SET subscription_status = $2,
		    plan_id = $3,
		    pageview_limit = $4,
			    ` + planEndRetentionHoldSet + `
		    billing_interval = '',
		    cancel_at_period_end = FALSE,
		    cancel_effective_at = NULL,
		    ` + clearPendingChangeSet + renewalRetryResetSet + `
		    agreed_offer_id = NULL,
		    updated_at = NOW()
		WHERE cancel_at_period_end = TRUE
		  AND cancel_effective_at IS NOT NULL
		  AND cancel_effective_at <= $1
		RETURNING organization_id`
	rows, err := c.getDB().QueryContext(ctx, stmt, now, billingstate.StatusCanceled, free.PlanID, free.PageviewLimit)
	if err != nil {
		return nil, fmt.Errorf("finalize canceled subscriptions: %w", err)
	}
	defer rows.Close()
	return scanOrgIDs(rows)
}

// ExpireDunning cancels every subscription stuck in past_due since on/before the
// cutoff (payment_failed_at <= cutoff), applying free entitlements, and ends any
// tries of the failed renewal with it (renewalRetryResetSet). Returns the
// affected org IDs for notification. Idempotent for the same reason as above.
func (c *Client) ExpireDunning(ctx context.Context, cutoff time.Time, free FreeEntitlements) ([]string, error) {
	ctx, cancel := withTimeout(ctx, MediumQueryTimeout)
	defer cancel()

	stmt := `
		UPDATE organization_billing
		SET subscription_status = $2,
		    plan_id = $3,
		    pageview_limit = $4,
			    ` + planEndRetentionHoldSet + `
		    billing_interval = '',
		    cancel_at_period_end = FALSE,
		    cancel_effective_at = NULL,
		    ` + clearPendingChangeSet + renewalRetryResetSet + `
		    agreed_offer_id = NULL,
		    updated_at = NOW()
		WHERE subscription_status = $5
		  AND payment_failed_at IS NOT NULL
		  AND payment_failed_at <= $1
		RETURNING organization_id`
	rows, err := c.getDB().QueryContext(ctx, stmt, cutoff, billingstate.StatusCanceled, free.PlanID, free.PageviewLimit, billingstate.StatusPastDue)
	if err != nil {
		return nil, fmt.Errorf("expire dunning: %w", err)
	}
	defer rows.Close()
	return scanOrgIDs(rows)
}

func scanOrgIDs(rows *sql.Rows) ([]string, error) {
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	return ids, rows.Err()
}

// ---------------------------------------------------------------------------
// Odoo sync job store
// ---------------------------------------------------------------------------

// odooSyncBackoff is the exponential retry schedule; the last entry repeats.
var odooSyncBackoff = []time.Duration{
	1 * time.Minute,
	5 * time.Minute,
	25 * time.Minute,
	2 * time.Hour,
	12 * time.Hour,
	24 * time.Hour,
}

// nextOdooAttemptDelay returns the backoff delay for the given (post-increment)
// attempt count. attempts==1 → first retry delay, clamped to the last step.
func nextOdooAttemptDelay(attempts int) time.Duration {
	idx := attempts - 1
	if idx < 0 {
		idx = 0
	}
	if idx >= len(odooSyncBackoff) {
		idx = len(odooSyncBackoff) - 1
	}
	return odooSyncBackoff[idx]
}

// ListInvoicesDueOdooSync returns up to limit invoice-mirror rows whose Odoo sync
// is pending or failed and whose next-attempt time has arrived, oldest first.
func (c *Client) ListInvoicesDueOdooSync(ctx context.Context, now time.Time, limit int) ([]InvoiceMirror, error) {
	ctx, cancel := withTimeout(ctx, MediumQueryTimeout)
	defer cancel()

	query := `
		SELECT ` + invoiceMirrorColumns + `
		FROM invoices
		WHERE odoo_sync_status IN ('pending', 'failed')
		  AND (odoo_next_attempt_at IS NULL OR odoo_next_attempt_at <= $1)
		ORDER BY odoo_next_attempt_at ASC NULLS FIRST, created_at ASC
		LIMIT $2`
	rows, err := c.getDB().QueryContext(ctx, query, now, limit)
	if err != nil {
		return nil, fmt.Errorf("list invoices due odoo sync: %w", err)
	}
	defer rows.Close()

	var out []InvoiceMirror
	for rows.Next() {
		m, err := scanInvoiceMirror(rows.Scan)
		if err != nil {
			return nil, fmt.Errorf("scan invoice mirror: %w", err)
		}
		out = append(out, m)
	}
	return out, rows.Err()
}

// MarkInvoiceOdooSynced marks an invoice mirror as fully synced to Odoo and
// clears the retry bookkeeping.
func (c *Client) MarkInvoiceOdooSynced(ctx context.Context, invoiceID string) error {
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()
	const stmt = `
		UPDATE invoices
		SET odoo_sync_status = 'synced',
		    odoo_sync_last_error = '',
		    odoo_next_attempt_at = NULL,
		    updated_at = NOW()
		WHERE id = $1`
	if _, err := c.getDB().ExecContext(ctx, stmt, invoiceID); err != nil {
		return fmt.Errorf("mark invoice odoo synced: %w", err)
	}
	return nil
}

// MarkInvoiceOdooSyncFailed records a failed sync attempt: status failed,
// attempts++, error stored, and next-attempt scheduled with exponential backoff
// off the new attempt count.
func (c *Client) MarkInvoiceOdooSyncFailed(ctx context.Context, invoiceID, errMsg string) error {
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()

	// Read-modify-write inside one tx so attempts++ and the backoff computed off
	// it stay consistent under concurrent workers (belt-and-braces; the worker
	// already holds a distributed lock).
	return c.withTx(ctx, func(tx *sql.Tx) error {
		var attempts int
		err := tx.QueryRowContext(ctx,
			`SELECT odoo_sync_attempts FROM invoices WHERE id = $1 FOR UPDATE`, invoiceID).Scan(&attempts)
		if errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("mark invoice odoo sync failed: invoice %s not found", invoiceID)
		}
		if err != nil {
			return fmt.Errorf("mark invoice odoo sync failed: read attempts: %w", err)
		}
		attempts++
		next := time.Now().Add(nextOdooAttemptDelay(attempts))
		const stmt = `
			UPDATE invoices
			SET odoo_sync_status = 'failed',
			    odoo_sync_attempts = $2,
			    odoo_sync_last_error = $3,
			    odoo_next_attempt_at = $4,
			    updated_at = NOW()
			WHERE id = $1`
		if _, err := tx.ExecContext(ctx, stmt, invoiceID, attempts, errMsg, next); err != nil {
			return fmt.Errorf("mark invoice odoo sync failed: %w", err)
		}
		return nil
	})
}

// The invoice-email guard lives in invoice_email_claims.go since migration 161
// (F-A31): the old set-once MarkInvoiceEmailSent became the three-state
// Claim/Complete/Fail/Skip lifecycle so a failed send is retryable instead of
// permanently lost.

// ---------------------------------------------------------------------------
// OSS threshold
// ---------------------------------------------------------------------------

// euMemberStates are the EU-27 ISO-3166 alpha-2 codes used to scope the OSS
// cross-border B2C revenue sum. Belgium (BE) is the domestic state and is
// excluded from the cross-border total by the caller's WHERE clause.
var euMemberStates = []string{
	"AT", "BE", "BG", "HR", "CY", "CZ", "DK", "EE", "FI", "FR", "DE", "GR",
	"HU", "IE", "IT", "LV", "LT", "LU", "MT", "NL", "PL", "PT", "RO", "SK",
	"SI", "ES", "SE",
}

// SumEUB2CCrossBorderRevenue returns the calendar-year sum, in cents, of net
// cross-border EU B2C revenue used to track the €10,000 OSS threshold: invoice
// amounts minus credit notes, for domestic-VAT-scenario rows billed to an in-EU
// country other than Belgium, in the given year.
//
// vat_scenario='domestic' is the flat-BE-VAT path (the deliberate under-threshold
// simplification); once destination rates switch on, those rows carry a different
// scenario and drop out of this sum — which is correct, they are then handled
// under OSS proper.
func (c *Client) SumEUB2CCrossBorderRevenue(ctx context.Context, year int) (int64, error) {
	ctx, cancel := withTimeout(ctx, MediumQueryTimeout)
	defer cancel()

	yearStart := time.Date(year, time.January, 1, 0, 0, 0, 0, time.UTC)
	yearEnd := yearStart.AddDate(1, 0, 0)

	// Invoices add, credit notes subtract; net of the two is the taxable turnover.
	// Credit-note mirror rows are stored with a NEGATIVE amount_cents (both
	// production writers and odoosync.go's JobFromMirror rely on this convention),
	// so a plain SUM already nets them out — no CASE double-negation.
	const q = `
		SELECT COALESCE(SUM(amount_cents), 0)
		FROM invoices
		WHERE vat_scenario = 'domestic'
		  AND billing_country <> 'BE'
		  AND billing_country = ANY($1)
		  AND created_at >= $2
		  AND created_at < $3`
	var cents int64
	if err := c.getDB().QueryRowContext(ctx, q, pq.Array(euMemberStates), yearStart, yearEnd).Scan(&cents); err != nil {
		return 0, fmt.Errorf("sum eu b2c cross-border revenue: %w", err)
	}
	return cents, nil
}

// ApplyProrationFailure clears a failed proration upgrade's pending plan change
// and marks the webhook claim done in ONE transaction. The two statements used
// to run separately in the webhook handler: a crash between them left the
// pending change cleared but the claim still 'processing', so the redelivery's
// 200 registered as `unattributed` and fired the ack-contract's false CRITICAL
// (F-A16). The writes were idempotent; the attribution was not.
//
// endedAmountCents is what the failed last retry asked for: the upgrade's tries are over, so the same transaction records
// the drop for the retries-ended email (upgrade_retries_ended_at and its amount, migration 331); 0 names the amount the
// row kept from an earlier failure. Not for a team that is cancelling or no longer active: its own messages cover it. The record is written before the pending change is cleared, while the upgrade still
// stands on the row: a redelivery that finds no pending upgrade records nothing again.
func (c *Client) ApplyProrationFailure(ctx context.Context, orgID, paymentID, eventType string, endedAmountCents int64) error {
	ctx, cancel := withTimeout(ctx, MediumQueryTimeout)
	defer cancel()
	return c.withTx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `
			UPDATE organization_billing
			   SET upgrade_retries_ended_at = NOW(),
			       upgrade_retries_ended_amount_cents = COALESCE(NULLIF($2::bigint, 0), upgrade_failed_amount_cents),
			       updated_at = NOW()
			 WHERE organization_id = $1
			   AND COALESCE(pending_plan_id, '') <> ''
			   AND subscription_status = $3
			   AND NOT COALESCE(cancel_at_period_end, FALSE)`, orgID, endedAmountCents, billingstate.StatusActive); err != nil {
			return fmt.Errorf("record the upgrade's tries ended: %w", err)
		}
		if err := clearPendingPlanChangeTx(ctx, tx, orgID); err != nil {
			return err
		}
		return completeWebhookEventTx(ctx, tx, paymentID, eventType)
	})
}

// ApplyRefundInMirror books an inbound (dashboard/manual) refund's credit-note
// mirror and marks the webhook claim done in ONE transaction — same F-A16 seam
// as ApplyProrationFailure: mirror-then-complete as two statements made a crash
// between them register the redelivery as `unattributed`.
func (c *Client) ApplyRefundInMirror(ctx context.Context, orgID string, mirror InvoiceMirrorInput, claimPaymentID, eventType string) error {
	ctx, cancel := withTimeout(ctx, MediumQueryTimeout)
	defer cancel()
	return c.withTx(ctx, func(tx *sql.Tx) error {
		if err := upsertInvoiceMirrorInputTx(ctx, tx, orgID, mirror); err != nil {
			return err
		}
		return completeWebhookEventTx(ctx, tx, claimPaymentID, eventType)
	})
}

// ApplyMandateUpdate persists a payment-method update's mandate id and marks the
// webhook claim done in ONE transaction (the same F-A16 seam as the other
// composites — two statements would let a crash between them turn the
// redelivery's 200 into a false `unattributed`).
func (c *Client) ApplyMandateUpdate(ctx context.Context, orgID, mandateID, paymentID, eventType string) error {
	ctx, cancel := withTimeout(ctx, MediumQueryTimeout)
	defer cancel()
	return c.withTx(ctx, func(tx *sql.Tx) error {
		if err := updateBillingMandateIDTx(ctx, tx, orgID, mandateID); err != nil {
			return err
		}
		return completeWebhookEventTx(ctx, tx, paymentID, eventType)
	})
}

// RecordWebhookCreatedSubscription durably notes the Mollie subscription id a
// claimed webhook event just created, BEFORE the local apply (migration 160,
// F-A8). If the apply then fails and a redelivery reclaims the event, the
// reclaimer reads this and cancels the orphan instead of minting another
// subscription — retries converge on exactly one live subscription.
func (c *Client) RecordWebhookCreatedSubscription(ctx context.Context, paymentID, eventType, subscriptionID string) error {
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()
	res, err := c.getDB().ExecContext(ctx, `
		UPDATE billing_webhook_events
		   SET created_subscription_id = $3
		 WHERE payment_id = $1 AND event_type = $2`, paymentID, eventType, subscriptionID)
	if err != nil {
		return fmt.Errorf("record created subscription: %w", err)
	}
	// The claim row always exists at this point (the handler claimed before
	// creating anything at Mollie) — zero rows means the invariant broke.
	if n, err := res.RowsAffected(); err == nil && n == 0 {
		return fmt.Errorf("record created subscription: no claim row for (%s, %s)", paymentID, eventType)
	}
	return nil
}

// GetWebhookCreatedSubscription returns the sub id a previous attempt at this
// event created, "" when none was recorded.
func (c *Client) GetWebhookCreatedSubscription(ctx context.Context, paymentID, eventType string) (string, error) {
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()
	var subID string
	err := c.getDB().QueryRowContext(ctx, `
		SELECT created_subscription_id FROM billing_webhook_events
		 WHERE payment_id = $1 AND event_type = $2`, paymentID, eventType).Scan(&subID)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("get created subscription: %w", err)
	}
	return subID, nil
}

// ApplyInvoiceMirrorOnly books an invoice mirror and completes the claim in one
// tx, changing NOTHING else on the org row. Used when money verifiably moved
// but the paying subscription is not the org's stored one (F-A8/A25/A29): the
// charge is real and must be booked, while schedule/pending-plan state belongs
// to the real subscription and must not be steered by an orphan's charge.
func (c *Client) ApplyInvoiceMirrorOnly(ctx context.Context, orgID string, mirror InvoiceMirrorInput, claimPaymentID, eventType string) error {
	ctx, cancel := withTimeout(ctx, MediumQueryTimeout)
	defer cancel()
	return c.withTx(ctx, func(tx *sql.Tx) error {
		if err := upsertInvoiceMirrorInputTx(ctx, tx, orgID, mirror); err != nil {
			return err
		}
		return completeWebhookEventTx(ctx, tx, claimPaymentID, eventType)
	})
}
