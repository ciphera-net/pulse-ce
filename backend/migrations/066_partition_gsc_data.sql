-- * Partition gsc_data table by month for efficient retention management
-- * Follows the same pattern as migration 037 (events partitioning)

-- Step 1: Rename existing table
ALTER TABLE gsc_data RENAME TO gsc_data_old;

-- Step 2: Drop old indexes (they'll be recreated on the new partitioned table)
DROP INDEX IF EXISTS idx_gsc_data_unique;
DROP INDEX IF EXISTS idx_gsc_data_site_date;
DROP INDEX IF EXISTS idx_gsc_data_site_query;

-- Step 3: Create partitioned parent table
CREATE TABLE gsc_data (
    id UUID NOT NULL DEFAULT gen_random_uuid(),
    site_id UUID NOT NULL REFERENCES sites(id) ON DELETE CASCADE,
    date DATE NOT NULL,
    query TEXT NOT NULL,
    page TEXT NOT NULL,
    impressions INT NOT NULL DEFAULT 0,
    clicks INT NOT NULL DEFAULT 0,
    ctr DOUBLE PRECISION NOT NULL DEFAULT 0,
    position DOUBLE PRECISION NOT NULL DEFAULT 0,
    PRIMARY KEY (id, date)
) PARTITION BY RANGE (date);

-- Step 4: Create partitions dynamically based on existing data
DO $$
DECLARE
    month_record RECORD;
    partition_name TEXT;
    start_date DATE;
    end_date DATE;
BEGIN
    FOR month_record IN
        SELECT DISTINCT DATE_TRUNC('month', date) as month_start
        FROM gsc_data_old
        ORDER BY month_start
    LOOP
        partition_name := 'gsc_data_y' || EXTRACT(YEAR FROM month_record.month_start)::INT || 'm' || LPAD(EXTRACT(MONTH FROM month_record.month_start)::TEXT, 2, '0');
        start_date := month_record.month_start;
        end_date := month_record.month_start + INTERVAL '1 month';

        EXECUTE format(
            'CREATE TABLE %I PARTITION OF gsc_data FOR VALUES FROM (%L) TO (%L)',
            partition_name, start_date, end_date
        );
    END LOOP;
END $$;

-- Step 5: Create partitions for 16 months back and 3 months ahead (covers backfill)
DO $$
DECLARE
    i INTEGER;
    partition_date DATE;
    partition_name TEXT;
    start_date DATE;
    end_date DATE;
BEGIN
    FOR i IN -16..3 LOOP
        partition_date := DATE_TRUNC('month', CURRENT_DATE + (i || ' months')::INTERVAL);
        partition_name := 'gsc_data_y' || EXTRACT(YEAR FROM partition_date)::INT || 'm' || LPAD(EXTRACT(MONTH FROM partition_date)::TEXT, 2, '0');
        start_date := partition_date;
        end_date := partition_date + INTERVAL '1 month';

        IF NOT EXISTS (
            SELECT 1 FROM pg_class WHERE relname = partition_name
        ) THEN
            EXECUTE format(
                'CREATE TABLE %I PARTITION OF gsc_data FOR VALUES FROM (%L) TO (%L)',
                partition_name, start_date, end_date
            );
        END IF;
    END LOOP;
END $$;

-- Step 6: Migrate existing data
INSERT INTO gsc_data (id, site_id, date, query, page, impressions, clicks, ctr, position)
SELECT id, site_id, date, query, page, impressions, clicks, ctr, position
FROM gsc_data_old;

-- Step 7: Recreate indexes on the partitioned table
CREATE UNIQUE INDEX IF NOT EXISTS idx_gsc_data_unique ON gsc_data(site_id, date, query, page);
CREATE INDEX IF NOT EXISTS idx_gsc_data_site_date ON gsc_data(site_id, date);
CREATE INDEX IF NOT EXISTS idx_gsc_data_site_query ON gsc_data(site_id, query);

-- Step 8: Drop old table
DROP TABLE gsc_data_old;

-- Step 9: Create helper function to create monthly partitions
CREATE OR REPLACE FUNCTION create_monthly_partition_gsc(months_offset INTEGER DEFAULT 1)
RETURNS void AS $$
DECLARE
    partition_date DATE;
    partition_name TEXT;
    start_date DATE;
    end_date DATE;
BEGIN
    partition_date := DATE_TRUNC('month', CURRENT_DATE + (months_offset || ' months')::INTERVAL);
    partition_name := 'gsc_data_y' || EXTRACT(YEAR FROM partition_date)::INT || 'm' || LPAD(EXTRACT(MONTH FROM partition_date)::TEXT, 2, '0');
    start_date := partition_date;
    end_date := partition_date + INTERVAL '1 month';

    IF NOT EXISTS (
        SELECT 1 FROM pg_class c
        JOIN pg_namespace n ON n.oid = c.relnamespace
        WHERE n.nspname = 'public' AND c.relname = partition_name
    ) THEN
        EXECUTE format(
            'CREATE TABLE %I PARTITION OF gsc_data FOR VALUES FROM (%L) TO (%L)',
            partition_name, start_date, end_date
        );
    END IF;
END;
$$ LANGUAGE plpgsql;

-- Step 10: Create helper function to drop expired partitions
CREATE OR REPLACE FUNCTION drop_expired_partitions_gsc(retention_months INTEGER)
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
        WHERE p.relname = 'gsc_data'
        AND c.relname ~ '^gsc_data_y\d{4}m\d{2}$'
    LOOP
        BEGIN
            partition_year := SUBSTRING(partition_record.partition_name FROM 11 FOR 4)::INTEGER;
            partition_month := SUBSTRING(partition_record.partition_name FROM 16 FOR 2)::INTEGER;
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
