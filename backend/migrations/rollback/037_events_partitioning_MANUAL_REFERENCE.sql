-- * ============================================================================
-- * MANUAL PARTITIONING MIGRATION - Run each statement individually
-- * ============================================================================
-- * Run these one at a time in your DB Pro tool
-- * If a statement fails, check the error and continue with the next
-- * ============================================================================

-- * STEP 1: Check if already partitioned (run this first)
-- * If this returns 1 row, skip everything - partitioning is already done
SELECT 
    c.relname as table_name,
    c.relkind as table_type
FROM pg_class c
JOIN pg_namespace n ON n.oid = c.relnamespace
WHERE n.nspname = 'public' 
AND c.relname = 'events' 
AND c.relkind = 'p';

-- * STEP 2: Rename existing events table to events_old
-- * Only run if step 1 returned no rows AND events table exists
ALTER TABLE IF EXISTS events RENAME TO events_old;

-- * STEP 3: Create new partitioned events table
-- * This creates the parent table that will hold all partitions
CREATE TABLE events (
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

-- * STEP 4: Create current month partition (February 2025)
-- * Adjust the dates if running in a different month
CREATE TABLE events_y2025m02 PARTITION OF events
    FOR VALUES FROM ('2025-02-01') TO ('2025-03-01');

-- * STEP 5: Create next month partition (March 2025)
CREATE TABLE events_y2025m03 PARTITION OF events
    FOR VALUES FROM ('2025-03-01') TO ('2025-04-01');

-- * STEP 6: Create April 2025 partition
CREATE TABLE events_y2025m04 PARTITION OF events
    FOR VALUES FROM ('2025-04-01') TO ('2025-05-01');

-- * STEP 7: Create May 2025 partition
CREATE TABLE events_y2025m05 PARTITION OF events
    FOR VALUES FROM ('2025-05-01') TO ('2025-06-01');

-- * STEP 8: Migrate data from old table to new partitioned table
-- * This only migrates data from February 2025 onwards (fits in our partitions)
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
WHERE timestamp >= '2025-02-01'
ON CONFLICT (id, timestamp) DO NOTHING;

-- * STEP 9: Create indexes on the partitioned table
CREATE INDEX idx_events_site_id ON events(site_id);
CREATE INDEX idx_events_timestamp ON events(timestamp);
CREATE INDEX idx_events_site_timestamp ON events(site_id, timestamp);
CREATE INDEX idx_events_session_id ON events(session_id);
CREATE INDEX idx_events_site_session ON events(site_id, session_id);
CREATE INDEX idx_events_event_name ON events(event_name);

-- * STEP 10: Create covering index for dashboard queries
CREATE INDEX idx_events_dashboard ON events(site_id, timestamp, session_id, path);

-- * ============================================================================
-- * VERIFICATION - Run these to check everything worked
-- * ============================================================================

-- * Check that partitioned table has data
SELECT COUNT(*) as events_count FROM events;

-- * List all partitions
SELECT tablename 
FROM pg_tables 
WHERE tablename LIKE 'events_y%' 
ORDER BY tablename;

-- * Check the old table still exists (for safety)
SELECT COUNT(*) as old_table_count FROM events_old;

-- * ============================================================================
-- * POST-MIGRATION: Create helper functions for automatic partition management
-- * These are called by the Go application
-- * ============================================================================

-- * Function to create next month's partition (called automatically)
CREATE OR REPLACE FUNCTION create_monthly_partition()
RETURNS void
LANGUAGE plpgsql
AS $$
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
$$;

-- * Function to drop expired partitions (called by retention purger)
CREATE OR REPLACE FUNCTION drop_expired_partitions(retention_months INTEGER)
RETURNS INTEGER
LANGUAGE plpgsql
AS $$
DECLARE
    partition_record RECORD;
    cutoff_date DATE;
    dropped_count INTEGER := 0;
    partition_year INTEGER;
    partition_month INTEGER;
    partition_date_val DATE;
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
            partition_date_val := MAKE_DATE(partition_year, partition_month, 1);
            
            IF partition_date_val < cutoff_date THEN
                EXECUTE format('DROP TABLE IF EXISTS %I', partition_record.partition_name);
                dropped_count := dropped_count + 1;
            END IF;
        EXCEPTION WHEN OTHERS THEN
            NULL;
        END;
    END LOOP;
    
    RETURN dropped_count;
END;
$$;

-- * ============================================================================
-- * AFTER VERIFYING EVERYTHING WORKS, clean up old table:
-- * DROP TABLE IF EXISTS events_old;
-- * ============================================================================
