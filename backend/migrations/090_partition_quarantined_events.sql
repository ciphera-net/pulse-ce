-- * ============================================================================
-- * MIGRATION: Partition quarantined_events Table by Month
-- * ============================================================================
-- * Mirrors the events-table partitioning pattern (migration 037) and the
-- * gsc_data pattern (066). Partition key is quarantined_at — retention and
-- * stats queries filter on this column, so partition pruning applies cleanly.
-- *
-- * Schema changes:
-- *   - PRIMARY KEY (id) -> (id, quarantined_at) (required for RANGE partitioning)
-- *   - All indexes recreated on the partitioned parent (auto-propagate to children)
-- *
-- * After this migration, retention is handled by drop_expired_partitions_quarantine()
-- * called from the partition manager. The cerberus.QuarantinePruner goroutine is
-- * retired in the same PR.
-- *
-- * POST-DEPLOY CLEANUP (manual, after verifying in prod):
-- *   DROP TABLE IF EXISTS quarantined_events_old;
-- * ============================================================================

-- * Step 1: Idempotency guard — rename heap + its indexes only on first run.
-- * On re-run this block is a no-op because the parent is already partitioned.
DO $$
BEGIN
    IF EXISTS (
        SELECT 1 FROM pg_class c
        JOIN pg_namespace n ON n.oid = c.relnamespace
        WHERE n.nspname = 'public'
          AND c.relname = 'quarantined_events'
          AND c.relkind = 'p'
    ) THEN
        RAISE NOTICE 'quarantined_events already partitioned, skipping rename';
        RETURN;
    END IF;

    -- * Rename heap to _old
    IF EXISTS (
        SELECT 1 FROM information_schema.tables
        WHERE table_name = 'quarantined_events' AND table_type = 'BASE TABLE'
    ) THEN
        ALTER TABLE quarantined_events RENAME TO quarantined_events_old;
        RAISE NOTICE 'renamed quarantined_events -> quarantined_events_old';

        -- * Rename indexes off the canonical names so we can recreate them on the partitioned parent
        IF EXISTS (SELECT 1 FROM pg_indexes WHERE indexname = 'idx_quarantine_site_time') THEN
            ALTER INDEX idx_quarantine_site_time RENAME TO idx_quarantine_site_time_old;
        END IF;
        IF EXISTS (SELECT 1 FROM pg_indexes WHERE indexname = 'idx_quarantine_reason') THEN
            ALTER INDEX idx_quarantine_reason RENAME TO idx_quarantine_reason_old;
        END IF;
        IF EXISTS (SELECT 1 FROM pg_indexes WHERE indexname = 'idx_quarantine_session') THEN
            ALTER INDEX idx_quarantine_session RENAME TO idx_quarantine_session_old;
        END IF;
    END IF;
END $$;

-- * Step 3: Create partitioned parent
CREATE TABLE IF NOT EXISTS quarantined_events (
    id                  UUID NOT NULL,
    site_id             UUID NOT NULL REFERENCES sites(id) ON DELETE CASCADE,
    session_id          TEXT NOT NULL,
    event_name          TEXT NOT NULL,
    path                TEXT NOT NULL,
    referrer            TEXT,
    raw_referrer        TEXT,
    country             TEXT,
    city                TEXT,
    region              TEXT,
    language            TEXT,
    timezone            TEXT,
    device_type         TEXT,
    screen_resolution   TEXT,
    browser             TEXT,
    os                  TEXT,
    timestamp           TIMESTAMPTZ NOT NULL,
    created_at          TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    duration            DOUBLE PRECISION,
    visible_duration    DOUBLE PRECISION,
    scroll_depth        SMALLINT,
    utm_source          TEXT,
    utm_medium          TEXT,
    utm_campaign        TEXT,
    utm_term            TEXT,
    utm_content         TEXT,
    properties          JSONB NOT NULL DEFAULT '{}',
    detection_reason    TEXT NOT NULL,
    detection_method    TEXT NOT NULL,
    confidence_score    DOUBLE PRECISION NOT NULL,
    detection_metadata  JSONB NOT NULL DEFAULT '{}',
    raw_ua              TEXT,
    quarantined_at      TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    PRIMARY KEY (id, quarantined_at)
) PARTITION BY RANGE (quarantined_at);

