-- Rollback of 304_organizations_setup_completed_at.sql: drops setup_completed_at. The code that reads and writes it (GET
-- /api/v1/me's teams, POST /api/v1/organizations/:id/complete-setup, the first-payment activation) must be rolled back
-- first or its statements will error. Every team's record of its plan step goes with the column: applying 304 again
-- stamps every team then existing, those that had not passed the step included.

SET LOCAL lock_timeout = '5s';

ALTER TABLE organizations
  DROP COLUMN IF EXISTS setup_completed_at;
