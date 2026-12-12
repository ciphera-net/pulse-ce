-- 192: the Pulse Analytics MCP authorization server (24-09-2026, PULSE-41).
--
-- Pulse is the OAuth authorization server for its own MCP resource (ruling
-- D1): a customer connects Claude, ChatGPT, Cursor, VS Code, Copilot Studio or Le
-- Chat by signing in to Pulse and approving a CONNECTION to one organisation and
-- some of its sites. Design: an internal note §3;
-- threat model: an internal note
--
-- Three tables and one column:
--
--   mcp_clients  the OAuth clients: a CIMD document fetched from claude.ai or
--                chatgpt.com (a CACHE of that document), a client registered
--                through constrained DCR, or a client pre-registered in code.
--   mcp_grants   a connection: one user's approval of one client for one
--                organisation and a site scope. Revoking it disconnects the
--                assistant — every token dies on its next use, because every
--                use looks the grant up.
--   mcp_tokens   access (1 h) and refresh (30 d, rotated on every use) tokens,
--                stored as the SHA-256 of the token (the api_keys rationale,
--                migration 112: 128 bits of CSPRNG input, one indexed lookup).
--   api_key_usage.mcp_grant_id   usage rows written by a connection.
--
-- AUTHORIZATION CODES AND PENDING REQUESTS ARE NOT HERE: they live in Redis
-- (10 min and 120 s), consumed with GETDEL, and never touch Postgres.
--
-- ROLLBACK. rollback/192_mcp_oauth.sql drops all of this. Only safe while no
-- customer has connected an assistant: dropping mcp_grants disconnects them all.

SET lock_timeout = '5s';

CREATE TABLE IF NOT EXISTS mcp_clients (
    -- * A CIMD client's id IS its https URL; a DCR client's is minted here; a
    -- * pre-registered client's is fixed in code (internal/api/mcp_clients.go).
    client_id     TEXT PRIMARY KEY CHECK (length(client_id) BETWEEN 1 AND 512),
    kind          TEXT NOT NULL CHECK (kind IN ('cimd', 'dcr', 'preregistered')),
    -- * Shown on the consent screen: as VERIFIED for cimd and preregistered, as
    -- * "named itself" for dcr (a DCR client chooses its own name).
    client_name   TEXT NOT NULL CHECK (length(client_name) BETWEEN 1 AND 200),
    redirect_uris TEXT[] NOT NULL CHECK (cardinality(redirect_uris) BETWEEN 1 AND 20),
    verified      BOOLEAN NOT NULL,
    -- * CIMD only: when the document was last fetched, and until when that copy
    -- * may be used (its Cache-Control, capped at 24 h). A failed or invalid fetch
    -- * is NEVER written here (draft-ietf-oauth-client-id-metadata-document §5.2).
    fetched_at    TIMESTAMPTZ,
    cache_until   TIMESTAMPTZ,
    created_at    TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    last_used_at  TIMESTAMPTZ,
    CONSTRAINT mcp_clients_cache_only_for_cimd CHECK (
        kind = 'cimd' OR (fetched_at IS NULL AND cache_until IS NULL)
    )
);

-- * The purge of DCR registrations that never produced a connection.
CREATE INDEX IF NOT EXISTS idx_mcp_clients_dcr_created
    ON mcp_clients (created_at) WHERE kind = 'dcr';

