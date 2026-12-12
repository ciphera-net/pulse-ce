-- 254_dittofeed_outbox.sql — the first hop of every email that goes through Dittofeed (plan
-- an internal note, "Phase 5 step 2 and Waves 2–3: the build").
--
--   dittofeed_outbox    one row per logical event pulse-backend tells Dittofeed about (a `track`), written BEFORE it is
--                       sent and deleted once Dittofeed accepted it (204), so no event is lost while Dittofeed is down
--                       or restarting. message_id is Dittofeed's idempotency key (the message's Iris dedup key, or the
--                       latency probe's id): writing the same logical event twice is a no-op (ON CONFLICT DO NOTHING),
--                       and a resend after a lost 204 neither starts a second journey nor sends twice. A 4xx parks the
--                       row as a dead letter for a human (a producer bug), as iris_outbox does. No person and no name
--                       in it: a workspace id, an event name, ids and times.
--   dittofeed_messages  the Iris request of every message routed through Dittofeed, exactly as its producer built it
--                       (payload, link, recipients, dedup key = message_id), kept in pulse-backend so Dittofeed never
--                       holds a name. The type's journey hands the message_id back through the message path, which
--                       produces this request to Iris and records delivered_at and the outcome. A message still
--                       undelivered after a bound is produced directly (outcome 'fallback'). Purged 30 days after
--                       delivery.
--
-- 🔑 NO FOREIGN KEY to organizations, as 248 and 249: a row must not take a lock on organizations.
--
-- LOCK: two new tables, no foreign key: CREATE TABLE IF NOT EXISTS locks nothing else.
--
-- OWNER: the migrating role (pulse_owner in production); pulse-backend's runtime credential gets SELECT, INSERT,
-- UPDATE and DELETE from pulse_owner's default privileges on public tables (measured 06-11-2026: pulse_app=arwd).
--
-- ROLLBACK: rollback/254_rollback_dittofeed_outbox.sql (the binary reverted first).

SET lock_timeout = '5s';

CREATE TABLE IF NOT EXISTS dittofeed_outbox (
    id               BIGINT GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    message_id       TEXT        NOT NULL UNIQUE CHECK (message_id <> ''),
    user_id          TEXT        NOT NULL CHECK (user_id <> ''),
    event            TEXT        NOT NULL CHECK (event <> ''),
    properties       JSONB       NOT NULL DEFAULT '{}'::jsonb,
    occurred_at      TIMESTAMPTZ NOT NULL,
    created_at       TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    next_attempt_at  TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    attempts         INT         NOT NULL DEFAULT 0 CHECK (attempts >= 0),
    last_error       TEXT        CHECK (last_error <> ''),
    dead_lettered_at TIMESTAMPTZ
);

CREATE INDEX IF NOT EXISTS idx_dittofeed_outbox_due ON dittofeed_outbox (next_attempt_at) WHERE dead_lettered_at IS NULL;

CREATE TABLE IF NOT EXISTS dittofeed_messages (
    message_id   TEXT        PRIMARY KEY CHECK (message_id <> ''),
    type_key     TEXT        NOT NULL CHECK (type_key <> ''),
    org_id       UUID        NOT NULL,
    request      JSONB       NOT NULL,
    created_at   TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    delivered_at TIMESTAMPTZ,
    outcome      TEXT        CHECK (outcome IN ('produced', 'skipped', 'fallback')),
    CONSTRAINT ck_dittofeed_messages_outcome_pair CHECK ((delivered_at IS NULL) = (outcome IS NULL))
);

CREATE INDEX IF NOT EXISTS idx_dittofeed_messages_undelivered ON dittofeed_messages (created_at) WHERE delivered_at IS NULL;

DO $$
BEGIN
    IF obj_description('public.dittofeed_outbox'::regclass, 'pg_class') IS NULL THEN
        COMMENT ON TABLE dittofeed_outbox IS
            'Events pulse-backend tells Dittofeed about, written before they are sent and deleted once Dittofeed accepted them; message_id is the idempotency key. A 4xx parks a row as a dead letter.';
    END IF;
    IF obj_description('public.dittofeed_messages'::regclass, 'pg_class') IS NULL THEN
        COMMENT ON TABLE dittofeed_messages IS
            'The Iris request of every message routed through Dittofeed, as its producer built it; Dittofeed hands the message_id back and pulse-backend produces it. Purged 30 days after delivery.';
    END IF;
END
$$;
