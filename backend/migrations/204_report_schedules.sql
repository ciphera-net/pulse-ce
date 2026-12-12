-- 204: report_schedules (PULSE-134, P3 of the export-in-settings programme, 29-09-2026).
--
-- Design: an internal note §7 P3, §6.1 D4 (scheduled
-- report emails are in this programme, as an Iris product-state notification) and D7 (TEAM
-- MEMBERS ONLY: recipient_user_ids are members of the site's team, checked at creation and again
-- at every run).
--
-- 🔴 THE NAME IS REUSED, NOT THE TABLE. A report_schedules table existed from migration 044 and
-- was DROPPED by migration 172 (Phase 7), together with the old scheduled-report feature and the
-- reports.manage permission. This is a new table with a new shape; nothing of 044/045/058 carries
-- over. It is created WITHOUT "IF NOT EXISTS" on purpose: were the old table somehow still
-- present, this migration must fail loudly rather than keep the old shape.
--
-- Each run freezes a NEW report_snapshots row for the site-local month or quarter that just
-- ended, so every email links to a report that never changes afterwards. Migration 203's unique
-- index on report_snapshots (schedule_id, period_from) makes a run idempotent: two replicas (or a
-- retried pass) freezing the same schedule's period meet on it, and the loser reads the winner's
-- row.
--
-- A schedule is STOPPED (stopped_at), never deleted, so the reports it froze keep their
-- schedule_id; ON DELETE SET NULL covers a hard delete anyway.
--
-- FAST: new, empty table plus one foreign key on a table created in 203.
--
-- ROLLBACK: rollback/204_report_schedules.sql drops the foreign key and the table.

SET lock_timeout = '5s';

CREATE TABLE report_schedules (
    id                 UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    site_id            UUID NOT NULL REFERENCES sites(id) ON DELETE CASCADE,
    organization_id    UUID NOT NULL,
    created_by         UUID,
    name               TEXT NOT NULL,
    every              TEXT NOT NULL CHECK (every IN ('month', 'quarter')),
    compare            TEXT NOT NULL CHECK (compare IN ('previous', 'year', 'none')),
    sections           TEXT[] NOT NULL,
    pdf_theme          TEXT NOT NULL DEFAULT 'light' CHECK (pdf_theme IN ('light', 'dark')),
    expires_in_days    INTEGER CHECK (expires_in_days IN (7, 30, 90)),
    recipient_user_ids UUID[] NOT NULL,
    next_run_at        TIMESTAMPTZ NOT NULL,
    last_run_at        TIMESTAMPTZ,
    stopped_at         TIMESTAMPTZ,
    created_at         TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    CHECK (cardinality(recipient_user_ids) > 0),
    CHECK (sections <@ ARRAY['headline', 'growth', 'sources', 'content', 'devices', 'goals']::TEXT[])
);

-- The member list: a site's live schedules.
CREATE INDEX IF NOT EXISTS idx_report_schedules_site
    ON report_schedules (site_id, created_at DESC)
    WHERE stopped_at IS NULL;

-- The scheduler's due scan: live schedules by next run.
CREATE INDEX IF NOT EXISTS idx_report_schedules_due
    ON report_schedules (next_run_at)
    WHERE stopped_at IS NULL;

ALTER TABLE report_snapshots
    ADD CONSTRAINT report_snapshots_schedule_id_fkey
    FOREIGN KEY (schedule_id) REFERENCES report_schedules(id) ON DELETE SET NULL;

COMMENT ON TABLE report_schedules IS
    'Scheduled growth reports (PULSE-134). NOT the table migration 172 dropped: same name, new shape. Each run freezes a report_snapshots row for the site-local month or quarter that just ended and notifies recipient_user_ids (team members only, D7) through Iris as site_report_ready.';
