-- Rollback 199: drop organization_invite_links.
-- Safe: nothing else references it, and the table starts (and, before Phase 5
-- ships, stays) empty by the Q3 ruling — see the migration's header.
SET lock_timeout = '5s';

DROP TABLE IF EXISTS organization_invite_links;
