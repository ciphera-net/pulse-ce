-- 299_billing_checkout_failed_at.sql: when the payment of a team's open checkout failed (06-12-2026).
--
-- A first payment that fails, expires or is cancelled at Mollie changes nothing on the team (the webhook acknowledges
-- it and moves on), so the page a person returns to after paying could only wait out its confirmation window and then
-- say "We couldn't confirm your payment" (billing audit 06-12-2026, fault 9; ruling R103). This column is that
-- outcome: set by the payment webhook when the payment that ended is the one the checkout marker names (migration 159),
-- in the same statement that clears the marker; cleared when the next checkout sets the marker, and when the marker is
-- cleared for any other reason. NULL is "no failed checkout to report".
--
-- LOCK: ADD COLUMN of a nullable column with no default is a catalog change (no rewrite) under ACCESS EXCLUSIVE on a
-- small table, bounded below.
--
-- ROLLBACK: rollback/299_rollback_billing_checkout_failed_at.sql (the binary reverted first).

SET LOCAL lock_timeout = '5s';

ALTER TABLE organization_billing
  ADD COLUMN IF NOT EXISTS checkout_failed_at TIMESTAMPTZ;
