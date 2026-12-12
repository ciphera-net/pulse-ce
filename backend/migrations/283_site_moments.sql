-- 283_site_moments.sql — the best-day and visitor-milestone emails' ledger, one row per site
-- (internal/jobs/site_moments_job.go; iris migration 061, copy round 24: C24-2 A, C24-3 A).
--
-- checked_through is the newest CLOSED day the job has read for the site (a day settles 50 hours after it ends:
-- internal/analytics/daystate.SettlingHorizon), so a pass reads only the days that closed since. The row keeps what the
-- next day is judged against: the site's first day of its own tracking (the emails' "since Pulse started counting on"
-- and "after its first visit on"), how many closed days had visits, the record day and its visitors, the visitors
-- through checked_through, and the highest milestone passed.
--
-- 🔑 highest_mark only ever rises (the job writes GREATEST): when the retention purge deletes a site's oldest days its
-- total falls, and a mark it passed must never be passed, and sent, twice. best_day_sent_on is the record day last
-- emailed: at most one best-day email a week per site.
--
-- 🔑 NO FOREIGN KEY to sites, as 248, 249, 266, 280 and 282: the row is a record of what was read and sent, it must not
-- take a lock on sites, and a deleted site's row is harmless (a site id, dates and counts; no person).
--
-- LOCK: a new table, no foreign key: CREATE TABLE IF NOT EXISTS locks nothing else.
--
-- OWNER: the migrating role (pulse_owner in production); pulse-backend's runtime credential gets SELECT, INSERT, UPDATE
-- and DELETE from pulse_owner's default privileges on public tables (pulse_app=arwd, read 29-11-2026), as for 282's
-- table. No grant of its own. DELETE is used: an analytics reset deletes the site's row (analyticsDerivedTables).
--
-- ROLLBACK: rollback/283_rollback_site_moments.sql (the binary reverted first).

SET lock_timeout = '5s';

CREATE TABLE IF NOT EXISTS site_moments (
    site_id          UUID        PRIMARY KEY,
    first_day        DATE        NOT NULL,
    checked_through  DATE        NOT NULL CHECK (checked_through >= first_day),
    days_with_visits INT         NOT NULL CHECK (days_with_visits >= 0),
    record_visitors  BIGINT      NOT NULL CHECK (record_visitors >= 0),
    record_day       DATE,
    visitors_total   BIGINT      NOT NULL CHECK (visitors_total >= 0),
    highest_mark     BIGINT      NOT NULL DEFAULT 0 CHECK (highest_mark IN (0, 100, 1000, 10000, 100000, 1000000)),
    best_day_sent_on DATE,
    updated_at       TIMESTAMPTZ NOT NULL
);

DO $$
BEGIN
    IF obj_description('public.site_moments'::regclass, 'pg_class') IS NULL THEN
        COMMENT ON TABLE site_moments IS
            'The best-day and visitor-milestone emails'' ledger: per site, the newest closed day read, the record day, the visitors so far and the highest milestone passed (it only rises). Iris''s dedup keys, not this row, make each email exactly-once.';
    END IF;
END
$$;
