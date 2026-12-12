-- * ============================================================================
-- * ROLLBACK: Revert Events Table Partitioning (migration 037)
-- * ============================================================================
-- * USE CASE: Run manually if you need to revert from partitioned events back
-- *           to a single table. This is NOT auto-applied by the migration runner.
-- *
-- * PREREQUISITES:
-- *   - events_old table must still exist (do NOT drop it until you are
-- *     confident the partitioned table is working correctly)
-- *
-- * USAGE:
-- *   psql -d your_database -f migrations/rollback/037_rollback_events_partitioning.sql
-- * ============================================================================

BEGIN;

-- * Step 1: Verify events_old still exists; abort if not
DO $$
BEGIN
    IF NOT EXISTS (
        SELECT 1 FROM information_schema.tables
        WHERE table_name = 'events_old' AND table_schema = 'public'
    ) THEN
        RAISE EXCEPTION 'events_old table does not exist — cannot rollback. '
            'Data must be migrated manually from the partitioned table.';
    END IF;
END;
$$;

-- * Step 2: Drop all partition child tables and the partitioned parent
DO $$
DECLARE
    partition_record RECORD;
BEGIN
    FOR partition_record IN
        SELECT c.relname AS partition_name
        FROM pg_class c
        JOIN pg_inherits i ON i.inhrelid = c.oid
        JOIN pg_class p ON i.inhparent = p.oid
        WHERE p.relname = 'events'
    LOOP
        EXECUTE format('DROP TABLE IF EXISTS %I', partition_record.partition_name);
        RAISE NOTICE 'Dropped partition %', partition_record.partition_name;
    END LOOP;
END;
$$;

DROP TABLE IF EXISTS events;

-- * Step 3: Restore the original table
ALTER TABLE events_old RENAME TO events;

-- * Step 4: Drop the partition management functions
DROP FUNCTION IF EXISTS create_monthly_partition();
DROP FUNCTION IF EXISTS drop_expired_partitions(INTEGER);

-- * Step 5: Recreate original indexes (from migration 001)
CREATE INDEX IF NOT EXISTS idx_events_site_id ON events(site_id);
CREATE INDEX IF NOT EXISTS idx_events_timestamp ON events(timestamp);
CREATE INDEX IF NOT EXISTS idx_events_site_timestamp ON events(site_id, timestamp);
CREATE INDEX IF NOT EXISTS idx_events_session_id ON events(session_id);

COMMIT;

-- * After rollback, remove '037_add_events_table_partitioning.sql' from
-- * the schema_migrations table so it can be re-applied if needed:
-- *   DELETE FROM schema_migrations
-- *   WHERE filename = '037_add_events_table_partitioning.sql';
