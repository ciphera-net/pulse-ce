-- Rollback of 259_billing_card_expiry.sql. Only with the binary reverted first: the billing pass, the mandate update
-- and the lifecycle feed read or write both columns. A card that expires before the next charge then gets no email.
SET lock_timeout = '5s';
ALTER TABLE organization_billing DROP COLUMN IF EXISTS card_expiry_checked_at;
ALTER TABLE organization_billing DROP COLUMN IF EXISTS card_expires_on;
