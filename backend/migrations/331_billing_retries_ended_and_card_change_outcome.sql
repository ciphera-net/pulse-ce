-- 331_billing_retries_ended_and_card_change_outcome.sql: when the automatic tries of a failed payment ended, the amount
-- an upgrade's tries were for, and what a card change's checkout did (11-12-2026, an internal note
-- 10-12-2026-billing-four-fixes-design.md, changes 1 and 2).
--
-- A team that was told "We'll try the charge again on ..." heard nothing when the tries ended. The billing pass now
-- sends one email when no automatic try of a failed renewal or of an upgrade charge is left (billing_retries_ended).
-- The tries end in many places (the payment webhook, the billing pass, the reconciler), so each records the moment on
-- the row and one step of the billing pass reads it and produces the email, its dedup key built from it.
--
--   renewal_retries_ended_at            when no automatic try of the team's failed renewal was left: its last try
--                                       failed or the pass stopped the tries (EndRenewalRetries), or Mollie ended the
--                                       subscription after the five days and none of Pulse's tries was left
--                                       (MarkRenewalRetriesOver). Written once per failure, never by
--                                       SkipRenewalRetries (no try was promised), nor for a team cancelling at the
--                                       period's end or a subscription found live (nothing is over for those).
--                                       Reset with the tries by every statement that ends the failure
--                                       (database.renewalRetryResetSet).
--   renewal_retries_ended_notified_at   when the email for that end was produced, so later passes do not produce it
--                                       again (its dedup key would hold it to one anyway). Reset with it.
--   upgrade_failed_amount_cents         the amount of a pending upgrade's last failed charge while its retries run, so
--                                       the email can name it whichever step drops the upgrade. Reset with the
--                                       upgrade's retry state (database.upgradeRetryResetSet).
--   upgrade_retries_ended_at            when a pending upgrade was dropped after its retries (its last retry failed or
--                                       was refused, no retry left, no mandate, the period ended); NULL for a drop
--                                       that tells nobody (a team cancelling or no longer active). Cleared when the
--                                       email is produced, or after 7 days.
--   upgrade_retries_ended_amount_cents  the amount the dropped upgrade's tries were for, written with it.
--   payment_method_update_outcome       what the card change's checkout did when it also paid the open amount:
--                                       'restored' (the plan came back) or 'not_restored' (the money arrived and
--                                       nothing was restored). Written by the cure in its own transaction when the
--                                       payment it books is the team's latest update (payment_method_update_payment_id);
--                                       NULL for a plain card change, and cleared when a new checkout starts
--                                       (RecordPaymentMethodUpdate). GET /api/billing/payment-method-update answers it as
--                                       `outcome`.
--
-- NULL by default, so existing rows need nothing. No index: the billing pass lists the few rows with a marker set by a
-- partial predicate on a small table, as it lists the tries due.
--
-- LOCK: ADD COLUMN with no default is a catalog change (no rewrite) under ACCESS EXCLUSIVE on a small table, bounded
-- below.
--
-- ROLLBACK: rollback/331_rollback_billing_retries_ended_and_card_change_outcome.sql (the binary reverted first: this
-- change's code reads and writes the columns).

SET LOCAL lock_timeout = '5s';

ALTER TABLE organization_billing
  ADD COLUMN IF NOT EXISTS renewal_retries_ended_at TIMESTAMPTZ,
  ADD COLUMN IF NOT EXISTS renewal_retries_ended_notified_at TIMESTAMPTZ,
  ADD COLUMN IF NOT EXISTS upgrade_failed_amount_cents BIGINT,
  ADD COLUMN IF NOT EXISTS upgrade_retries_ended_at TIMESTAMPTZ,
  ADD COLUMN IF NOT EXISTS upgrade_retries_ended_amount_cents BIGINT,
  ADD COLUMN IF NOT EXISTS payment_method_update_outcome TEXT
    CONSTRAINT organization_billing_payment_method_update_outcome_check
    CHECK (payment_method_update_outcome IN ('restored', 'not_restored'));
