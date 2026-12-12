-- 162: org-deletion tombstones (F-D3, 25-08-2026).
--
-- Pulse has NO organizations table (dropped in 019) and no org FK on any
-- table — org cleanup is app-layer by construction, and two defects compounded:
-- the delete handler never removed the organization_members/organization_roles
-- mirrors or api_keys, and EnsureMembership RE-CREATES a member row (and the
-- builtin roles behind it) from any still-valid session JWT whenever the lookup
-- misses — 15m access / 30d refresh tokens mean a cleaned mirror simply grows
-- back. Measured 25-08-2026: 14 orphaned mirror org ids (5 at the morning
-- census; the day's E2E org deletions manufactured 9 more — live proof).
--
-- The tombstone is the durable "this org is gone" fact pulse can own: the
-- delete handler writes it FIRST (closing the resurrection race during the
-- delete itself), EnsureMembership refuses to self-heal a tombstoned org, and
-- repeat delete webhooks become idempotent 204s. It is also the anchor a
-- future id↔pulse reconcile loop can converge on (§3.9 proposal).
CREATE TABLE IF NOT EXISTS deleted_organizations (
    organization_id UUID PRIMARY KEY, -- ciphera-id org id (no cross-DB FK, as everywhere)
    deleted_at      TIMESTAMPTZ NOT NULL DEFAULT NOW()
);
