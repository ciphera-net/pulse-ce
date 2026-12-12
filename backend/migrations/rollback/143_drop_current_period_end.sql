-- Rollback for 143 — re-add current_period_end and repopulate it.
--
-- Restores the column's SHAPE and a DERIVABLE value, not its original contents.
-- The pre-142 values were the checkout's frozen time-of-day and are gone; they are
-- not reconstructable from anything that survives, and reconstructing them would be
-- restoring the defect anyway.
--
-- What is repopulated instead is the same boundary the code now uses, expressed in
-- the old column's type: next_charge_on resolved to the START of that day in UTC —
-- the SQL equivalent of billing.ChargeDate.StartOfDayUTC(). Rows with no scheduled
-- charge (grants, free tier, canceled) get NULL, which is what they should always
-- have had.
--
-- 🔴 The `AT TIME ZONE 'UTC'` is load-bearing and must not be simplified to
-- `next_charge_on::timestamptz`: that cast resolves through the SESSION's TimeZone,
-- so the same row would land on a different instant depending on how the connection
-- was configured. That is the daily_stats defect class, and reintroducing it inside
-- a rollback — run under pressure, by definition — is the worst place for it.
--
-- ORDER, if 141 and 143 are both being rolled back: run THIS FILE FIRST, then
-- rollback/141. This one reads next_charge_on, which 141's rollback drops.
--
-- rollback/142 (grant_expires_on) may run at any point among them: it reads nothing
-- these write. But note the asymmetry — 142's FORWARD migration reads the column
-- THIS file drops, which is why 142 is numbered before 143 in the first place.

SET lock_timeout = '5s';

ALTER TABLE organization_billing
    ADD COLUMN IF NOT EXISTS current_period_end TIMESTAMPTZ;

UPDATE organization_billing
SET current_period_end = (next_charge_on::timestamp AT TIME ZONE 'UTC')
WHERE next_charge_on IS NOT NULL;
