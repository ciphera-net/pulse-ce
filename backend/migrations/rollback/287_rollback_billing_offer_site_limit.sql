-- Rollback of 287_billing_offer_site_limit.sql. Only with the binary reverted first: making an offer, adding a site and
-- the subscription answer read this column.
--
-- It forgets every site limit an offer carried: a team that accepted one falls back to its plan's limit for new sites
-- (sites it already has stay). Prices, invoices and subscriptions are untouched.
SET lock_timeout = '5s';
ALTER TABLE billing_offers DROP COLUMN IF EXISTS site_limit;
