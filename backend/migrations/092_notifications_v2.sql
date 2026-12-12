-- * Event + Receipt notifications model (privacy revamp 2026-04-15)
-- * Design: an internal note

-- The thing that happened. Write-once, typed, retention-bounded.
CREATE TABLE IF NOT EXISTS notification_events (
    id              UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    organization_id UUID NOT NULL,  -- ciphera-id org_id (no cross-DB FK; org-delete cleanup is app-layer)
    type            TEXT NOT NULL,
    payload         JSONB NOT NULL,
    link_url        TEXT,
    link_label_key  TEXT,
    created_at      TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    expires_at      TIMESTAMPTZ NOT NULL
);

CREATE INDEX IF NOT EXISTS idx_notif_events_org_created
    ON notification_events (organization_id, created_at DESC);
CREATE INDEX IF NOT EXISTS idx_notif_events_expiry
    ON notification_events (expires_at);
CREATE INDEX IF NOT EXISTS idx_notif_events_org_type
    ON notification_events (organization_id, type);

-- Per-user relationship to events. user_id references auth-service user UUID.
CREATE TABLE IF NOT EXISTS notification_receipts (
    user_id       UUID NOT NULL,
    event_id      UUID NOT NULL REFERENCES notification_events(id) ON DELETE CASCADE,
    delivered_at  TIMESTAMPTZ,
    read_at       TIMESTAMPTZ,
    PRIMARY KEY (user_id, event_id)
);

CREATE INDEX IF NOT EXISTS idx_notif_receipts_user_unread
    ON notification_receipts (user_id)
    WHERE read_at IS NULL;

-- Per-channel delivery audit.
CREATE TABLE IF NOT EXISTS notification_deliveries (
    id            UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    receipt_user  UUID NOT NULL,
    receipt_event UUID NOT NULL,
    channel       TEXT NOT NULL,
    sent_at       TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    status        TEXT NOT NULL,
    FOREIGN KEY (receipt_user, receipt_event)
        REFERENCES notification_receipts(user_id, event_id) ON DELETE CASCADE
);

CREATE INDEX IF NOT EXISTS idx_notif_deliveries_receipt
    ON notification_deliveries (receipt_user, receipt_event);

-- Per-user delivery preferences.
CREATE TABLE IF NOT EXISTS notification_preferences (
    user_id             UUID PRIMARY KEY,
    delivery_modes      JSONB NOT NULL DEFAULT '{}'::jsonb,
    quiet_hours_start   TIME,
    quiet_hours_end     TIME,
    timezone            TEXT,
    digest_time         TIME NOT NULL DEFAULT '09:00',
    retention_overrides JSONB NOT NULL DEFAULT '{}'::jsonb,
    updated_at          TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

-- Org-level webhook destinations.
CREATE TABLE IF NOT EXISTS notification_webhooks (
    id                UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    organization_id   UUID NOT NULL,  -- ciphera-id org_id (no cross-DB FK)
    url_ciphertext    BYTEA NOT NULL,
    url_nonce         BYTEA NOT NULL,
    url_key_version   SMALLINT NOT NULL,
    label             TEXT,
    subscribed_types  TEXT[] NOT NULL,
    enabled           BOOLEAN NOT NULL DEFAULT TRUE,
    created_by        UUID NOT NULL,
    created_at        TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

CREATE INDEX IF NOT EXISTS idx_notif_webhooks_org
    ON notification_webhooks (organization_id);

-- Org-level category enablement.
CREATE TABLE IF NOT EXISTS notification_category_settings (
    organization_id UUID NOT NULL,  -- ciphera-id org_id (no cross-DB FK)
    category        TEXT NOT NULL,
    enabled         BOOLEAN NOT NULL DEFAULT TRUE,
    updated_at      TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    PRIMARY KEY (organization_id, category)
);
