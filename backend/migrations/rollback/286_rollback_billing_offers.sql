-- Rollback of 286_billing_offers.sql. Only with the binary reverted first: checkout, the payment webhook, the resume
-- path and the billing page read these columns.
--
-- It forgets every offer and which subscriptions were created at an agreed price. A subscription already created at an
-- agreed price keeps charging that amount at Mollie (the amount lives on the Mollie subscription, not here); only
-- Pulse's knowledge of it goes, so a resume after this rollback re-creates the subscription at the list price. Invoices
-- already booked keep their totals; a retried Odoo sync of an unsynced two-line invoice would draw one line.
SET lock_timeout = '5s';
ALTER TABLE invoices DROP COLUMN IF EXISTS discount_net_cents;
ALTER TABLE organization_billing DROP COLUMN IF EXISTS agreed_offer_id;
DROP TABLE IF EXISTS billing_offers;
