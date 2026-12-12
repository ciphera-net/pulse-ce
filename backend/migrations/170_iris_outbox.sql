-- 170_iris_outbox.sql — the durable producer outbox (Phase 2 spec §4.3).
-- (The spec drafted this as 169; 169_visitor_views_enabled.sql landed first —
-- renumbered at build, as the spec's own "re-check at build" note orders.)
--
-- Written ONLY when the two in-line produce attempts fail: non-terminal
-- failures park here retryable; terminal ones park as dead-letters for a
-- human (a terminal error is a producer bug — retrying cannot fix it, and
-- the erasure-saga retry-forever shape must not be recreated).
CREATE TABLE iris_outbox (
    id              BIGINT GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    request         JSONB NOT NULL,          -- the full CreateEventRequest, dedup_key included
    dedup_key       TEXT  NOT NULL,          -- denormalised for the index + the log line
    created_at      TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    next_attempt_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    attempts        INT NOT NULL DEFAULT 0,
    dead_lettered_at TIMESTAMPTZ,            -- terminal errors park here; NULL = retryable
    dead_letter_code TEXT,                   -- iris error.code; NULL unless dead_lettered_at
    last_error      TEXT,                    -- nullable, NEVER ''
    CONSTRAINT ck_outbox_dead_pair CHECK ((dead_lettered_at IS NULL) = (dead_letter_code IS NULL))
);
CREATE INDEX idx_iris_outbox_due ON iris_outbox (next_attempt_at) WHERE dead_lettered_at IS NULL;
