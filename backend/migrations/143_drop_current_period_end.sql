-- Drop organization_billing.current_period_end (decision D2, contract step).
--
-- 🔴 DO NOT APPLY IN THE SAME RELEASE AS 141. This is the CONTRACT half of an
-- expand/contract pair and it ships ONE RELEASE LATER, on two conditions that are
-- checks somebody performs, not assumptions:
--
-- ⚠️ RENUMBERED 142 → 143 on 16-08-2026, and the number is load-bearing rather than
-- cosmetic. Migration 142 (grant_expiry_is_not_a_charge_date) copies the two pioneer
-- grants' end date OUT of current_period_end before this file destroys it, and
-- cmd/migrate applies files in sorted FILENAME order. Numbered the other way round,
-- a fresh database — CI, or any new environment — would drop the column and then run
-- a backfill against a column that no longer exists. The repo's rule already covers
-- the case: numbers are claimed by merge order into staging, and whoever merges
-- second renumbers. 142 merges first.
--
-- 🔴 The values in this column are NOT purely historical, which the original version
-- of this file did not know. They are the only stored copy of when the two pioneer
-- grants end (2027-04-27). Migration 142 preserves that; without it, this migration
-- silently destroys a live business fact.
--
--   1. A reader grep returns nothing:
--        rg -n --no-ignore --glob '!.worktrees/**' --glob '!vendor/**' \
--           'current_period_end|CurrentPeriodEnd' Pulse/pulse-backend Pulse/pulse-frontend
--      (comments and this file's own history excepted)
--   2. Staging has run a FULL renewal cycle on 141 without the column being read.
--
-- The reason is not ceremony. Migrations run in the NEW pod's initContainer while
-- the OLD pod is still serving (RollingUpdate, maxUnavailable 0). Dropping a column
-- the still-running old code SELECTs turns every billing read into an error for the
-- length of the rollout — and the old code selects it through billingSelectColumns,
-- which backs GetOrganizationBilling, i.e. the webhook path. Applying this next to
-- 141 would break money handling during the deploy that was supposed to fix it.
--
-- WHAT THE COLUMN WAS
--
-- Pulse's own arithmetic: addInterval(checkout_instant, interval), which froze the
-- checkout's TIME-OF-DAY into a timestamp. Mollie schedules on a calendar DATE and
-- discarded that time at the API boundary, so the two clocks disagreed by up to ~24h
-- on every subscription ever created. On 15-08-2026 that gap swallowed a real
-- renewal: stored 23:24, charged 02:50, the webhook compared the two and dropped the
-- charge. Its replacement, next_charge_on, is Mollie's own date stored verbatim.
--
-- The values are left untouched by 141 and remain the audit trail of what was
-- believed until this file runs. After this, that history exists only in the invoice
-- mirrors' period columns and in git.

SET lock_timeout = '5s';

ALTER TABLE organization_billing
    DROP COLUMN IF EXISTS current_period_end;
