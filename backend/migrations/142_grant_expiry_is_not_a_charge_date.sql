-- Separate "this manual grant ends" from "Mollie will charge" (decision D2's
-- unfinished half, 16-08-2026).
--
-- ⚠️ NUMBERING. This takes 142 and the `current_period_end` drop moves to 143.
-- Per the 15-08-2026 design's own rule — numbers are claimed by merge order into
-- staging, and whoever merges second renumbers — this merges first. It is not a
-- preference: the backfill below READS current_period_end, the other migration
-- DROPS it, and cmd/migrate applies files in sorted filename order. Numbered the
-- other way round, a fresh database (CI, a new environment) would drop the column
-- and then run a backfill against a column that no longer exists.
--
-- WHY THIS COLUMN EXISTS
--
-- Migration 141 introduced next_charge_on with a documented meaning: "the calendar
-- date Mollie will next charge this subscription, stored verbatim from
-- Subscription.nextPaymentDate", NULL meaning no scheduled charge. It then repointed
-- every consumer at it, including the admin grant path — which has no Mollie
-- subscription and no charge, and was writing the date a GRANT ENDS into the column
-- that says when MONEY MOVES.
--
-- That is one column carrying two incompatible meanings, which is the defect this
-- whole design was written to end. It is not theoretical:
--
--   CountRenewalOverdue (internal/database/billing.go) counts
--     subscription_status='active' AND billing_subscription_id <> ''
--     AND next_charge_on's day ended more than the grace period ago
--   and feeds PulseBillingRenewalOverdue — a CRITICAL page.
--
-- A granted org that an admin re-grants today gets next_charge_on set to the grant's
-- end date. When that date passes, the org pages ops for a renewal that was never
-- going to happen. Measured on production 16-08-2026, the only reason it does not
-- fire is coincidence, and it does not hold for both rows:
--
--   b5b0c685  pioneer  billing_subscription_id = ''                  → excluded by the
--                                                                      <> '' guard
--   2c1f74ec  pioneer  billing_subscription_id = 'BTca68VHolleO197M' → NOT excluded.
--                      A CHARGEBEE-era id from before the Mollie migration; it is
--                      non-empty, so the guard passes it through. Only its NULL
--                      next_charge_on keeps it out today, and a re-grant fills that in.
--
-- After this migration a grant's end date lives in grant_expires_on, the admin path
-- leaves next_charge_on NULL, and no grant can reach the renewal-overdue predicate
-- at all — not because it is filtered out, but because it never writes the column
-- that predicate reads.
--
-- WHY NULL IS A REAL STATE, AGAIN
--
-- NULL means "this entitlement has no end date": every paying subscription, the free
-- tier, and a perpetual grant. It is NOT a sentinel and NOT "unknown". A grant with
-- no expiry is a legitimate, expressible thing — the alternative, an epoch or a
-- far-future date, is the class of value that turns into a surprise page in 2038.
--
-- WHAT THIS MIGRATION DOES NOT DO
--
-- It does not expire anything. Reaching grant_expires_on changes no entitlement and
-- drops nobody to the free tier; the lifecycle worker raises an operator signal and
-- a human decides. Silently downgrading a customer on a date nobody re-read is a
-- worse failure than carrying a grant a week too long, and what the expiry SHOULD do
-- is a commercial decision, not a schema one.
--
-- ADDITIVE AND ROLLOUT-SAFE. Migrations run in the NEW pod's initContainer while the
-- OLD pod still serves (RollingUpdate, maxUnavailable 0). Old pods neither read nor
-- write this column.

SET lock_timeout = '5s';

ALTER TABLE organization_billing
    ADD COLUMN IF NOT EXISTS grant_expires_on DATE;

COMMENT ON COLUMN organization_billing.grant_expires_on IS
    'The calendar date a MANUAL GRANT ends. NULL means no end date — every paying subscription, the free tier, and perpetual grants. Never a charge date: money movement is next_charge_on, and the two are deliberately separate columns so a grant can never reach the renewal-overdue predicate. Written only by the admin grant path; see the 15-08-2026 billing-integrity design and migration 142.';

-- Backfill: the two production pioneer grants carry their end date in
-- current_period_end, which migration 143 drops. They predate the 141 repoint, so
-- they were never re-granted and their next_charge_on is NULL.
--
-- The predicate is deliberately data-driven rather than a list of organization ids,
-- and deliberately narrow: an entitlement that is ACTIVE, has NEVER TAKEN A PAYMENT
-- (last_payment_id = ''), and has NO SCHEDULED CHARGE (next_charge_on IS NULL) is a
-- grant by construction — a subscriber fails the second test the moment their first
-- payment lands. Verified against production 16-08-2026: matches exactly the two
-- pioneer rows and neither of the paying ones.
--
-- No plan_id filter. `pioneer` happens to be the only granted plan today, but the
-- admin form accepts any plan id, and a backfill that hardcodes today's plan names
-- silently skips a grant made on a different one.
UPDATE organization_billing
SET grant_expires_on = (current_period_end AT TIME ZONE 'UTC')::date
WHERE grant_expires_on IS NULL
  AND subscription_status = 'active'
  AND last_payment_id = ''
  AND next_charge_on IS NULL
  AND current_period_end IS NOT NULL;

-- Partial index over the rows the expiry sweep scans. At two grants this is not a
-- performance need; it is here so the predicate that matters is written down once.
CREATE INDEX IF NOT EXISTS idx_organization_billing_grant_expires_on
    ON organization_billing (grant_expires_on)
    WHERE grant_expires_on IS NOT NULL;
