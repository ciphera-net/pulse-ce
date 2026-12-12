-- Rollback of 331_billing_retries_ended_and_card_change_outcome.sql: the six columns go. Revert the binary first: the
-- code of 331 reads and writes them. A retries-ended email not produced yet is then never sent, and the Billing page's
-- return after a card change reads `state` alone again.

SET LOCAL lock_timeout = '5s';

ALTER TABLE organization_billing
  DROP COLUMN IF EXISTS payment_method_update_outcome,
  DROP COLUMN IF EXISTS upgrade_retries_ended_amount_cents,
  DROP COLUMN IF EXISTS upgrade_retries_ended_at,
  DROP COLUMN IF EXISTS upgrade_failed_amount_cents,
  DROP COLUMN IF EXISTS renewal_retries_ended_notified_at,
  DROP COLUMN IF EXISTS renewal_retries_ended_at;
