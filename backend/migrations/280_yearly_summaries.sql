-- 280_yearly_summaries.sql — what the yearly summary job did for each workspace and year
-- (internal/jobs/yearly_summary_job.go; the monthly summary's sibling, migration 266).
--
-- One row per (workspace, year): a pass CLAIMS the row before it reads the year's numbers, and records what came of
-- it: `sent` (one event handed to Iris, fanned out to the workspace's members), `quiet` (no site had a visit: no
-- email), `december_only` (visits, but every one of them in December: the year would repeat December's monthly
-- summary, so nothing is sent), `missed` (claimed, but the send window closed before any pass could finish it:
-- recorded, never sent late) or `failed` (Iris refused the event for good). A row left `claimed` by a pass that died
-- is claimed again after 30 minutes, and Iris's dedup key (summary_yearly:<workspace>:<YYYY>) keeps that retry from
-- sending twice. The row is what stops a due workspace being read again every 15 minutes; the dedup key is what makes
-- the email exactly-once.
--
-- year_start is the year's first day (1 January), a civil date: the same for every timezone.
--
-- 🔑 NO FOREIGN KEY to organizations, as 248, 249 and 266: the row is a record of what was sent, it must not take a
-- lock on organizations, and a deleted workspace's rows are harmless (no person in them: a workspace id, a date, a
-- count).
--
-- LOCK: a new table, no foreign key: CREATE TABLE IF NOT EXISTS locks nothing else.
--
-- OWNER: the migrating role (pulse_owner in production); pulse-backend's runtime credential gets SELECT, INSERT and
-- UPDATE from pulse_owner's default privileges on public tables, as for 266's table. No grant of its own.
--
-- ROLLBACK: rollback/280_rollback_yearly_summaries.sql (the binary reverted first).

SET lock_timeout = '5s';

CREATE TABLE IF NOT EXISTS yearly_summaries (
    organization_id UUID        NOT NULL,
    year_start      DATE        NOT NULL CHECK (EXTRACT(MONTH FROM year_start) = 1 AND EXTRACT(DAY FROM year_start) = 1),
    status          TEXT        NOT NULL CHECK (status IN ('claimed', 'sent', 'quiet', 'december_only', 'missed', 'failed')),
    claimed_at      TIMESTAMPTZ NOT NULL,
    finished_at     TIMESTAMPTZ,
    sites           INT         NOT NULL DEFAULT 0 CHECK (sites >= 0),
    PRIMARY KEY (organization_id, year_start)
);

DO $$
BEGIN
    IF obj_description('public.yearly_summaries'::regclass, 'pg_class') IS NULL THEN
        COMMENT ON TABLE yearly_summaries IS
            'The yearly summary job''s record: one row per workspace and year (its first day), claimed before the year is read, then sent, quiet, december_only, missed or failed. Iris''s dedup key, not this row, makes the email exactly-once.';
    END IF;
END
$$;
