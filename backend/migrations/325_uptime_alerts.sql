-- 325_uptime_alerts.sql: a check's alerts (the Uptime module's phase 7; rulings R42, R46 and R47 of 09-12-2026;
-- the design in an internal note, "Phase 7's design" and its copy round). Round
-- 6 drew them in the add check popup's Alerts part: Email, on or off and to whom, then Slack, Discord and a webhook.
--
-- Who gets the check's outage emails: 'team' (everyone on the team, as every check before this), 'admins' (whoever may
-- manage the team's roles), 'me' (one member, alert_email_user: the one who chose it) or 'off'. The emails stay Iris's.
--
-- uptime_alert_targets holds a check's Slack, Discord and webhook destinations, one of each at most. Pulse sends to them
-- itself (R46, internal/uptime/alerts.go). An address is the credential to post there, so it is stored sealed
-- (internal/encryption, the app key), and so is a webhook's signing secret. A destination is switched off by Pulse
-- after 20 failed sends in a row (off_reason 'failed'); editing the check turns it on again.
--
-- uptime_alert_deliveries is the outbox: one row a destination and outage event, written when the check's status
-- changes, with the same dedup keys as the emails (uptime_down:<monitor>:<episode start> and uptime_recovered:…), so one
-- outage is posted once a destination, never twice. The sender claims due rows (FOR UPDATE SKIP LOCKED), retries a
-- failed send at 1, 5 and 30 minutes, 2 and 6 hours, then marks it dead. Sent and dead rows go after 30 days.
SET lock_timeout = '5s';

ALTER TABLE uptime_monitors
    ADD COLUMN IF NOT EXISTS alert_email TEXT NOT NULL DEFAULT 'team',
    ADD COLUMN IF NOT EXISTS alert_email_user TEXT;
ALTER TABLE uptime_monitors DROP CONSTRAINT IF EXISTS uptime_monitors_alert_email_check;
ALTER TABLE uptime_monitors ADD CONSTRAINT uptime_monitors_alert_email_check
    CHECK (alert_email IN ('team', 'admins', 'me', 'off') AND (alert_email <> 'me' OR alert_email_user IS NOT NULL));

CREATE TABLE IF NOT EXISTS uptime_alert_targets (
    id              UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    monitor_id      UUID NOT NULL REFERENCES uptime_monitors(id) ON DELETE CASCADE,
    kind            TEXT NOT NULL CHECK (kind IN ('slack', 'discord', 'webhook')),
    address_sealed  BYTEA NOT NULL,
    secret_sealed   BYTEA,
    enabled         BOOLEAN NOT NULL DEFAULT true,
    off_reason      TEXT CHECK (off_reason IN ('failed')),
    failures        INT NOT NULL DEFAULT 0,
    last_status     INT,
    last_error      TEXT,
    last_sent_at    TIMESTAMPTZ,
    created_at      TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at      TIMESTAMPTZ NOT NULL DEFAULT now(),
    UNIQUE (monitor_id, kind),
    CHECK ((kind = 'webhook') = (secret_sealed IS NOT NULL))
);

CREATE TABLE IF NOT EXISTS uptime_alert_deliveries (
    id               UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    target_id        UUID NOT NULL REFERENCES uptime_alert_targets(id) ON DELETE CASCADE,
    dedup_key        TEXT NOT NULL,
    event            TEXT NOT NULL CHECK (event IN ('check.down', 'check.up')),
    facts            JSONB NOT NULL,
    attempts         INT NOT NULL DEFAULT 0,
    next_attempt_at  TIMESTAMPTZ NOT NULL DEFAULT now(),
    state            TEXT NOT NULL DEFAULT 'pending' CHECK (state IN ('pending', 'sent', 'dead')),
    last_status      INT,
    last_error       TEXT,
    created_at       TIMESTAMPTZ NOT NULL DEFAULT now(),
    sent_at          TIMESTAMPTZ,
    UNIQUE (target_id, dedup_key)
);

CREATE INDEX IF NOT EXISTS uptime_alert_deliveries_due ON uptime_alert_deliveries (next_attempt_at) WHERE state = 'pending';
CREATE INDEX IF NOT EXISTS uptime_alert_deliveries_old ON uptime_alert_deliveries (created_at) WHERE state <> 'pending';
