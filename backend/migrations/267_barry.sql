-- 267_barry.sql — Barry, the AI analyst (PUL-78, an internal note): the notes a
-- team keeps for Barry about a site, each person's questions and answers (kept 30 days), and each team's monthly
-- question count (rulings, 10-11-2026).
--
-- barry_notes: what a team told Barry about a site ("our launch was on 3 November"). Sent with every question about
-- that site, listed in Settings, kept until the team deletes them. A note is about the site, never about a person;
-- created_by is the ciphera-id user id of whoever wrote it (no cross-database foreign key, as everywhere), set to NULL
-- when that person's account is erased: the note stays with the team, its author does not.
--
-- barry_turns: one row per question, with the answer, how it ended (internal/barry Outcome) and the steps Barry took
-- (each tool call, its arguments and the figures it returned, capped), so a person can check an old answer. Visible
-- only to the person who asked (user_id). conversation_id groups the turns of one conversation. Kept 30 days: a
-- daily purge deletes older rows, and erasing an account deletes its rows (internal/api/user_erase.go), since there
-- is no users table to cascade from.
--
-- barry_usage: questions asked per team and calendar month (UTC), counted when a question reaches the model and
-- given back when it fails on our side. Separate from barry_turns on purpose: deleting history never returns a
-- question. 🔑 NO FOREIGN KEY to organizations, as 266: a count of questions names no person, and the migration must
-- not take a lock on organizations.
--
-- LOCK: three new tables. The two REFERENCES sites take a brief SHARE ROW EXCLUSIVE lock on sites, bounded by the
-- lock_timeout below.
--
-- OWNER: the migrating role (pulse_owner in production); pulse-backend's runtime credential gets SELECT, INSERT,
-- UPDATE and DELETE from pulse_owner's default privileges on public tables. No grant of its own.
--
-- ROLLBACK: rollback/267_rollback_barry.sql (the binary reverted first).

SET lock_timeout = '5s';

CREATE TABLE IF NOT EXISTS barry_notes (
    id         UUID        PRIMARY KEY DEFAULT gen_random_uuid(),
    site_id    UUID        NOT NULL REFERENCES sites (id) ON DELETE CASCADE,
    body       TEXT        NOT NULL CHECK (char_length(body) BETWEEN 1 AND 500),
    created_by UUID,
    created_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at TIMESTAMPTZ NOT NULL DEFAULT now()
);
CREATE INDEX IF NOT EXISTS idx_barry_notes_site ON barry_notes (site_id, created_at);

CREATE TABLE IF NOT EXISTS barry_turns (
    id              UUID        PRIMARY KEY DEFAULT gen_random_uuid(),
    conversation_id UUID        NOT NULL,
    site_id         UUID        NOT NULL REFERENCES sites (id) ON DELETE CASCADE,
    user_id         UUID        NOT NULL,
    question        TEXT        NOT NULL CHECK (char_length(question) BETWEEN 1 AND 1000),
    answer          TEXT,
    outcome         TEXT        NOT NULL CHECK (outcome IN ('answered', 'limit', 'cut_off', 'error')),
    steps           JSONB       NOT NULL DEFAULT '[]'::jsonb,
    tokens          INT         NOT NULL DEFAULT 0 CHECK (tokens >= 0),
    created_at      TIMESTAMPTZ NOT NULL DEFAULT now()
);
CREATE INDEX IF NOT EXISTS idx_barry_turns_owner ON barry_turns (user_id, site_id, created_at DESC);
CREATE INDEX IF NOT EXISTS idx_barry_turns_conversation ON barry_turns (conversation_id, created_at);
CREATE INDEX IF NOT EXISTS idx_barry_turns_created ON barry_turns (created_at);

CREATE TABLE IF NOT EXISTS barry_usage (
    organization_id UUID NOT NULL,
    month_start     DATE NOT NULL CHECK (EXTRACT(DAY FROM month_start) = 1),
    questions       INT  NOT NULL DEFAULT 0 CHECK (questions >= 0),
    PRIMARY KEY (organization_id, month_start)
);

DO $$
BEGIN
    IF obj_description('public.barry_notes'::regclass, 'pg_class') IS NULL THEN
        COMMENT ON TABLE barry_notes IS
            'What a team told Barry, the AI analyst, about a site. Sent with every question about that site; kept until the team deletes it. created_by is NULL once its author''s account is erased.';
    END IF;
    IF obj_description('public.barry_turns'::regclass, 'pg_class') IS NULL THEN
        COMMENT ON TABLE barry_turns IS
            'One question to Barry, its answer, how it ended and the steps taken. Visible only to user_id; deleted after 30 days, and with the account or the site.';
    END IF;
    IF obj_description('public.barry_usage'::regclass, 'pg_class') IS NULL THEN
        COMMENT ON TABLE barry_usage IS
            'Questions asked of Barry per team and calendar month (UTC), for the plan''s allowance. Deleting history never lowers it.';
    END IF;
END
$$;
