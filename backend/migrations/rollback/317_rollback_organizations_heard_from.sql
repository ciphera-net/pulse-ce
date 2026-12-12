-- Rollback of 317_organizations_heard_from.sql: drops heard_from, heard_from_other and heard_from_at with their three
-- CHECKs. The code that reads and writes them (GET /api/v1/me's teams, POST /api/v1/organizations/:id/heard-from, GET
-- /internal/admin/heard-from/weekly) must be rolled back first or its statements will error. Every team's answer goes
-- with the columns: applying 317 again stamps every team then existing not_asked, those that had not answered yet
-- included.

SET LOCAL lock_timeout = '5s';

ALTER TABLE organizations DROP CONSTRAINT IF EXISTS organizations_heard_from_other_check;
ALTER TABLE organizations DROP CONSTRAINT IF EXISTS organizations_heard_from_at_check;
ALTER TABLE organizations DROP CONSTRAINT IF EXISTS organizations_heard_from_check;
ALTER TABLE organizations
  DROP COLUMN IF EXISTS heard_from_at,
  DROP COLUMN IF EXISTS heard_from_other,
  DROP COLUMN IF EXISTS heard_from;
