-- The v2 signal columns: FIVE, and there is deliberately no sixth.
--
-- `events.raw_ua` does not appear here and will not. Decision, with reasons that are all
-- verified: no rule predicate reads it (the one rule that touches a User-Agent evaluates the LIVE
-- request header, which is where it evaluates today, so storing the string changes no rule's
-- behaviour on any request); the competitor precedent used to justify it is false (Plausible
-- discards the full UA, Fathom hashes it, Umami has no such column — only Matomo retains it);
-- migration 069 removed it deliberately and its comment is quoted verbatim in a published blog
-- post as evidence of good faith; and it buys about ONE BIT — 201 to 379 configuration classes on
-- a tuple where 86.22% of accepted sessions are already unique within their own site-day.
--
-- ONE ALTER PER FILE. cmd/migrate runs each file in its own transaction and calls os.Exit(1) on
-- error with NO RETRY. `events` is partitioned 14 ways, so an ALTER takes ACCESS EXCLUSIVE on the
-- parent and every partition; one column per file means a lock timeout costs ONE COLUMN and the
-- retry is "run migrate again" rather than a failed deploy.
--
-- ALL NULLABLE, NO DEFAULTS, NO SENTINELS. Migration 114 exists because a '' sentinel on
-- sites.timezone silently re-bucketed five months of daily_stats. NULL means "we do not know" and
-- every consumer must handle it; a default would mean "we know, and the answer is this", which
-- would be a lie on every historical row.
--
-- NO INDEXES, deliberately. These are <=7-value columns, not selective enough for the planner to
-- choose an index. The one likely eventual index is partial and belongs to a measured plan, not to
-- this migration.

SET lock_timeout = '5s';

-- A seven-value coarse category derived at ingest from a header that is then discarded:
-- absent | declared_bot | headless | http_client | inapp | browser | unknown.
--
-- `headless` is the single largest detection gain in the set and it needs no threshold: the UA
-- parser has no headless concept at all, so `Chrome-Lighthouse` parses as `Chrome`. That is why
-- the renderer pair running daily across four customer sites has had no detector since the
-- viewport that used to catch it was correctly removed on 2026-08-08.
ALTER TABLE events ADD COLUMN IF NOT EXISTS ua_class TEXT;
