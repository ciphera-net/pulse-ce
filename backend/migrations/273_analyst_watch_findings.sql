-- 273_analyst_watch_findings.sql — the explanation Analyst writes by itself for a change its weekly watcher opened
-- (PUL-78; design an internal note §12). Rulings 14-11-2026: the
-- explanation is read in Pulse and the email carries only measured figures (W3 = E1), it does not count against the
-- team's questions (W5), the site's memories explain an expected change (W6), and on the Analyst page it is a list
-- under the suggestions (A1) that opens to a heading over the answer (O2).
--
-- analyst_watch_findings  one row per episode the watcher opened from ANALYST_WATCH_NOT_BEFORE on, for a team with
--                         the barry-watchers beta. episode_id is unique: one explanation per change, its dedup key.
--                         The row is written 'pending' before the question, so a pass that dies mid-question leaves
--                         it to the next pass; answer is NULL unless the outcome is 'answered'. A failed explanation
--                         ('error') is retried up to the job's attempts cap and then kept as it is: the list still
--                         shows the change, and the view says the explanation could not be written. withheld_at is
--                         set when the late fleet check holds the week: a withheld finding leaves the list and the API.
--                         Kept 90 days (internal/retention's Barry purger).
-- barry_turns.asked_by_analyst
--                         true on the first turn of a person's own chat that was opened from a finding: a copy of the
--                         finding's question and answer. The page draws that question as a heading, never as the
--                         person's bubble (O2: the right side is where the person's own questions go). The copy follows
--                         the history's 30 days like any turn.
--
-- RESET AND DELETE: findings are deleted with the site's analytics (analyticsDerivedTables: they quote the figures the
-- reset erases) and go with the site and with their episode.
--
-- LOCK: the new table takes brief SHARE ROW EXCLUSIVE locks on sites and analyst_watch_episodes; the ALTER takes a
-- brief ACCESS EXCLUSIVE lock on barry_turns (a column with a constant default: no rewrite). All bounded below.
--
-- OWNER: the migrating role (pulse_owner in production); the runtime credential gets its privileges from pulse_owner's
-- default privileges on public tables. No grant of its own.
--
-- ROLLBACK: rollback/273_rollback_analyst_watch_findings.sql (the binary reverted first).

SET lock_timeout = '5s';

CREATE TABLE IF NOT EXISTS analyst_watch_findings (
    id          UUID             PRIMARY KEY DEFAULT gen_random_uuid(),
    site_id     UUID             NOT NULL REFERENCES sites (id) ON DELETE CASCADE,
    episode_id  UUID             NOT NULL UNIQUE REFERENCES analyst_watch_episodes (id) ON DELETE CASCADE,
    week        DATE             NOT NULL CHECK (EXTRACT(ISODOW FROM week) = 1),
    direction   TEXT             NOT NULL CHECK (direction IN ('fall', 'rise')),
    visitors    INTEGER          NOT NULL CHECK (visitors >= 0),
    usual       DOUBLE PRECISION NOT NULL CHECK (usual > 0),
    change      DOUBLE PRECISION NOT NULL,
    question    TEXT             NOT NULL CHECK (question <> ''),
    answer      TEXT,
    outcome     TEXT             NOT NULL DEFAULT 'pending' CHECK (outcome IN ('pending', 'answered', 'limit', 'cut_off', 'error')),
    steps       JSONB            NOT NULL DEFAULT '[]'::jsonb,
    follow_ups  JSONB            NOT NULL DEFAULT '[]'::jsonb,
    tokens      INTEGER          NOT NULL DEFAULT 0 CHECK (tokens >= 0),
    attempts    INTEGER          NOT NULL DEFAULT 0 CHECK (attempts >= 0),
    withheld_at TIMESTAMPTZ,
    created_at  TIMESTAMPTZ      NOT NULL DEFAULT now(),
    updated_at  TIMESTAMPTZ      NOT NULL DEFAULT now(),
    CHECK ((answer IS NOT NULL) = (outcome = 'answered'))
);

CREATE INDEX IF NOT EXISTS idx_analyst_watch_findings_site_created ON analyst_watch_findings (site_id, created_at DESC);
CREATE INDEX IF NOT EXISTS idx_analyst_watch_findings_week ON analyst_watch_findings (week);

ALTER TABLE barry_turns ADD COLUMN IF NOT EXISTS asked_by_analyst BOOLEAN NOT NULL DEFAULT false;

COMMENT ON TABLE analyst_watch_findings IS
    'One row per episode the Analyst watcher explained: the fixed question, Analyst''s answer, its lookups and follow-ups; pending until the question runs, withheld when a fleet hold holds the week, kept 90 days. Design: an internal note §12.';
COMMENT ON COLUMN barry_turns.asked_by_analyst IS
    'True on the first turn of a person''s chat opened from a finding: a copy of the finding''s question and answer, drawn as a heading, never as the person''s question.';
