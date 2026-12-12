-- * Search Console, the finer cut (the Search page's rebuild, 04-12-2026).
-- *
-- * Two tables beside gsc_data, gsc_countries, gsc_devices and gsc_daily, which stay as they are for today's page:
-- *   gsc_totals: one row per day, country and device, for each kind of result Google reports (web, image, video, news,
-- *               discover). No keyword in the request, so nothing anonymized is dropped: these are exact totals, and a
-- *               country's or a device's own figures come from here.
-- *   gsc_rows:   one row per day, keyword, page, country and device, for each kind of result. Google leaves out the
-- *               keywords it anonymizes whenever the keyword is asked for, so these sum to less than gsc_totals; the
-- *               lists, and every figure under a keyword or a page filter, read them so a page shows one count.
-- *               Discover reports no keyword: its rows carry an empty one.
-- * Countries are Google's ISO 3166-1 alpha-3 codes, devices Google's words (DESKTOP, MOBILE, TABLET), as Google sends
-- * them. `path` is the page's path and query string, for the page filter; `page` (the full address) is the key.
-- * Partitioned by month on `date` like the other Search tables (16 months back, 3 ahead; the partition manager keeps
-- * them), and written in batches.
-- *
-- * gsc_connections.gsc_fine_filled_from: the oldest day from which the two tables are complete for the connection. The
-- * sync fills them newest first, a few months a pass (a whole first backfill in one pass would outlast the sync's
-- * 30-minute lock, which is not renewed), and moves this back after each pass that saved every row. NULL: nothing yet.
-- * The window is complete when this reaches the plan's backfill start; a plan with a longer window fills further back.

-- The foreign keys lock `sites` and the column locks `gsc_connections` briefly: bounded, as every migration since 214,
-- so a busy table makes this fail and retry rather than queue every query behind it.
SET lock_timeout = '5s';

CREATE TABLE gsc_totals (
    site_id UUID NOT NULL REFERENCES sites(id) ON DELETE CASCADE,
    search_type TEXT NOT NULL,
    date DATE NOT NULL,
    country TEXT NOT NULL,
    device TEXT NOT NULL,
    clicks INT NOT NULL DEFAULT 0,
    impressions INT NOT NULL DEFAULT 0,
    position DOUBLE PRECISION NOT NULL DEFAULT 0,
    PRIMARY KEY (site_id, search_type, date, country, device)
) PARTITION BY RANGE (date);

CREATE TABLE gsc_rows (
    site_id UUID NOT NULL REFERENCES sites(id) ON DELETE CASCADE,
    search_type TEXT NOT NULL,
    date DATE NOT NULL,
    query TEXT NOT NULL,
    page TEXT NOT NULL,
    path TEXT NOT NULL,
    country TEXT NOT NULL,
    device TEXT NOT NULL,
    clicks INT NOT NULL DEFAULT 0,
    impressions INT NOT NULL DEFAULT 0,
    position DOUBLE PRECISION NOT NULL DEFAULT 0,
    PRIMARY KEY (site_id, search_type, date, query, page, country, device)
) PARTITION BY RANGE (date);

-- The reads narrow by site, kind and dates first, then by a keyword or a page.
CREATE INDEX idx_gsc_rows_site_type_path ON gsc_rows (site_id, search_type, path);
CREATE INDEX idx_gsc_rows_site_type_query ON gsc_rows (site_id, search_type, query);

-- * One function each to create a month's partition and to drop the expired ones, as for the other Search tables.
CREATE OR REPLACE FUNCTION create_monthly_partition_gsc_totals(months_offset INTEGER DEFAULT 1)
RETURNS void AS $$
DECLARE
    partition_date DATE;
    partition_name TEXT;
BEGIN
    partition_date := DATE_TRUNC('month', CURRENT_DATE + (months_offset || ' months')::INTERVAL);
    partition_name := 'gsc_totals_y' || EXTRACT(YEAR FROM partition_date)::INT || 'm' || LPAD(EXTRACT(MONTH FROM partition_date)::TEXT, 2, '0');
    IF NOT EXISTS (
        SELECT 1 FROM pg_class c JOIN pg_namespace n ON n.oid = c.relnamespace
        WHERE n.nspname = 'public' AND c.relname = partition_name
    ) THEN
        EXECUTE format('CREATE TABLE %I PARTITION OF gsc_totals FOR VALUES FROM (%L) TO (%L)',
            partition_name, partition_date, partition_date + INTERVAL '1 month');
    END IF;
END;
$$ LANGUAGE plpgsql SECURITY DEFINER SET search_path = public, pg_temp;

CREATE OR REPLACE FUNCTION create_monthly_partition_gsc_rows(months_offset INTEGER DEFAULT 1)
RETURNS void AS $$
DECLARE
    partition_date DATE;
    partition_name TEXT;
BEGIN
    partition_date := DATE_TRUNC('month', CURRENT_DATE + (months_offset || ' months')::INTERVAL);
    partition_name := 'gsc_rows_y' || EXTRACT(YEAR FROM partition_date)::INT || 'm' || LPAD(EXTRACT(MONTH FROM partition_date)::TEXT, 2, '0');
    IF NOT EXISTS (
        SELECT 1 FROM pg_class c JOIN pg_namespace n ON n.oid = c.relnamespace
        WHERE n.nspname = 'public' AND c.relname = partition_name
    ) THEN
        EXECUTE format('CREATE TABLE %I PARTITION OF gsc_rows FOR VALUES FROM (%L) TO (%L)',
            partition_name, partition_date, partition_date + INTERVAL '1 month');
    END IF;
END;
$$ LANGUAGE plpgsql SECURITY DEFINER SET search_path = public, pg_temp;

CREATE OR REPLACE FUNCTION drop_expired_partitions_gsc_totals(retention_months INTEGER)
RETURNS INTEGER AS $$
DECLARE
    partition_record RECORD;
    cutoff_date DATE;
    dropped_count INTEGER := 0;
BEGIN
    cutoff_date := DATE_TRUNC('month', CURRENT_DATE - INTERVAL '1 month' * retention_months);
    FOR partition_record IN
        SELECT c.relname AS partition_name
        FROM pg_class c
        JOIN pg_inherits i ON i.inhrelid = c.oid
        JOIN pg_class p ON i.inhparent = p.oid
        WHERE p.relname = 'gsc_totals' AND c.relname ~ '^gsc_totals_y\d{4}m\d{2}$'
    LOOP
        BEGIN
            IF MAKE_DATE(SUBSTRING(partition_record.partition_name FROM 13 FOR 4)::INTEGER,
                         SUBSTRING(partition_record.partition_name FROM 18 FOR 2)::INTEGER, 1) < cutoff_date THEN
                EXECUTE format('DROP TABLE IF EXISTS %I', partition_record.partition_name);
                dropped_count := dropped_count + 1;
            END IF;
        EXCEPTION WHEN OTHERS THEN
            RAISE WARNING 'Failed to drop partition %: %', partition_record.partition_name, SQLERRM;
        END;
    END LOOP;
    RETURN dropped_count;
END;
$$ LANGUAGE plpgsql SECURITY DEFINER SET search_path = public, pg_temp;

CREATE OR REPLACE FUNCTION drop_expired_partitions_gsc_rows(retention_months INTEGER)
RETURNS INTEGER AS $$
DECLARE
    partition_record RECORD;
    cutoff_date DATE;
    dropped_count INTEGER := 0;
BEGIN
    cutoff_date := DATE_TRUNC('month', CURRENT_DATE - INTERVAL '1 month' * retention_months);
    FOR partition_record IN
        SELECT c.relname AS partition_name
        FROM pg_class c
        JOIN pg_inherits i ON i.inhrelid = c.oid
        JOIN pg_class p ON i.inhparent = p.oid
        WHERE p.relname = 'gsc_rows' AND c.relname ~ '^gsc_rows_y\d{4}m\d{2}$'
    LOOP
        BEGIN
            IF MAKE_DATE(SUBSTRING(partition_record.partition_name FROM 11 FOR 4)::INTEGER,
                         SUBSTRING(partition_record.partition_name FROM 16 FOR 2)::INTEGER, 1) < cutoff_date THEN
                EXECUTE format('DROP TABLE IF EXISTS %I', partition_record.partition_name);
                dropped_count := dropped_count + 1;
            END IF;
        EXCEPTION WHEN OTHERS THEN
            RAISE WARNING 'Failed to drop partition %: %', partition_record.partition_name, SQLERRM;
        END;
    END LOOP;
    RETURN dropped_count;
END;
$$ LANGUAGE plpgsql SECURITY DEFINER SET search_path = public, pg_temp;

-- The months from 16 back to 3 ahead, at once; the partition manager keeps creating them from here.
DO $$
DECLARE
    i INTEGER;
BEGIN
    FOR i IN -16..3 LOOP
        PERFORM create_monthly_partition_gsc_totals(i);
        PERFORM create_monthly_partition_gsc_rows(i);
    END LOOP;
END $$;

ALTER TABLE gsc_connections ADD COLUMN gsc_fine_filled_from DATE;
