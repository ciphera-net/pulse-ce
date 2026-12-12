-- 199: organization_invite_links (PULSE-92 Phase 5, 28-09-2026).
--
-- Design: an internal note §5 (context: §3, §6, §9).
-- Ported from ciphera-id's migrations 054 (create), 056 (drop the NOT NULL/ON DELETE SET NULL
-- contradiction on created_by) and 057 (rehash after a keying-scheme change) — collapsed into one
-- file here because there is nothing to carry forward: the Q3 ruling (26-09-2026) is to remove
-- all 5 and import none. This table starts EMPTY. Ciphera ID's five live invite links simply stop
-- working at cutover and are not shown anywhere as revoked; their owners create new ones in Pulse.
--
-- code_hash / code_encrypted: the raw code is never stored. code_hash is an HMAC-SHA256 lookup key
-- (INVITE_LINK_HMAC_KEY), code_encrypted is the same code under AES-256-GCM (INVITE_LINK_ENCRYPTION_KEY)
-- so an owner/admin can recover the shareable URL later — two NEW Pulse keys, never id-backend's
-- shared ENCRYPTION_KEY (§5, §6 decision 8).
--
-- role has NO 'owner' option here, unlike ciphera-id's schema — a deliberate Phase 5 narrowing (the
-- build spec's route table), not an omission: Pulse enforces exactly one owner per team via the
-- guarded transfer transaction (organization_transfer.go), and an accepted owner-role invite link
-- would be a second, ungated way to create a second owner. Only admin and member links exist.
--
-- created_by is nullable from the start (folding in migration 056's fix) and carries no foreign key:
-- Pulse holds no local users table — people live in ciphera-id — so there is nothing to reference and
-- nothing that could ever null it out from underneath a row. It is scanned as a nullable pointer on
-- the Go side, closing the latent NULL-scan bug the build spec's map flagged in ciphera-id's own
-- struct (a plain non-pointer string that a NULL created_by would fail to scan into).
--
-- revoked_at is new versus ciphera-id's shape: DELETE /invite-links/:linkId sets is_active=false AND
-- revoked_at=now() together, so a revoked link's own row says when, not only that.
--
-- INDEXES. idx_invite_links_org_active serves the list route and the per-org active-link cap (25,
-- MaxInviteLinksPerOrg); idx_invite_links_code_active serves the public preview and accept lookups —
-- both partial on is_active, same shape id-backend used, because a revoked or long-expired link
-- should not cost either query anything once it drops out of "active".
--
-- FAST: the table is new and empty; no rewrite of anything else.
--
-- ROLLBACK. rollback/199_organization_invite_links.sql drops the table. Safe: nothing else
-- references it (organizations' own ON DELETE CASCADE points AT this table, not the reverse).

SET lock_timeout = '5s';

CREATE TABLE IF NOT EXISTS organization_invite_links (
    id              UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    organization_id UUID NOT NULL REFERENCES organizations(id) ON DELETE CASCADE,
    code_hash       TEXT UNIQUE NOT NULL,
    code_encrypted  TEXT NOT NULL,
    name            TEXT NOT NULL DEFAULT '',
    role            TEXT NOT NULL DEFAULT 'member'
                    CHECK (role IN ('admin', 'member')),
    metadata        JSONB,
    max_uses        INTEGER,
    use_count       INTEGER NOT NULL DEFAULT 0,
    expires_at      TIMESTAMPTZ NOT NULL,
    created_by      UUID,
    is_active       BOOLEAN NOT NULL DEFAULT TRUE,
    created_at      TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    revoked_at      TIMESTAMPTZ
);

CREATE INDEX IF NOT EXISTS idx_invite_links_org_active
    ON organization_invite_links(organization_id)
    WHERE is_active = TRUE;

CREATE INDEX IF NOT EXISTS idx_invite_links_code_active
    ON organization_invite_links(code_hash)
    WHERE is_active = TRUE;

COMMENT ON TABLE organization_invite_links IS
    'Pulse-owned invite links (PULSE-92 Phase 5). Starts empty by owner ruling — ciphera-id''s five live links at cutover were not migrated. code_hash/code_encrypted are keyed with INVITE_LINK_HMAC_KEY/INVITE_LINK_ENCRYPTION_KEY, never ciphera-id''s ENCRYPTION_KEY. role excludes owner on purpose: Pulse enforces exactly one owner per team.';

COMMENT ON COLUMN organization_invite_links.created_by IS
    'Nullable, no foreign key — Pulse holds no local users table. Always set to the creating user''s id today; nullable purely for parity with a future writer that cannot resolve one.';
