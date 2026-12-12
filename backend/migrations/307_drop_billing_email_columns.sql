-- 307_drop_billing_email_columns.sql: drop the billing email's three columns, and every address stored in them with
-- them (rulings R138 and R144, 07-12-2026: the billing email is removed fully, and the stored addresses are deleted
-- with no copy). Step 6 of an internal note (at the workspace root).
--
--   organization_billing.billing_email   the address typed at checkout (migration 067). Nothing writes it since
--                                        pulse-backend#1496 (invoices and payment emails go to the team's owner).
--   organization_billing.owner_email     a "cached owner email" (067) that nothing ever wrote.
--   invoices.billing_email               067, NOT NULL dropped by 089. The invoice insert does not write it.
--
-- The change before this one stopped every read and write of the three (billingSelectColumns,
-- ListOrganizationBilling, AnonymizeInvoicesForOrganization, GET /api/billing/subscription) and is deployed BEFORE
-- this migration (code first, then the drop: the #264 order), so no running pod names a column when it goes.
-- TestMigration307NoCodeNamesADroppedColumn keeps it so. No index, constraint, view, trigger, rule or publication in
-- the migrations names any of the three, and no foreign key is touched, so only the two tables themselves are locked.
--
-- LOCK: DROP COLUMN is a catalog change (no table rewrite) under ACCESS EXCLUSIVE on each table, held until the
-- file's transaction commits (cmd/migrate runs each file in one). lock_timeout bounds each wait: if a session holds a
-- lock on either table (a payment webhook's row lock included), the migration gives up after 5 s, its transaction
-- rolls back with nothing dropped, and the init container retries while the old pods serve.
--
-- STORAGE: Postgres does not rewrite a table to drop a column. The addresses leave every query at once; their bytes
-- stay in the rows already on disk until each row is rewritten (a later UPDATE of it, or a VACUUM FULL of the
-- table), and the base backups and WAL archive taken before the drop keep them until they age out.
--
-- ROLLBACK: rollback/307_rollback_drop_billing_email_columns.sql adds the three columns back EMPTY. The addresses
-- cannot come back (R144), and no code reads or writes the columns.

SET LOCAL lock_timeout = '5s';

ALTER TABLE organization_billing
    DROP COLUMN IF EXISTS billing_email,
    DROP COLUMN IF EXISTS owner_email;

ALTER TABLE invoices
    DROP COLUMN IF EXISTS billing_email;