CREATE TABLE IF NOT EXISTS mcp_grants (
    id               UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    organization_id  UUID NOT NULL,
    -- * The Ciphera ID user who approved it. Their membership and
    -- * integrations.manage are re-checked on EVERY /mcp call and every refresh
    -- * (threat model T16, D-TM4); losing either revokes the grant.
    user_id          UUID NOT NULL,
    -- * RESTRICT: a client with live connections is never deleted by the purge.
    client_id        TEXT NOT NULL REFERENCES mcp_clients (client_id) ON DELETE RESTRICT,
    -- * What the user saw when they approved: a later CIMD refresh or a DCR
    -- * client's own re-registration must not rename a connection after the fact.
    client_name      TEXT NOT NULL,
    client_verified  BOOLEAN NOT NULL,
    redirect_uri     TEXT NOT NULL,

    -- * The same coherent-scope rule as api_keys (migration 112): org-wide is an
    -- * explicit true, never an empty array — with one addition: a list emptied
    -- * because its sites were deleted is allowed ONLY on a revoked grant (the
    -- * sites-delete trigger below revokes it in the same statement).
    scope_all_sites  BOOLEAN NOT NULL,
    site_ids         UUID[] NOT NULL DEFAULT '{}',

    created_at       TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    last_used_at     TIMESTAMPTZ,
    -- * The refresh horizon: the expiry of the grant's current refresh token.
    -- * Every rotation moves it; 30 days idle and the connection lapses.
    expires_at       TIMESTAMPTZ NOT NULL,
    revoked_at       TIMESTAMPTZ,
    -- * Why it stopped working — shown in Connected apps and in the audit log.
    -- * The vocabulary is APPEND-ONLY: add values, never remove one.
    revoked_reason   TEXT CHECK (revoked_reason IN (
        'user',             -- disconnected in Settings → Connected apps
        'client',           -- the assistant called /oauth/revoke
        'member_removed',   -- the approving user left the organisation
        'permission_lost',  -- the approving user no longer holds integrations.manage
        'sites_deleted',    -- every site it could read was deleted
        'refresh_reuse',    -- a retired refresh token was presented (theft signal)
        'code_replay',      -- its authorization code was redeemed twice (theft signal)
        'replaced'          -- the same user connected the same app again
    )),

    CONSTRAINT mcp_grants_scope_coherent CHECK (
        (scope_all_sites AND cardinality(site_ids) = 0)
        OR (NOT scope_all_sites AND (cardinality(site_ids) > 0 OR revoked_at IS NOT NULL))
    ),
    CONSTRAINT mcp_grants_revoked_has_reason CHECK (
        (revoked_at IS NULL) = (revoked_reason IS NULL)
    )
);

-- * Connected apps: an organisation's connections, newest first.
CREATE INDEX IF NOT EXISTS idx_mcp_grants_org ON mcp_grants (organization_id, created_at DESC);
-- * Lifecycle hooks: a removed member's and an erased user's grants.
CREATE INDEX IF NOT EXISTS idx_mcp_grants_user ON mcp_grants (user_id, organization_id);
-- * The per-plan credential cap counts live grants beside live keys.
CREATE INDEX IF NOT EXISTS idx_mcp_grants_org_live ON mcp_grants (organization_id) WHERE revoked_at IS NULL;
CREATE INDEX IF NOT EXISTS idx_mcp_grants_client ON mcp_grants (client_id);
-- * ONE live connection per person, app and organisation. A reconnection
-- * REPLACES the prior grant (CreateMCPGrant); two redemptions racing (two tabs
-- * approved at once) are serialised by an advisory lock there, and this index
-- * is the invariant underneath it, so a path that forgets the lock fails
-- * loudly instead of leaving a second live grant against the credential cap.
CREATE UNIQUE INDEX IF NOT EXISTS uq_mcp_grants_live_per_user_client
    ON mcp_grants (organization_id, user_id, client_id) WHERE revoked_at IS NULL;
-- * The daily purge: a grant leaves 90 days after it was revoked or lapsed.
-- * COALESCE(revoked_at, expires_at) is exactly that moment, and the purge's
-- * WHERE says it the same way so this index is usable.
CREATE INDEX IF NOT EXISTS idx_mcp_grants_purge ON mcp_grants ((COALESCE(revoked_at, expires_at)));
-- * The sites-delete trigger finds scoped grants naming a site.
CREATE INDEX IF NOT EXISTS idx_mcp_grants_site_ids ON mcp_grants USING GIN (site_ids) WHERE NOT scope_all_sites;

CREATE TABLE IF NOT EXISTS mcp_tokens (
    token_hash     BYTEA PRIMARY KEY,
    grant_id       UUID NOT NULL REFERENCES mcp_grants (id) ON DELETE CASCADE,
    kind           TEXT NOT NULL CHECK (kind IN ('access', 'refresh')),
    expires_at     TIMESTAMPTZ NOT NULL,
    created_at     TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    -- * Refresh only. rotated_at/successor_hash record the exchange that retired
    -- * it; access_hash is the access token minted TOGETHER with it, so a pair
    -- * can be retired as one. revoked_at marks a token retired without being
    -- * exchanged (a superseded retry successor). Reuse of a rotated or revoked
    -- * refresh token outside the benign-retry window revokes the whole grant
    -- * (threat model T9, T9a, D-TM11).
    rotated_at     TIMESTAMPTZ,
    successor_hash BYTEA,
    access_hash    BYTEA,
    revoked_at     TIMESTAMPTZ,
    CONSTRAINT mcp_tokens_rotation_is_refresh_only CHECK (
        kind = 'refresh' OR (rotated_at IS NULL AND successor_hash IS NULL AND access_hash IS NULL)
    ),
    CONSTRAINT mcp_tokens_rotation_is_whole CHECK (
        (rotated_at IS NULL) = (successor_hash IS NULL)
    )
);

