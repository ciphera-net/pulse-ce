-- The Community Edition's own notification sender (an internal note,
-- "Phase 3 build"): what Iris keeps in Cloud, kept in the server's own database. Only a community-built cmd/migrate
-- runs this folder.

-- One row per notification produced. The dedup key is unique, so a producer's retry (and the outbox's) finds the
-- first row instead of sending twice, and LookupEvent reads it. Account emails (internal/ceauth) are events too, with
-- no team.
CREATE TABLE IF NOT EXISTS ce_notification_events (
    id         UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    dedup_key  TEXT NOT NULL UNIQUE CHECK (length(dedup_key) BETWEEN 1 AND 255),
    type_key   TEXT NOT NULL,
    org_id     UUID,
    site_id    UUID,
    payload    JSONB NOT NULL DEFAULT '{}'::jsonb,
    link_url   TEXT,
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

CREATE INDEX IF NOT EXISTS ce_notification_events_created_idx ON ce_notification_events (created_at);

-- One row per email: one person, one address. The address is the one the email goes to (an email change's link goes
-- to the new address before the account holds it), and the row goes with the account (ON DELETE CASCADE) and, once
-- settled, after 30 days (the sender's purge). user_id is NULL only for the email that confirms an account's deletion,
-- which outlives the account and is removed as soon as it is settled.
--   queued   waiting for its next attempt (next_attempt_at)
--   sending  claimed by a worker (claimed_at); one claimed 15 minutes ago and never settled goes back to queued
--   sent     the transport took it
--   failed   a permanent refusal, or temporary ones for a day
CREATE TABLE IF NOT EXISTS ce_email_deliveries (
    id              UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    event_id        UUID NOT NULL REFERENCES ce_notification_events (id) ON DELETE CASCADE,
    user_id         UUID REFERENCES users (id) ON DELETE CASCADE,
    to_address      TEXT NOT NULL CHECK (to_address = btrim(to_address) AND to_address LIKE '%_@_%'),
    status          TEXT NOT NULL DEFAULT 'queued' CHECK (status IN ('queued', 'sending', 'sent', 'failed')),
    attempts        INT NOT NULL DEFAULT 0,
    next_attempt_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    claimed_at      TIMESTAMPTZ,
    last_error      TEXT,
    sent_at         TIMESTAMPTZ,
    created_at      TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    UNIQUE (event_id, user_id, to_address)
);

CREATE INDEX IF NOT EXISTS ce_email_deliveries_due_idx ON ce_email_deliveries (next_attempt_at) WHERE status = 'queued';
CREATE INDEX IF NOT EXISTS ce_email_deliveries_claimed_idx ON ce_email_deliveries (claimed_at) WHERE status = 'sending';
CREATE INDEX IF NOT EXISTS ce_email_deliveries_user_idx ON ce_email_deliveries (user_id);

-- A person's choice per category (the email switch of Account, Notifications). No row: the category's default.
CREATE TABLE IF NOT EXISTS ce_notification_prefs (
    user_id     UUID NOT NULL REFERENCES users (id) ON DELETE CASCADE,
    category_id TEXT NOT NULL,
    email       BOOLEAN NOT NULL,
    updated_at  TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    PRIMARY KEY (user_id, category_id)
);
