-- 309_uptime_check_texts.sql: the text a word on a page and an API check look for (08-12-2026, the Uptime module's
-- phase 2; an internal note).
--
-- The API writes a word on a page as config {"word": "<1 to 200 characters>"} and an API check as
-- {"contains": "<1 to 500 characters>"} (internal/api/uptime_checks.go), and the checker reads them on every check
-- (internal/uptime/answer.go). The table refuses a row of either kind without its text, so a check the checker could
-- not run cannot be stored by any path. Every row in production is a page check (migration 306's default), which this
-- does not touch, so the check holds for every existing row.
--
-- 🔴 Each clause is wrapped in COALESCE(…, false): a CHECK refuses a row only when its expression is FALSE, and a
-- missing key makes `config -> 'word'` NULL, the comparison NULL and the whole expression NULL, which passes. Without
-- the COALESCE a word check with config {} was accepted (caught by TestUptimeCheckTableRefusesWhatTheAPINeverWrites).
SET lock_timeout = '5s';

ALTER TABLE uptime_monitors DROP CONSTRAINT IF EXISTS uptime_monitors_text_check;
ALTER TABLE uptime_monitors ADD CONSTRAINT uptime_monitors_text_check CHECK (
    (kind <> 'keyword' OR COALESCE(jsonb_typeof(config -> 'word') = 'string'
        AND length(config ->> 'word') BETWEEN 1 AND 200, false))
    AND (kind <> 'api' OR COALESCE(jsonb_typeof(config -> 'contains') = 'string'
        AND length(config ->> 'contains') BETWEEN 1 AND 500, false))
);
