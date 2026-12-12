-- Rollback of 307_drop_billing_email_columns.sql: the three columns come back EMPTY, with the type migrations 067 and
-- 089 gave them (TEXT, nullable, no default). The addresses they held were deleted with them and cannot come back
-- (ruling R144: no copy was kept), and no code reads or writes the columns. Bringing the billing email back would be
-- a revert of the code changes, which this file is not.
--
-- USAGE (by hand; cmd/migrate never reads rollback/):
--   psql -1 -d your_database -f migrations/rollback/307_rollback_drop_billing_email_columns.sql
-- (-1 runs the file as one transaction, which SET LOCAL needs.)

SET LOCAL lock_timeout = '5s';

ALTER TABLE organization_billing
    ADD COLUMN IF NOT EXISTS billing_email TEXT,
    ADD COLUMN IF NOT EXISTS owner_email TEXT;

ALTER TABLE invoices
    ADD COLUMN IF NOT EXISTS billing_email TEXT;
