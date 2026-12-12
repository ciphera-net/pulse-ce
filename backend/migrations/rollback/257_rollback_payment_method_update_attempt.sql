-- Rollback of 257_payment_method_update_attempt.sql. Only with the binary reverted first: UpdatePaymentMethodHandler
-- writes the columns and GET /api/billing/payment-method-update reads them. Without them the Billing page's return
-- from Mollie has nothing to ask, as before 257. Dropping a column drops its CHECKs with it.
--
-- USAGE (manual, never applied by cmd/migrate):
--   psql -d your_database -f migrations/rollback/257_rollback_payment_method_update_attempt.sql
SET lock_timeout = '5s';
ALTER TABLE organization_billing DROP CONSTRAINT IF EXISTS ck_organization_billing_payment_method_update_pair;
ALTER TABLE organization_billing DROP COLUMN IF EXISTS payment_method_update_payment_id;
ALTER TABLE organization_billing DROP COLUMN IF EXISTS payment_method_update_started_at;
