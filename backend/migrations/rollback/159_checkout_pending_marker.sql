-- Rollback for 159 — drops the checkout-pending marker columns. The code that
-- reads them (CreateCheckoutHandler's duplicate-checkout guard) must be rolled
-- back first or its reads will error.

ALTER TABLE organization_billing
  DROP COLUMN IF EXISTS checkout_pending_payment_id,
  DROP COLUMN IF EXISTS checkout_pending_at;

DELETE FROM schema_migrations WHERE filename = '159_checkout_pending_marker.sql';
