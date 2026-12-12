-- Rollback of 330_billing_renewal_takeover.sql: the column goes. Revert the binary first: the code of 330 reads and
-- writes renewal_takeover_at. A team taken over keeps its tries; the code before 330 counts their days from the failure
-- again, so a taken-over team's later tries may end before its fifth.

SET LOCAL lock_timeout = '5s';

ALTER TABLE organization_billing
  DROP COLUMN IF EXISTS renewal_takeover_at;
