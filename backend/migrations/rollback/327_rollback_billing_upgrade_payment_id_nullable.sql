-- Rollback of 327_billing_upgrade_payment_id_nullable.sql: upgrade_payment_id is NOT NULL again. It fails while any row
-- holds NULL, which nothing writes before the second step (check first: SELECT count(*) FROM organization_billing
-- WHERE upgrade_payment_id IS NULL). The code that reads the column NULL-safe needs no rollback: COALESCE of a value
-- that is never NULL is the value. SET NOT NULL reads the whole table once, under ACCESS EXCLUSIVE on a small table.

SET LOCAL lock_timeout = '5s';

ALTER TABLE organization_billing
  ALTER COLUMN upgrade_payment_id SET NOT NULL;
