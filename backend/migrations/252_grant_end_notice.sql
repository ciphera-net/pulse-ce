-- 252_grant_end_notice.sql — a grant ends on its own only after its end was announced (plan
-- an internal note, "Phase 5 build order" 1b, ruled 05-11-2026: grants end on
-- their own, at grant_expires_on, as a cancelled subscription does).
--
--   grant_end_notice_for  the grant_expires_on whose "your plan ends" email (billing_plan_ending, reason grant) was
--                         produced. The billing pass moves a grant to the free plan the day after its last day ONLY when
--                         this equals grant_expires_on: an extended or re-dated grant needs its own notice, and a grant
--                         nobody was told about keeps the operator alert (PulseBillingGrantExpired) and is never
--                         downgraded. The code's old reason for never downgrading ("silently dropping a customer to the
--                         free tier on a date nobody re-read") is answered by that email, so the email gates it.
--
-- LOCK: a nullable ADD COLUMN is a catalogue change; organization_billing holds 4 rows in production (06-11-2026).
-- ROLLBACK: rollback/252_rollback_grant_end_notice.sql (the binary reverted first).

SET lock_timeout = '5s';

ALTER TABLE organization_billing ADD COLUMN IF NOT EXISTS grant_end_notice_for DATE;
