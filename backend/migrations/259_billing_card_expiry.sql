-- 259_billing_card_expiry.sql — the card's expiry, for the email that says it runs out before the next charge (iris
-- migration 049 `billing_card_expiring`, copy round 8 N4; plan an internal note).
--
-- card_expires_on is the last day the card behind billing_mandate_id is valid, from the Mollie mandate's
-- cardExpiryDate, NULL for a mandate that is not a card (or not read yet). card_expiry_checked_at is when the billing
-- pass last read the mandate; it reads each active subscription's mandate at most once a day. Both are cleared
-- whenever the mandate id changes (updateBillingMandateIDTx), so a new card stops the emails at once and is read on
-- the next pass. No card number, brand or holder is stored: the date only.
--
-- LOCK: two nullable columns with no default: ADD COLUMN takes ACCESS EXCLUSIVE on organization_billing for a catalog
-- change only (no rewrite).
--
-- ROLLBACK: rollback/259_rollback_billing_card_expiry.sql (the binary reverted first).

SET lock_timeout = '5s';

ALTER TABLE organization_billing ADD COLUMN IF NOT EXISTS card_expires_on DATE;
ALTER TABLE organization_billing ADD COLUMN IF NOT EXISTS card_expiry_checked_at TIMESTAMPTZ;
