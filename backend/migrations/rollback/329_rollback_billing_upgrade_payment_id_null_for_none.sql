-- Rollback of 329_billing_upgrade_payment_id_null_for_none.sql: '' is upgrade_payment_id's "no payment named" again, as
-- migration 301 had it: the CHECK goes, every NULL becomes '', and the column defaults to '' again. It stays nullable,
-- as migration 327 left it (rollback/327_* restores NOT NULL). Revert the binary first: the code of 329 reads the column
-- into a *string and would read a '' as a payment named "". The code of 327 reads NULL and '' alike.

SET LOCAL lock_timeout = '5s';

ALTER TABLE organization_billing
  DROP CONSTRAINT IF EXISTS organization_billing_upgrade_payment_id_not_empty;

UPDATE organization_billing
   SET upgrade_payment_id = ''
 WHERE upgrade_payment_id IS NULL;

ALTER TABLE organization_billing
  ALTER COLUMN upgrade_payment_id SET DEFAULT '';
