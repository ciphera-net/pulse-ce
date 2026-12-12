-- * Migration 025: Org audit log (who did what and when; immutable, append-only)
-- * org_id references ciphera-id organizations; no FK in Pulse DB
CREATE TABLE IF NOT EXISTS org_audit_log (
    id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    org_id UUID NOT NULL,
    actor_id UUID,
    action TEXT NOT NULL,
    resource_type TEXT NOT NULL,
    resource_id TEXT,
    occurred_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    payload JSONB
);

CREATE INDEX IF NOT EXISTS idx_org_audit_log_org_occurred ON org_audit_log(org_id, occurred_at DESC);
