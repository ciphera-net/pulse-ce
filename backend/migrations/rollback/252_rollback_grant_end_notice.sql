-- Rollback of 252_grant_end_notice.sql. Only with the binary reverted first: the plan-ending email writes the column
-- and the billing pass reads it. Without it no grant ends on its own, as before 252.
SET lock_timeout = '5s';
ALTER TABLE organization_billing DROP COLUMN IF EXISTS grant_end_notice_for;
