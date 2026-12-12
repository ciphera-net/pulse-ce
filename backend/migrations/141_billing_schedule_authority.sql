-- Billing schedule authority: store Mollie's answer, stop computing our own
-- (decision D2, 15-08-2026).
--
-- ⚠️ NUMBERING. The 15-08-2026 design claims 140 for this migration, written when
-- 139 was the newest file. It is not: 140_performance_rename.sql merged to staging
-- and reached PRODUCTION at 2026-08-15 15:15 UTC, hours before this was written.
-- Per that design's own rule — numbers are claimed by merge order into staging, not
-- by issue filing, and whoever merges second renumbers — this takes 141 and the
-- `current_period_end` drop takes 142.
--
-- WHY THIS COLUMN EXISTS
--
-- Pulse computed the billing schedule itself: `periodEnd := addInterval(now, ...)`,
-- which froze the checkout's TIME-OF-DAY into an instant. Mollie schedules on a
-- calendar DATE — its own wire type says so, CreateSubscription.StartDate is a
-- *ShortDate that marshals "2006-01-02" — so the time-of-day was discarded at the
-- API boundary on every subscription we have ever created. The two clocks therefore
-- disagreed by up to ~24h by construction.
--
-- Measured consequence, 15-08-2026: org e587c05e stored
-- current_period_end = 2026-08-15 23:24:01. Mollie charged on 15-08 at 02:50. The
-- renewal webhook compared time.Now() against the stored instant, decided the period
-- had not ended, returned 200, and the charge was discarded — money captured, no
-- invoice, Odoo never told, no customer email. The same column rendered as
-- "RENEWS Sun, 16/08/2026" on the customer's own billing page, because a stored
-- instant read through a local-day formatter is a different date per viewer.
--
-- WHY `DATE` AND NOT `TIMESTAMPTZ`
--
-- Two reasons, and the second is the stronger one:
--   1. It preserves the AUTHORITY'S granularity. Mollie states a date; storing a
--      timestamp would require inventing a time-of-day, which is the defect.
--   2. It makes the display defect UNREPRESENTABLE. A value with no time-of-day
--      cannot render on the wrong day, in any timezone, ever. Resolution to an
--      instant now requires naming which instant you mean, and both functions that
--      can do it live in internal/billing/period.go and nowhere else.
--
-- WHY NULL IS A REAL STATE
--
-- NULL means "no scheduled charge" and is guarded explicitly by every consumer:
-- grants (the two pioneer rows, billing_subscription_id = ''), the free tier, and
-- canceled subscriptions all legitimately have no next charge. It is NOT a sentinel
-- epoch, and it is NOT "unknown" — a subscription whose schedule we have not read
-- yet is corrected on the reconciler's next pass.
--
-- ADDITIVE AND ROLLOUT-SAFE. Migrations run in the NEW pod's initContainer while the
-- OLD pod still serves (RollingUpdate, maxUnavailable 0). Old pods neither read nor
-- write this column, so they are unaffected for the length of the rollout.
--
-- `current_period_end` IS DELIBERATELY LEFT IN PLACE and keeps its current values as
-- the audit trail. It stops being WRITTEN in the same release that adds this column;
-- it is dropped one release later by 143, expand/contract, once a reader grep comes
-- back empty and staging has run a full renewal cycle without it.

SET lock_timeout = '5s';

ALTER TABLE organization_billing
    ADD COLUMN IF NOT EXISTS next_charge_on DATE;

COMMENT ON COLUMN organization_billing.next_charge_on IS
    'The calendar date Mollie will next charge this subscription, stored verbatim from Subscription.nextPaymentDate. NULL means no scheduled charge (grant, free tier, or canceled) — never a sentinel. Pulse does not compute this value; see internal/billing/period.go and the 15-08-2026 billing-integrity design.';

-- Partial index over the rows the renewal-overdue check and the reconciler scan:
-- live subscriptions with a schedule. At four billing rows this is not a
-- performance need — it is here so the predicate that matters is written down
-- once, and so the scan does not degrade as customers arrive.
CREATE INDEX IF NOT EXISTS idx_organization_billing_next_charge_on
    ON organization_billing (next_charge_on)
    WHERE next_charge_on IS NOT NULL AND billing_subscription_id <> '';