CREATE INDEX IF NOT EXISTS idx_mcp_tokens_grant ON mcp_tokens (grant_id, kind);
-- * The purge of long-expired tokens.
CREATE INDEX IF NOT EXISTS idx_mcp_tokens_expires ON mcp_tokens (expires_at);

-- * Usage rows written through a connection. Exactly one credential per row.
-- *
-- * ⚠️ EVERY statement on api_key_usage in this file is CATALOG-ONLY, on purpose.
-- * cmd/migrate runs a file as ONE transaction (see 125's header), and Postgres
-- * keeps the strongest lock a transaction has taken until it commits: an
-- * ALTER TABLE here takes ACCESS EXCLUSIVE, so a scan anywhere later in this
-- * file would run with reads AND writes of api_key_usage blocked behind it.
-- * api_key_usage is written on every public-API and /mcp call. So the two
-- * statements that scan it — VALIDATE of the constraints added NOT VALID
-- * below, and the partial index — are the FIRST statements of their own
-- * files, 193 and 194, where each gets its own weaker lock. The foreign key
-- * is added NOT VALID too: ADD COLUMN … REFERENCES validates by scanning.
-- * (Found by the M3 review, 24-09-2026; production then held 957 rows, so
-- * this is about the table it grows into, not the one it is.)
ALTER TABLE api_key_usage ALTER COLUMN api_key_id DROP NOT NULL;
ALTER TABLE api_key_usage ADD COLUMN IF NOT EXISTS mcp_grant_id UUID;
ALTER TABLE api_key_usage DROP CONSTRAINT IF EXISTS api_key_usage_mcp_grant_fk;
ALTER TABLE api_key_usage ADD CONSTRAINT api_key_usage_mcp_grant_fk
    FOREIGN KEY (mcp_grant_id) REFERENCES mcp_grants (id) ON DELETE CASCADE NOT VALID;
ALTER TABLE api_key_usage DROP CONSTRAINT IF EXISTS api_key_usage_one_credential;
ALTER TABLE api_key_usage ADD CONSTRAINT api_key_usage_one_credential
    CHECK (num_nonnulls(api_key_id, mcp_grant_id) = 1) NOT VALID;

-- * A deleted site leaves every grant that named it, whichever path deleted it:
-- * the dashboard's permanent delete, the soft-delete purger after its 7-day
-- * grace, an organisation's cascade, an orphan cleanup, or one not yet written.
-- * A trigger rather than a call in each path, because a path that forgets the
-- * call leaves a connection pointing at a site id that could — in principle —
-- * never resolve again, and "the list shows 2 sites" would be a lie.
-- *
-- * A grant whose list becomes EMPTY is revoked in the same statement
-- * (reason sites_deleted) and audited: a connection that can read nothing is
-- * over, and leaving it live would let it silently regain a site by id reuse
-- * that cannot happen today but costs nothing to rule out.
CREATE OR REPLACE FUNCTION mcp_grants_forget_deleted_site() RETURNS trigger
LANGUAGE plpgsql AS $$
DECLARE
    g RECORD;
BEGIN
    FOR g IN
        UPDATE mcp_grants
           SET site_ids = array_remove(site_ids, OLD.id),
               revoked_at = CASE
                   WHEN revoked_at IS NULL AND cardinality(array_remove(site_ids, OLD.id)) = 0 THEN NOW()
                   ELSE revoked_at END,
               revoked_reason = CASE
                   WHEN revoked_at IS NULL AND cardinality(array_remove(site_ids, OLD.id)) = 0 THEN 'sites_deleted'
                   ELSE revoked_reason END
         WHERE NOT scope_all_sites AND site_ids @> ARRAY[OLD.id]
        RETURNING id, organization_id, revoked_reason, revoked_at
    LOOP
        IF g.revoked_reason = 'sites_deleted' AND g.revoked_at = NOW() THEN
            INSERT INTO org_audit_log (id, org_id, actor_id, action, resource_type, payload)
            VALUES (substr(replace(gen_random_uuid()::text, '-', ''), 1, 12), g.organization_id, NULL,
                    'mcp_connection_revoked', 'mcp_connection',
                    jsonb_build_object('connection_id', g.id, 'reason', 'sites_deleted', 'site_id', OLD.id));
        END IF;
    END LOOP;
    RETURN OLD;
END;
$$;

DROP TRIGGER IF EXISTS sites_forget_in_mcp_grants ON sites;
CREATE TRIGGER sites_forget_in_mcp_grants
    AFTER DELETE ON sites
    FOR EACH ROW EXECUTE FUNCTION mcp_grants_forget_deleted_site();
