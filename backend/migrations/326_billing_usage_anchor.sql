-- 326_billing_usage_anchor.sql: where the event meter counts from after a past-due team pays its open amount
-- (09-12-2026).
--
-- The meter's window (billing.UsageWindow) is a month rolled forward from an anchor until it contains now. The anchor
-- was always last_payment_at. A paid open amount pays the renewal that failed, and since 09-12-2026 its paid period
-- and the next charge keep that renewal's day (the invoice's period_start; next_charge_on one interval later). It still
-- sets last_payment_at to when the money arrived, up to the dunning window later, and last_payment_at must keep that
-- meaning: the payment webhook drops a failure that happened before it, and Warden shows it as the last payment. So
-- the meter needs its own value for that one case:
--
--   usage_anchor_at  the instant the meter's months roll from while it is not last_payment_at: set by a paid open
--                    amount whose period starts on the failed renewal's day (database.ApplyDunningCure, from
--                    billing.OpenAmountUsageAnchor: when the renewal's failure was recorded if that was on the
--                    renewal's day, else the start of that day). Cleared by every statement that writes
--                    last_payment_at (the next renewal, a first payment, an open amount dated from the payment), so
--                    the meter follows each later payment as before. NULL: the meter counts from last_payment_at.
--
-- Readers: the usage checker, the Billing read's event count, the hard ceiling's refresh and Warden's team usage, all
-- through database.OrganizationBilling.UsageAnchor().
--
-- Nullable with no default, so existing rows need nothing and every team meters exactly as before. No index: nothing
-- lists rows by it.
--
-- LOCK: ADD COLUMN with no default is a catalog change (no rewrite) under ACCESS EXCLUSIVE on a small table, bounded
-- below.
--
-- ROLLBACK: rollback/326_rollback_billing_usage_anchor.sql (the binary reverted first).

SET LOCAL lock_timeout = '5s';

ALTER TABLE organization_billing
  ADD COLUMN IF NOT EXISTS usage_anchor_at TIMESTAMPTZ;
