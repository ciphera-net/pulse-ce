-- Migration 113: per-request usage log for API keys
--
-- Why this is a table and not a log line: PrivacyLogger deliberately redacts the
-- client IP, org_audit_log records only mutations, and AuthMiddleware records
-- nothing. That is correct for a privacy-first product and it means there is no
-- trail to fall back on. Without this table, the honest answer to "our key leaked
-- — did anyone else pull our data, and what?" is "we don't know", which under
-- GDPR Art. 33 is a breach we could not scope.
--
-- Deliberately NOT org_audit_log: different volume (one row per API request vs one
-- per org mutation), different retention, and different reader — this is surfaced
-- to the customer so they can audit their own keys, whereas the audit log is
-- operator-facing.
--
-- Writes are asynchronous and off the request hot path. A dropped usage row must
-- never fail a customer's request, so the application treats insertion as
-- best-effort; the trail is for forensics and customer visibility, not billing.
-- (Quota accounting lives in Redis, which is authoritative for enforcement.)
--
-- Not partitioned. Phase 1 exposes two export endpoints on a per-plan unit budget,
-- so volume is bounded well below what would justify it. Revisit if the read API
-- surface grows: the access pattern here is append-mostly with time-ordered reads,
-- which partitions cleanly by occurred_at when it matters.

CREATE TABLE IF NOT EXISTS api_key_usage (
    id              BIGSERIAL PRIMARY KEY,

    -- * CASCADE so deleting an organization takes its trail with it. Normal
    -- * operation revokes a key (revoked_at) rather than deleting the row, so
    -- * revocation preserves history — which is the case forensics actually needs.
    api_key_id      UUID NOT NULL REFERENCES api_keys(id) ON DELETE CASCADE,

    organization_id UUID NOT NULL,

    -- * Nullable: not every request is site-scoped (e.g. GET /v1/sites).
    site_id         UUID,

    -- * Route template, not the raw path — no IDs, no query string, nothing that
    -- * could carry a secret into a second store.
    endpoint        TEXT NOT NULL,

    status          SMALLINT NOT NULL,

    -- * Nullable rather than 0: "we did not record a row count for this request"
    -- * and "this request returned zero rows" are different facts and a customer
    -- * auditing a suspected leak needs to tell them apart.
    row_count       INTEGER,
    cost_units      INTEGER,

    occurred_at     TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

-- * Customer-facing "what has this key been doing", newest first.
CREATE INDEX IF NOT EXISTS idx_api_key_usage_key
    ON api_key_usage (api_key_id, occurred_at DESC);

-- * Org-wide view across all keys, and the scan a retention job walks.
CREATE INDEX IF NOT EXISTS idx_api_key_usage_org
    ON api_key_usage (organization_id, occurred_at DESC);
