-- * Add partitioned gsc_countries and gsc_devices tables
-- * Follows the same partitioning pattern as migration 066 (gsc_data)

-- ============================================================
-- gsc_countries
-- ============================================================

-- Step 1: Create partitioned parent table
CREATE TABLE gsc_countries (
    id UUID NOT NULL DEFAULT gen_random_uuid(),
    site_id UUID NOT NULL REFERENCES sites(id) ON DELETE CASCADE,
    date DATE NOT NULL,
    country TEXT NOT NULL,
    clicks INT NOT NULL DEFAULT 0,
    impressions INT NOT NULL DEFAULT 0,
    ctr DOUBLE PRECISION NOT NULL DEFAULT 0,
    position DOUBLE PRECISION NOT NULL DEFAULT 0,
    PRIMARY KEY (id, date)
) PARTITION BY RANGE (date);

-- Step 2: Pre-create partitions for 16 months back and 3 months ahead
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
        partition_name := 'gsc_countries_y' || EXTRACT(YEAR FROM partition_date)::INT || 'm' || LPAD(EXTRACT(MONTH FROM partition_date)::TEXT, 2, '0');
        start_date := partition_date;
        end_date := partition_date + INTERVAL '1 month';

        IF NOT EXISTS (
            SELECT 1 FROM pg_class WHERE relname = partition_name
        ) THEN
            EXECUTE format(
                'CREATE TABLE %I PARTITION OF gsc_countries FOR VALUES FROM (%L) TO (%L)',
                partition_name, start_date, end_date
            );
        END IF;
    END LOOP;
END $$;

-- Step 3: Create indexes
CREATE UNIQUE INDEX IF NOT EXISTS idx_gsc_countries_unique ON gsc_countries(site_id, date, country);
CREATE INDEX IF NOT EXISTS idx_gsc_countries_site_date ON gsc_countries(site_id, date);

-- Step 4: Create helper function to create monthly partitions
CREATE OR REPLACE FUNCTION create_monthly_partition_gsc_countries(months_offset INTEGER DEFAULT 1)
RETURNS void AS $$
DECLARE
    partition_date DATE;
    partition_name TEXT;
    start_date DATE;
    end_date DATE;
BEGIN
    partition_date := DATE_TRUNC('month', CURRENT_DATE + (months_offset || ' months')::INTERVAL);
    partition_name := 'gsc_countries_y' || EXTRACT(YEAR FROM partition_date)::INT || 'm' || LPAD(EXTRACT(MONTH FROM partition_date)::TEXT, 2, '0');
    start_date := partition_date;
    end_date := partition_date + INTERVAL '1 month';

    IF NOT EXISTS (
        SELECT 1 FROM pg_class c
        JOIN pg_namespace n ON n.oid = c.relnamespace
        WHERE n.nspname = 'public' AND c.relname = partition_name
    ) THEN
        EXECUTE format(
            'CREATE TABLE %I PARTITION OF gsc_countries FOR VALUES FROM (%L) TO (%L)',
            partition_name, start_date, end_date
        );
    END IF;
END;
$$ LANGUAGE plpgsql;

-- Step 5: Create helper function to drop expired partitions
CREATE OR REPLACE FUNCTION drop_expired_partitions_gsc_countries(retention_months INTEGER)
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
        WHERE p.relname = 'gsc_countries'
        AND c.relname ~ '^gsc_countries_y\d{4}m\d{2}$'
    LOOP
        BEGIN
            partition_year := SUBSTRING(partition_record.partition_name FROM 16 FOR 4)::INTEGER;
            partition_month := SUBSTRING(partition_record.partition_name FROM 21 FOR 2)::INTEGER;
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

-- ============================================================
-- gsc_devices
-- ============================================================

-- Step 1: Create partitioned parent table
CREATE TABLE gsc_devices (
    id UUID NOT NULL DEFAULT gen_random_uuid(),
    site_id UUID NOT NULL REFERENCES sites(id) ON DELETE CASCADE,
    date DATE NOT NULL,
    device TEXT NOT NULL,
    clicks INT NOT NULL DEFAULT 0,
    impressions INT NOT NULL DEFAULT 0,
    ctr DOUBLE PRECISION NOT NULL DEFAULT 0,
    position DOUBLE PRECISION NOT NULL DEFAULT 0,
    PRIMARY KEY (id, date)
) PARTITION BY RANGE (date);

-- Step 2: Pre-create partitions for 16 months back and 3 months ahead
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
        partition_name := 'gsc_devices_y' || EXTRACT(YEAR FROM partition_date)::INT || 'm' || LPAD(EXTRACT(MONTH FROM partition_date)::TEXT, 2, '0');
        start_date := partition_date;
        end_date := partition_date + INTERVAL '1 month';

        IF NOT EXISTS (
            SELECT 1 FROM pg_class WHERE relname = partition_name
        ) THEN
            EXECUTE format(
                'CREATE TABLE %I PARTITION OF gsc_devices FOR VALUES FROM (%L) TO (%L)',
                partition_name, start_date, end_date
            );
        END IF;
    END LOOP;
END $$;

-- Step 3: Create indexes
CREATE UNIQUE INDEX IF NOT EXISTS idx_gsc_devices_unique ON gsc_devices(site_id, date, device);
CREATE INDEX IF NOT EXISTS idx_gsc_devices_site_date ON gsc_devices(site_id, date);

-- Step 4: Create helper function to create monthly partitions
CREATE OR REPLACE FUNCTION create_monthly_partition_gsc_devices(months_offset INTEGER DEFAULT 1)
RETURNS void AS $$
DECLARE
    partition_date DATE;
    partition_name TEXT;
    start_date DATE;
    end_date DATE;
BEGIN
    partition_date := DATE_TRUNC('month', CURRENT_DATE + (months_offset || ' months')::INTERVAL);
    partition_name := 'gsc_devices_y' || EXTRACT(YEAR FROM partition_date)::INT || 'm' || LPAD(EXTRACT(MONTH FROM partition_date)::TEXT, 2, '0');
    start_date := partition_date;
    end_date := partition_date + INTERVAL '1 month';

    IF NOT EXISTS (
        SELECT 1 FROM pg_class c
        JOIN pg_namespace n ON n.oid = c.relnamespace
        WHERE n.nspname = 'public' AND c.relname = partition_name
    ) THEN
        EXECUTE format(
            'CREATE TABLE %I PARTITION OF gsc_devices FOR VALUES FROM (%L) TO (%L)',
            partition_name, start_date, end_date
        );
    END IF;
END;
$$ LANGUAGE plpgsql;

-- Step 5: Create helper function to drop expired partitions
CREATE OR REPLACE FUNCTION drop_expired_partitions_gsc_devices(retention_months INTEGER)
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
        WHERE p.relname = 'gsc_devices'
        AND c.relname ~ '^gsc_devices_y\d{4}m\d{2}$'
    LOOP
        BEGIN
            partition_year := SUBSTRING(partition_record.partition_name FROM 14 FOR 4)::INTEGER;
            partition_month := SUBSTRING(partition_record.partition_name FROM 19 FOR 2)::INTEGER;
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
