-- Rollback for 256_drop_analyst_and_viewer_roles.sql. THE DELETED ROLES ARE NOT RESTORED, and the API keys it moved to
-- the Member role stay there. Nothing needs them back: no member held either role (the migration refuses otherwise),
-- the moved keys were revoked when it ran in production (its header records the measurement), and the binary before
-- 256 lists, assigns and resolves only the roles that exist. This file only unmarks the migration, which then does
-- nothing if it runs again: the rows it looks for are gone.
--
-- USAGE (manual, never applied by cmd/migrate):
--   psql -d your_database -f migrations/rollback/256_rollback_drop_analyst_and_viewer_roles.sql

DELETE FROM schema_migrations WHERE filename = '256_drop_analyst_and_viewer_roles.sql';
