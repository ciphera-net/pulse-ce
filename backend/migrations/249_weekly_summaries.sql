-- 249_weekly_summaries.sql — what the weekly summary job did for each workspace and week
-- (internal/jobs/weekly_summary_job.go; plan an internal note, "Phase 4
-- build").
--
-- One row per (workspace, week): a pass CLAIMS the row before it reads the week's numbers, and records what came of
-- it: `sent` (one event handed to Iris, fanned out to the workspace's members), `quiet` (no site had a visit: no
-- email, ruling W5), `missed` (claimed, but the send window closed before any pass could finish it: recorded, never
-- sent late) or `failed` (Iris refused the event for good). A row left `claimed` by a pass that died is claimed again after 30
-- minutes, and Iris's dedup key (summary_weekly:<workspace>:<week>) keeps that retry from sending twice. The row is
-- what stops a due workspace being read again every 15 minutes; the dedup key is what makes the email exactly-once.
--
-- 🔑 NO FOREIGN KEY to organizations, as 248: the row is a record of what was sent, it must not take a lock on
-- organizations, and a deleted workspace's rows are harmless (no person in them: a workspace id, a date, a count).
--
-- LOCK: a new table, no foreign key: CREATE TABLE IF NOT EXISTS locks nothing else.
--
-- OWNER: the migrating role (pulse_owner in production); pulse-backend's runtime credential gets SELECT, INSERT and
-- UPDATE from pulse_owner's default privileges on public tables.
--
-- ROLLBACK: rollback/249_rollback_weekly_summaries.sql (the binary reverted first).

SET lock_timeout = '5s';

CREATE TABLE IF NOT EXISTS weekly_summaries (
    organization_id UUID        NOT NULL,
    week_start      DATE        NOT NULL CHECK (EXTRACT(ISODOW FROM week_start) = 1),
    status          TEXT        NOT NULL CHECK (status IN ('claimed', 'sent', 'quiet', 'missed', 'failed')),
    claimed_at      TIMESTAMPTZ NOT NULL,
    finished_at     TIMESTAMPTZ,
    sites           INT         NOT NULL DEFAULT 0 CHECK (sites >= 0),
    PRIMARY KEY (organization_id, week_start)
);

DO $$
BEGIN
    IF obj_description('public.weekly_summaries'::regclass, 'pg_class') IS NULL THEN
        COMMENT ON TABLE weekly_summaries IS
            'The weekly summary job''s record: one row per workspace and week (a Monday), claimed before the week is read, then sent, quiet, missed or failed. Iris''s dedup key, not this row, makes the email exactly-once.';
    END IF;
END
$$;
