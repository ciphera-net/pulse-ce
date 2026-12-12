-- * ============================================================================
-- * MIGRATION: Add Time-Series Partitioning to Events Table
-- * ============================================================================
-- * IMPORTANT: Run this entire file as ONE query/script, not separate statements
-- * If your tool splits on semicolons, use the command line instead:
-- *   psql -d your_database -f 037_add_events_table_partitioning.sql
-- * ============================================================================

-- * Step 1: Skip if already partitioned
DO $$
BEGIN
    IF EXISTS (
        SELECT 1 FROM pg_class c
        JOIN pg_namespace n ON n.oid = c.relnamespace
        WHERE n.nspname = 'public' 
        AND c.relname = 'events' 
        AND c.relkind = 'p'
    ) THEN
        RAISE NOTICE 'Events table already partitioned. Skipping.';
        RETURN;
    END IF;

    -- * Rename existing table
    IF EXISTS (SELECT 1 FROM information_schema.tables WHERE table_name = 'events' AND table_type = 'BASE TABLE') THEN
        ALTER TABLE events RENAME TO events_old;
        RAISE NOTICE 'Renamed events to events_old';
    END IF;
END;
$$;

-- * Step 2: Create partitioned table (skip if exists)
CREATE TABLE IF NOT EXISTS events (
    id UUID NOT NULL,
    site_id UUID NOT NULL,
    session_id TEXT NOT NULL,
    event_name TEXT NOT NULL DEFAULT 'pageview',
    path TEXT NOT NULL,
    referrer TEXT,
    user_agent TEXT NOT NULL,
    country TEXT,
    city TEXT,
    region TEXT,
    device_type TEXT NOT NULL,
    screen_resolution TEXT,
    browser TEXT,
    os TEXT,
    timestamp TIMESTAMPTZ NOT NULL,
    created_at TIMESTAMPTZ DEFAULT NOW(),
    lcp DOUBLE PRECISION,
    cls DOUBLE PRECISION,
    inp DOUBLE PRECISION,
    utm_source VARCHAR(255),
    utm_medium VARCHAR(255),
    utm_campaign VARCHAR(255),
    utm_term VARCHAR(255),
    utm_content VARCHAR(255),
    PRIMARY KEY (id, timestamp)
) PARTITION BY RANGE (timestamp);

-- * Step 4: Create partitions for all existing data months (dynamic based on data)
DO $$
DECLARE
    month_record RECORD;
    partition_name TEXT;
    start_date DATE;
    end_date DATE;
BEGIN
    -- * Find all months that have data in the old table
    IF EXISTS (SELECT 1 FROM information_schema.tables WHERE table_name = 'events_old') THEN
        FOR month_record IN 
            SELECT DISTINCT DATE_TRUNC('month', timestamp)::date as month_start
            FROM events_old
            WHERE timestamp IS NOT NULL
            ORDER BY month_start
        LOOP
            -- * Generate partition name (e.g., events_y2025m02)
            partition_name := 'events_y' || EXTRACT(YEAR FROM month_record.month_start) || 'm' || LPAD(EXTRACT(MONTH FROM month_record.month_start)::TEXT, 2, '0');
            start_date := month_record.month_start;
            end_date := month_record.month_start + INTERVAL '1 month';
            
            -- * Create partition if it doesn't exist
            IF NOT EXISTS (
                SELECT 1 FROM pg_class c 
                JOIN pg_namespace n ON n.oid = c.relnamespace 
                WHERE n.nspname = 'public' AND c.relname = partition_name
            ) THEN
                EXECUTE format(
                    'CREATE TABLE %I PARTITION OF events FOR VALUES FROM (%L) TO (%L)',
                    partition_name, start_date, end_date
                );
                RAISE NOTICE 'Created partition % for date range % to %', partition_name, start_date, end_date;
            END IF;
        END LOOP;
        
        RAISE NOTICE 'Dynamic partition creation completed';
    END IF;
END;
$$;

-- * Step 5: Migrate data from old table (only if old table exists)
DO $$
DECLARE
    migrated_count INTEGER;
BEGIN
    IF EXISTS (SELECT 1 FROM information_schema.tables WHERE table_name = 'events_old') THEN
        INSERT INTO events (
            id, site_id, session_id, event_name, path, referrer, user_agent,
            country, city, region, device_type, screen_resolution, browser, os,
            timestamp, created_at, lcp, cls, inp,
            utm_source, utm_medium, utm_campaign, utm_term, utm_content
        )
        SELECT 
            id, site_id, session_id, COALESCE(event_name, 'pageview'), path, referrer, user_agent,
            country, city, region, device_type, screen_resolution, browser, os,
            timestamp, created_at, lcp, cls, inp,
            utm_source, utm_medium, utm_campaign, utm_term, utm_content
        FROM events_old
        WHERE timestamp IS NOT NULL
        ON CONFLICT (id, timestamp) DO NOTHING;
        
        GET DIAGNOSTICS migrated_count = ROW_COUNT;
        RAISE NOTICE 'Data migration completed: % rows migrated', migrated_count;
    END IF;
END;
$$;

-- * Step 6: Create indexes (all IF NOT EXISTS)
CREATE INDEX IF NOT EXISTS idx_events_site_id ON events(site_id);
CREATE INDEX IF NOT EXISTS idx_events_timestamp ON events(timestamp);
CREATE INDEX IF NOT EXISTS idx_events_site_timestamp ON events(site_id, timestamp);
CREATE INDEX IF NOT EXISTS idx_events_session_id ON events(session_id);
CREATE INDEX IF NOT EXISTS idx_events_site_session ON events(site_id, session_id);
CREATE INDEX IF NOT EXISTS idx_events_event_name ON events(event_name);
CREATE INDEX IF NOT EXISTS idx_events_dashboard ON events(site_id, timestamp, session_id, path);

-- * ============================================================================
-- * PARTITION MANAGEMENT FUNCTIONS
-- * These are called by the Go application, not run manually
-- * ============================================================================

-- * Function: Create next month's partition
-- * Called automatically by the partition manager in Go
CREATE OR REPLACE FUNCTION create_monthly_partition()
RETURNS void AS $$
DECLARE
    partition_date DATE;
    partition_name TEXT;
    start_date DATE;
    end_date DATE;
BEGIN
    partition_date := DATE_TRUNC('month', CURRENT_DATE + INTERVAL '1 month');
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

-- * Function: Drop expired partitions based on retention
-- * Called automatically by the retention purger in Go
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
            NULL; -- * Continue on error
        END;
    END LOOP;
    
    RETURN dropped_count;
END;
$$ LANGUAGE plpgsql;

-- * ============================================================================
-- * POST-MIGRATION CHECKLIST (Run these manually to verify)
-- * ============================================================================
-- * 1. Check partitioned table has data:
-- *    SELECT COUNT(*) FROM events;
-- *
-- * 2. List all partitions:
-- *    SELECT tablename FROM pg_tables WHERE tablename LIKE 'events_y%' ORDER BY tablename;
-- *
-- * 3. After verifying everything works, drop old table:
-- *    DROP TABLE IF EXISTS events_old;
-- * ============================================================================
