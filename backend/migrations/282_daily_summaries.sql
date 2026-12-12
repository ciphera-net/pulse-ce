-- 282_daily_summaries.sql — what the daily summary job did for each workspace and day
-- (internal/jobs/daily_summary_job.go; the weekly summary's sibling, migration 249).
--
-- One row per (workspace, day): a pass CLAIMS the row before it reads the day's numbers, and records what came of it:
-- `sent` (one event handed to Iris, addressed to the members who switched the daily summary on), `quiet` (no site had
-- a visit: no email), `missed` (claimed, but the send window closed before any pass could finish it: recorded, never
-- sent late) or `failed` (Iris refused the event for good). A workspace where nobody switched it on, or outside its
-- beta, leaves no row. A row left `claimed` by a pass that died is claimed again after 30 minutes, and Iris's dedup key
-- (summary_daily:<workspace>:<YYYY-MM-DD>) keeps that retry from sending twice. The row is what stops a due workspace
-- being read again every 15 minutes; the dedup key is what makes the email exactly-once.
--
-- day is the day summarised, a civil date: the same for every timezone.
--
-- 🔑 NO FOREIGN KEY to organizations, as 248, 249, 266 and 280: the row is a record of what was sent, it must not take a
-- lock on organizations, and a deleted workspace's rows are harmless (no person in them: a workspace id, a date, a
-- count). The job reads the last few days only; old rows are small and kept, as the weekly's are.
--
-- LOCK: a new table, no foreign key: CREATE TABLE IF NOT EXISTS locks nothing else.
--
-- OWNER: the migrating role (pulse_owner in production); pulse-backend's runtime credential gets SELECT, INSERT and
-- UPDATE from pulse_owner's default privileges on public tables, as for 280's table. No grant of its own.
--
-- ROLLBACK: rollback/282_rollback_daily_summaries.sql (the binary reverted first).

SET lock_timeout = '5s';

CREATE TABLE IF NOT EXISTS daily_summaries (
    organization_id UUID        NOT NULL,
    day             DATE        NOT NULL,
    status          TEXT        NOT NULL CHECK (status IN ('claimed', 'sent', 'quiet', 'missed', 'failed')),
    claimed_at      TIMESTAMPTZ NOT NULL,
    finished_at     TIMESTAMPTZ,
    sites           INT         NOT NULL DEFAULT 0 CHECK (sites >= 0),
    recipients      INT         NOT NULL DEFAULT 0 CHECK (recipients >= 0),
    PRIMARY KEY (organization_id, day)
);

DO $$
BEGIN
    IF obj_description('public.daily_summaries'::regclass, 'pg_class') IS NULL THEN
        COMMENT ON TABLE daily_summaries IS
            'The daily summary job''s record: one row per workspace and day, claimed before the day is read, then sent, quiet, missed or failed. Iris''s dedup key, not this row, makes the email exactly-once.';
    END IF;
END
$$;
