-- Ruled P2 F-A8 (25-08-2026): a first-payment or proration claim that fails
-- AFTER its Mollie subscription was created used to create ANOTHER
-- subscription on every redelivery — nothing durable recorded the failed
-- attempt's sub id, the failed claim is reclaimable by design, and only the
-- LAST orphan was ever named in an alert. N retries = N live recurring
-- charges on one mandate.
--
-- This column is the durable record: the handler writes the created sub id
-- the moment Mollie mints it (before the local apply). A reclaiming
-- redelivery reads it and CANCELS that orphan (tolerating already-gone)
-- before creating a fresh subscription — so retries converge on exactly one
-- live subscription instead of accumulating them.

SET lock_timeout = '5s';

ALTER TABLE billing_webhook_events
  ADD COLUMN IF NOT EXISTS created_subscription_id TEXT NOT NULL DEFAULT '';
