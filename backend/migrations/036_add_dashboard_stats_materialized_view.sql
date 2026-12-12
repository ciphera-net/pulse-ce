-- * Create materialized view for fast dashboard stats retrieval
-- * This pre-aggregates the expensive dashboard queries to eliminate N+1 query pattern

-- * Materialized view for dashboard overview stats
CREATE MATERIALIZED VIEW IF NOT EXISTS dashboard_stats_cache AS
WITH session_aggregates AS (
    SELECT
        site_id,
        DATE_TRUNC('day', timestamp)::date AS stat_date,
        session_id,
        COUNT(*) AS pageviews,
        EXTRACT(EPOCH FROM (MAX(timestamp) - MIN(timestamp))) AS duration
    FROM events
    WHERE event_name = 'pageview'
      AND timestamp >= CURRENT_DATE - INTERVAL '90 days'
    GROUP BY site_id, DATE_TRUNC('day', timestamp)::date, session_id
),
daily_aggregates AS (
    SELECT
        site_id,
        stat_date,
        SUM(pageviews) AS pageviews,
        COUNT(DISTINCT session_id) AS visitors,
        COALESCE(
            (COUNT(CASE WHEN pageviews = 1 THEN 1 END)::float / NULLIF(COUNT(*), 0)) * 100,
            0
        ) AS bounce_rate,
        COALESCE(AVG(duration), 0) AS avg_duration
    FROM session_aggregates
    GROUP BY site_id, stat_date
)
SELECT
    site_id,
    stat_date,
    pageviews,
    visitors,
    bounce_rate,
    avg_duration,
    NOW() AS refreshed_at
FROM daily_aggregates;

-- * Index for fast site lookups
CREATE UNIQUE INDEX IF NOT EXISTS idx_dashboard_stats_cache_site_date
ON dashboard_stats_cache(site_id, stat_date);

CREATE INDEX IF NOT EXISTS idx_dashboard_stats_cache_site
ON dashboard_stats_cache(site_id);

-- * Index for the refreshed_at column to check cache age
CREATE INDEX IF NOT EXISTS idx_dashboard_stats_cache_refreshed
ON dashboard_stats_cache(refreshed_at);
