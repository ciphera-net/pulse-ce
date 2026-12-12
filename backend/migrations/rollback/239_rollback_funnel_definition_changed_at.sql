-- * ROLLBACK: Revert migration 239 (funnels.definition_changed_at).
-- * Deploy the code that does not read the column first; then:
-- *   psql -d your_database -f migrations/rollback/239_rollback_funnel_definition_changed_at.sql
SET LOCAL lock_timeout = '5s';
ALTER TABLE funnels DROP COLUMN IF EXISTS definition_changed_at;
