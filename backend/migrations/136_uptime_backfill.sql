-- * Uptime rebuild data layer, backfill half (see 135 for the DDL and the
-- * design rationale). Separate file = separate transaction: these scans take
-- * no ACCESS EXCLUSIVE locks, so the live checker keeps writing while they
-- * run. Both are idempotent in effect (the percentile UPDATE recomputes; the
-- * incident INSERT only runs while the table has no rows for the monitor —
-- * guarded explicitly below — and cmd/migrate runs each file once anyway).

-- Step 1: backfill p50/p95 for every day still covered by raw checks.
-- Explicit AT TIME ZONE 'UTC' so the bucket matches the checker's UTC days
-- regardless of the session TimeZone this migration happens to run under.
UPDATE uptime_daily_stats uds
SET p50_response_time_ms = b.p50,
    p95_response_time_ms = b.p95
FROM (
    SELECT monitor_id,
           (checked_at AT TIME ZONE 'UTC')::date AS day,
           (percentile_cont(0.5)  WITHIN GROUP (ORDER BY response_time_ms))::int AS p50,
           (percentile_cont(0.95) WITHIN GROUP (ORDER BY response_time_ms))::int AS p95
    FROM uptime_checks
    WHERE response_time_ms IS NOT NULL
    GROUP BY monitor_id, (checked_at AT TIME ZONE 'UTC')::date
) b
WHERE uds.monitor_id = b.monitor_id AND uds.date = b.day;

-- Step 2: backfill incidents from the retained raw checks (gaps-and-islands
-- over the CONFIRMED status). COALESCE(effective_status, status) is the same
-- expression AggregateUptimeDailyStats counts by, so backfilled episodes match
-- what the checker would have written live: an episode starts at the first
-- CONFIRMED failing check (grace-period checks carry effective_status = 'up')
-- and ends at the first confirmed up check after it.
-- Caveat, accepted: an episode already in progress at the retention boundary
-- has its true start purged; it backfills from the oldest retained check.
WITH seq AS (
    SELECT monitor_id, checked_at, status_code, error_message,
           COALESCE(effective_status, status) AS eff,
           ROW_NUMBER() OVER (PARTITION BY monitor_id ORDER BY checked_at, id)
         - ROW_NUMBER() OVER (
               PARTITION BY monitor_id, (COALESCE(effective_status, status) <> 'up')
               ORDER BY checked_at, id) AS grp
    FROM uptime_checks
),
runs AS (
    SELECT monitor_id, grp,
           MIN(checked_at) AS started_at,
           MAX(checked_at) AS last_bad_at,
           COUNT(*)::int AS failed_checks,
           BOOL_OR(eff = 'down') AS any_down,
           (ARRAY_AGG(error_message ORDER BY checked_at))[1] AS first_error_message,
           (ARRAY_AGG(status_code ORDER BY checked_at))[1] AS first_status_code
    FROM seq
    WHERE eff <> 'up'
    GROUP BY monitor_id, grp
)
INSERT INTO uptime_incidents
    (monitor_id, started_at, ended_at, status, first_error_message, first_status_code, failed_checks)
SELECT r.monitor_id,
       r.started_at,
       (SELECT MIN(c.checked_at) FROM uptime_checks c
         WHERE c.monitor_id = r.monitor_id
           AND c.checked_at > r.last_bad_at
           AND COALESCE(c.effective_status, c.status) = 'up'),
       CASE WHEN r.any_down THEN 'down' ELSE 'degraded' END,
       r.first_error_message,
       r.first_status_code,
       r.failed_checks
FROM runs r
-- * Idempotence guard: never double-backfill a monitor that already has rows.
WHERE NOT EXISTS (SELECT 1 FROM uptime_incidents i WHERE i.monitor_id = r.monitor_id);

-- Step 3: reconcile — the same level-triggered rule the checker now runs every
-- tick (ReconcileUptimeIncidents). During the rolling deploy the OLD replicas
-- keep checking and cannot close episodes; without this, a monitor that is
-- back up (or disabled) at migration time would carry an open episode until
-- the first NEW pod's tick. Close them here so the table is consistent the
-- moment it exists. ended_at = the first confirmed-up check after the episode
-- started, falling back to the monitor's last observation.
UPDATE uptime_incidents i
SET ended_at = COALESCE(
        (SELECT MIN(c.checked_at) FROM uptime_checks c
          WHERE c.monitor_id = i.monitor_id
            AND c.checked_at >= i.started_at
            AND COALESCE(c.effective_status, c.status) = 'up'),
        m.last_checked_at,
        NOW()),
    updated_at = NOW()
FROM uptime_monitors m
WHERE m.id = i.monitor_id
  AND i.ended_at IS NULL
  AND (m.last_status = 'up' OR m.enabled = false);