-- * Step 4: Dynamic backfill — create a partition for each month present in _old,
-- * plus the current month and the next three months (so ingestion has headroom
-- * even before the partition manager's first tick).
DO $$
DECLARE
    m RECORD;
    pname TEXT;
    s DATE;
    e DATE;
    i INTEGER;
    month_date DATE;
BEGIN
    -- Partitions derived from existing data
    IF EXISTS (
        SELECT 1 FROM information_schema.tables
        WHERE table_name = 'quarantined_events_old'
    ) THEN
        FOR m IN
            SELECT DISTINCT DATE_TRUNC('month', quarantined_at)::date AS ms
            FROM quarantined_events_old
            WHERE quarantined_at IS NOT NULL
            ORDER BY ms
        LOOP
            pname := 'quarantined_events_y' || EXTRACT(YEAR FROM m.ms)
                  || 'm' || LPAD(EXTRACT(MONTH FROM m.ms)::TEXT, 2, '0');
            s := m.ms;
            e := m.ms + INTERVAL '1 month';
            IF NOT EXISTS (
                SELECT 1 FROM pg_class c
                JOIN pg_namespace n ON n.oid = c.relnamespace
                WHERE n.nspname = 'public' AND c.relname = pname
            ) THEN
                EXECUTE format(
                    'CREATE TABLE %I PARTITION OF quarantined_events FOR VALUES FROM (%L) TO (%L)',
                    pname, s, e
                );
                RAISE NOTICE 'created backfill partition % (% to %)', pname, s, e;
            END IF;
        END LOOP;
    END IF;

    -- Always ensure current + next 3 months exist (partition manager will keep it rolling)
    FOR i IN 0..3 LOOP
        month_date := DATE_TRUNC('month', CURRENT_DATE + (i || ' months')::INTERVAL)::date;
        pname := 'quarantined_events_y' || EXTRACT(YEAR FROM month_date)
              || 'm' || LPAD(EXTRACT(MONTH FROM month_date)::TEXT, 2, '0');
        s := month_date;
        e := month_date + INTERVAL '1 month';
        IF NOT EXISTS (
            SELECT 1 FROM pg_class c
            JOIN pg_namespace n ON n.oid = c.relnamespace
            WHERE n.nspname = 'public' AND c.relname = pname
        ) THEN
            EXECUTE format(
                'CREATE TABLE %I PARTITION OF quarantined_events FOR VALUES FROM (%L) TO (%L)',
                pname, s, e
            );
            RAISE NOTICE 'created forward partition % (% to %)', pname, s, e;
        END IF;
    END LOOP;
END $$;

-- * Step 5: Copy data from _old (idempotent — ON CONFLICT handles re-runs)
DO $$
DECLARE
    migrated_count INTEGER;
BEGIN
    IF EXISTS (
        SELECT 1 FROM information_schema.tables
        WHERE table_name = 'quarantined_events_old'
    ) THEN
        INSERT INTO quarantined_events (
            id, site_id, session_id, event_name, path, referrer, raw_referrer,
            country, city, region, language, timezone, device_type, screen_resolution, browser, os,
            timestamp, created_at, duration, visible_duration, scroll_depth,
            utm_source, utm_medium, utm_campaign, utm_term, utm_content,
            properties, detection_reason, detection_method, confidence_score,
            detection_metadata, raw_ua, quarantined_at
        )
        SELECT
            id, site_id, session_id, event_name, path, referrer, raw_referrer,
            country, city, region, language, timezone, device_type, screen_resolution, browser, os,
            timestamp, created_at, duration, visible_duration, scroll_depth,
            utm_source, utm_medium, utm_campaign, utm_term, utm_content,
            properties, detection_reason, detection_method, confidence_score,
            detection_metadata, raw_ua, quarantined_at
        FROM quarantined_events_old
        WHERE quarantined_at IS NOT NULL
        ON CONFLICT (id, quarantined_at) DO NOTHING;

        GET DIAGNOSTICS migrated_count = ROW_COUNT;
        RAISE NOTICE 'migrated % rows from quarantined_events_old', migrated_count;
    END IF;
END $$;

-- * Step 6: Recreate indexes on partitioned parent (propagates to all children, PG 11+)
CREATE INDEX IF NOT EXISTS idx_quarantine_site_time
    ON quarantined_events (site_id, quarantined_at DESC);

CREATE INDEX IF NOT EXISTS idx_quarantine_reason
    ON quarantined_events (detection_reason, quarantined_at DESC);

CREATE INDEX IF NOT EXISTS idx_quarantine_session
    ON quarantined_events (site_id, session_id);

-- * ============================================================================
-- * PARTITION MANAGEMENT FUNCTIONS
-- * Called by internal/partition/partition_manager.go — not run manually.
-- * Mirror the signatures of create_monthly_partition / drop_expired_partitions.
-- * ============================================================================

CREATE OR REPLACE FUNCTION create_monthly_partition_quarantine(months_ahead INTEGER DEFAULT 1)
RETURNS void AS $$
DECLARE
    partition_date DATE;
    partition_name TEXT;
    start_date DATE;
    end_date DATE;
BEGIN
    partition_date := DATE_TRUNC('month', CURRENT_DATE + (months_ahead || ' months')::INTERVAL);
    partition_name := 'quarantined_events_y' || EXTRACT(YEAR FROM partition_date)
                   || 'm' || LPAD(EXTRACT(MONTH FROM partition_date)::TEXT, 2, '0');
    start_date := partition_date;
    end_date := partition_date + INTERVAL '1 month';

    IF NOT EXISTS (
        SELECT 1 FROM pg_class c
        JOIN pg_namespace n ON n.oid = c.relnamespace
        WHERE n.nspname = 'public' AND c.relname = partition_name
    ) THEN
        EXECUTE format(
            'CREATE TABLE %I PARTITION OF quarantined_events FOR VALUES FROM (%L) TO (%L)',
            partition_name, start_date, end_date
        );
    END IF;
END;
$$ LANGUAGE plpgsql;

CREATE OR REPLACE FUNCTION drop_expired_partitions_quarantine(retention_months INTEGER)
RETURNS INTEGER AS $$
DECLARE
    partition_record RECORD;
    cutoff_date DATE;
    dropped_count INTEGER := 0;
    partition_year INTEGER;
    partition_month INTEGER;
    partition_date DATE;
    -- 'quarantined_events_y' = 20 chars → year starts at 21 (SUBSTRING is 1-indexed), month at 26
    year_offset CONSTANT INTEGER := 21;
    month_offset CONSTANT INTEGER := 26;
BEGIN
    cutoff_date := DATE_TRUNC('month', CURRENT_DATE - INTERVAL '1 month' * retention_months);

    FOR partition_record IN
        SELECT c.relname AS partition_name
        FROM pg_class c
        JOIN pg_inherits i ON i.inhrelid = c.oid
        JOIN pg_class p ON i.inhparent = p.oid
        WHERE p.relname = 'quarantined_events'
          AND c.relname ~ '^quarantined_events_y\d{4}m\d{2}$'
    LOOP
        BEGIN
            partition_year  := SUBSTRING(partition_record.partition_name FROM year_offset  FOR 4)::INTEGER;
            partition_month := SUBSTRING(partition_record.partition_name FROM month_offset FOR 2)::INTEGER;
            partition_date  := MAKE_DATE(partition_year, partition_month, 1);

            IF partition_date < cutoff_date THEN
                EXECUTE format('DROP TABLE IF EXISTS %I', partition_record.partition_name);
                dropped_count := dropped_count + 1;
            END IF;
        EXCEPTION WHEN OTHERS THEN
            RAISE WARNING 'failed to drop quarantine partition %: %',
                partition_record.partition_name, SQLERRM;
        END;
    END LOOP;

    RETURN dropped_count;
END;
$$ LANGUAGE plpgsql;

-- * ============================================================================
-- * POST-MIGRATION VERIFICATION
-- *   SELECT COUNT(*) FROM quarantined_events;
-- *   SELECT tablename FROM pg_tables
-- *     WHERE tablename LIKE 'quarantined_events_y%' ORDER BY tablename;
-- *
-- * POST-DEPLOY CLEANUP (after ~1 week of clean operation):
-- *   DROP TABLE IF EXISTS quarantined_events_old;
-- * ============================================================================
