-- 310_uptime_check_seen.sql: what the checker saw on the check that opened an incident (08-12-2026, the Uptime
-- module's phase 2; rulings R17, R23, R24; an internal note).
--
-- One row for the check that opens an episode (the confirming check: its checked_at is the episode's started_at), so
-- the incident popup can show "What the checker saw": the request's steps as far as they went (steps: an array of
-- {"step": "dns" | "connect" | "tls" | "wait" | "download", "ms": n}, the one that failed with "failed": true), and,
-- when an answer came back, its status line, its headers (an array of [name, value], names in lower case, Set-Cookie
-- left out) and the first 2 KB of its body (body_cut when there was more). One row an episode, never one a check, so
-- a long outage keeps one. The row goes with its check (ON DELETE CASCADE): the 90-day purge, a site's data reset and
-- a monitor's deletion take it too.
SET lock_timeout = '5s';

CREATE TABLE IF NOT EXISTS uptime_check_seen (
    check_id    UUID PRIMARY KEY REFERENCES uptime_checks(id) ON DELETE CASCADE,
    steps       JSONB NOT NULL CHECK (jsonb_typeof(steps) = 'array'),
    status_line TEXT CHECK (length(status_line) <= 200),
    headers     JSONB CHECK (headers IS NULL OR jsonb_typeof(headers) = 'array'),
    body        TEXT CHECK (length(body) <= 2048),
    body_cut    BOOLEAN NOT NULL DEFAULT false,
    created_at  TIMESTAMPTZ NOT NULL DEFAULT NOW()
);
