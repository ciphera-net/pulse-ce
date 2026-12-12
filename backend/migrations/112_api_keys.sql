-- Migration 112: API keys for the public read API
--
-- Greenfield: no key/token/PAT table has ever existed here. Every prior `api_key`
-- in this schema is a third-party credential Pulse *consumes* (Bunny, Mollie,
-- Odoo, PageSpeed); this is the first credential Pulse *issues*.
--
-- Storage: key_hash is an UNSALTED SHA-256 of the full token.
--
--   A per-key salt is the right call for a human-chosen password and the wrong one
--   here. Salt defends against precomputation over a small input space; the token
--   is 128 bits of CSPRNG output, so there is no dictionary to precompute and no
--   rainbow table to build. What a per-key salt would cost is the O(1) lookup: the
--   auth middleware runs on every request and must find the row from the presented
--   token alone, which an unsalted digest gives via the unique index below. bcrypt
--   is likewise wrong for the same reason in reverse — it would put a deliberate
--   CPU burn on the hot path of every API request to protect an input that cannot
--   be guessed. (Contrast the site-password check in auth_helper.go, where bcrypt
--   is correct precisely because that input IS human-chosen.)
--
-- Scope: scope_all_sites and site_ids are kept coherent by a CHECK rather than by
-- convention. "Empty array means all sites" would be a sentinel value, and the one
-- place we must not have a magic value is the column that decides which tenant's
-- data a credential can read. Org-wide access is an explicit true, never an
-- absence.
--
-- expires_at is NOT NULL on purpose: there is no "never expires" option. A
-- credential with no end date is one nobody ever revisits.
--
-- last_used_at is nullable and means exactly "never used" when NULL — not a zero
-- timestamp, not the creation date.

CREATE TABLE IF NOT EXISTS api_keys (
    id                 UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    organization_id    UUID NOT NULL,
    created_by_user_id UUID NOT NULL,

    -- * Human label shown in the key list ("Grafana", "warehouse sync").
    name               TEXT NOT NULL,

    -- * SHA-256 of the full presented token. Unique so auth is a single indexed
    -- * lookup, and so the same token can never be registered twice.
    key_hash           BYTEA NOT NULL,

    -- * Non-secret display parts. key_prefix carries the environment marker
    -- * (pulse_sk_live / pulse_sk_test); key_last4 lets a key be told apart in a
    -- * list without being retrievable. The full token is shown exactly once, at
    -- * creation, and is not recoverable afterwards.
    key_prefix         TEXT NOT NULL,
    key_last4          TEXT NOT NULL,

    -- * Permissions come from a real org role, so the key resolves through the
    -- * SAME cached permissions.Resolver as a human principal (RequirePermission
    -- * Path 1). RESTRICT rather than CASCADE: deleting a role that still has live
    -- * credentials attached must be a deliberate act, not a silent revocation.
    role_id            UUID NOT NULL REFERENCES organization_roles(id) ON DELETE RESTRICT,

    -- * Site scope. Per-site is the default; org-wide is an explicit opt-in.
    scope_all_sites    BOOLEAN NOT NULL DEFAULT FALSE,
    site_ids           UUID[]  NOT NULL DEFAULT '{}',

    expires_at         TIMESTAMPTZ NOT NULL,
    last_used_at       TIMESTAMPTZ,
    revoked_at         TIMESTAMPTZ,
    created_at         TIMESTAMPTZ NOT NULL DEFAULT NOW(),

    CONSTRAINT api_keys_scope_coherent CHECK (
        (scope_all_sites AND cardinality(site_ids) = 0)
        OR (NOT scope_all_sites AND cardinality(site_ids) > 0)
    )
);

-- * Auth path: one indexed lookup by digest.
CREATE UNIQUE INDEX IF NOT EXISTS idx_api_keys_hash ON api_keys (key_hash);

-- * Key-management UI: list an org's keys, newest first.
CREATE INDEX IF NOT EXISTS idx_api_keys_org ON api_keys (organization_id, created_at DESC);

-- * Per-org active-key cap is enforced in the application, which can return a
-- * useful error; this partial index makes the count cheap.
CREATE INDEX IF NOT EXISTS idx_api_keys_org_active
    ON api_keys (organization_id)
    WHERE revoked_at IS NULL;
