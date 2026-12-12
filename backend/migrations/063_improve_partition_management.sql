-- * ============================================================================
-- * MIGRATION: Improve Partition Management Functions
-- * ============================================================================
-- * Changes:
-- *   1. create_monthly_partition() now accepts months_ahead parameter (creates N months ahead)
-- *   2. drop_expired_partitions() now logs warnings instead of silently swallowing errors
-- * ============================================================================

-- * Replace: Create partition N months ahead (was hardcoded to 1)
CREATE OR REPLACE FUNCTION create_monthly_partition(months_ahead INTEGER DEFAULT 1)
RETURNS void AS $$
DECLARE
    partition_date DATE;
    partition_name TEXT;
    start_date DATE;
    end_date DATE;
BEGIN
    partition_date := DATE_TRUNC('month', CURRENT_DATE + (months_ahead || ' months')::INTERVAL);
    partition_name := 'events_y' || EXTRACT(YEAR FROM partition_date) || 'm' || LPAD(EXTRACT(MONTH FROM partition_date)::TEXT, 2, '0');
    start_date := partition_date;
    end_date := partition_date + INTERVAL '1 month';

    IF NOT EXISTS (
        SELECT 1 FROM pg_class c
        JOIN pg_namespace n ON n.oid = c.relnamespace
        WHERE n.nspname = 'public' AND c.relname = partition_name
    ) THEN
        EXECUTE format(
            'CREATE TABLE %I PARTITION OF events FOR VALUES FROM (%L) TO (%L)',
            partition_name, start_date, end_date
        );
    END IF;
END;
$$ LANGUAGE plpgsql;

-- * Replace: Drop expired partitions with proper error logging
CREATE OR REPLACE FUNCTION drop_expired_partitions(retention_months INTEGER)
RETURNS INTEGER AS $$
DECLARE
    partition_record RECORD;
    cutoff_date DATE;
    dropped_count INTEGER := 0;
    partition_year INTEGER;
    partition_month INTEGER;
    partition_date DATE;
BEGIN
    cutoff_date := DATE_TRUNC('month', CURRENT_DATE - INTERVAL '1 month' * retention_months);

    FOR partition_record IN
        SELECT c.relname as partition_name
        FROM pg_class c
        JOIN pg_inherits i ON i.inhrelid = c.oid
        JOIN pg_class p ON i.inhparent = p.oid
        WHERE p.relname = 'events'
        AND c.relname ~ '^events_y\d{4}m\d{2}$'
    LOOP
        BEGIN
            partition_year := SUBSTRING(partition_record.partition_name FROM 10 FOR 4)::INTEGER;
            partition_month := SUBSTRING(partition_record.partition_name FROM 15 FOR 2)::INTEGER;
            partition_date := MAKE_DATE(partition_year, partition_month, 1);

            IF partition_date < cutoff_date THEN
                EXECUTE format('DROP TABLE IF EXISTS %I', partition_record.partition_name);
                dropped_count := dropped_count + 1;
            END IF;
        EXCEPTION WHEN OTHERS THEN
            RAISE WARNING 'Failed to drop partition %: %', partition_record.partition_name, SQLERRM;
        END;
    END LOOP;

    RETURN dropped_count;
END;
$$ LANGUAGE plpgsql;
