-- 318_site_connections.sql: the connections a platform app makes to a site (08-12-2026; "Connect to Pulse" in the
-- WordPress plugin, design an internal note §2.10, security review
-- an internal note).
--
-- A row is one connection: a WordPress site whose administrator pressed "Connect to Pulse", approved on Pulse, and
-- whose plugin swapped the one-time code for the site's key and a status token (POST /oauth/wordpress/token). The
-- status token reads that site's install status (GET /oauth/wordpress/status) and ends its own connection (POST
-- /oauth/wordpress/revoke), and nothing else anywhere.
--
-- token_hash: sha256 of the status token (128 random bits, prefix pulse_ws). The token itself is never stored; the
-- plugin holds the only copy. Unique: one connection per token.
--
-- 🔑 SEVERAL LIVE CONNECTIONS PER SITE: every subsite of a subdirectory network shares one host and connects to one
-- Pulse site, each with its own token. At most 10 live per site and platform: the writer revokes the oldest beyond
-- that with reason 'replaced' (database.CreateSiteConnection), under an advisory lock of the site's own.
--
-- No team column, on purpose: the team is the site's (sites.organization_id), read by a join, so the two can never
-- disagree. A team's deletion removes its sites, and the cascade removes the connections.
--
-- approved_by: the Ciphera ID user who approved; NULL once that person is erased (the erase step,
-- database.EraseSiteConnectionApprovers). A member who leaves the team changes nothing: the connection is the site's.
--
-- host: the host that connected, in the registered form, as the approval card showed it. plugin_version: the
-- plugin's version as it said at "Connect to Pulse", never a metric label.
--
-- revoked_at / revoked_reason: 'user' (ended from Pulse, DELETE /api/v1/sites/:id/connections/:connection_id),
-- 'plugin' (the plugin's Disconnect or uninstall), 'replaced' (the eleventh live connection), 'code_replay' (the code
-- was presented a second time). The vocabulary is append-only. Revoked rows are deleted 30 days after revoked_at by
-- the daily purge (retention.SiteConnectionsPurger).
--
-- LOCK: one new table. Its REFERENCES sites takes a brief SHARE ROW EXCLUSIVE lock on sites, bounded by the
-- lock_timeout below (as 290 and 293).
--
-- OWNER: the migrating role (pulse_owner in production); pulse-backend's runtime credential gets SELECT, INSERT,
-- UPDATE and DELETE from pulse_owner's default privileges on public tables. No restricted reader needs it.
--
-- ROLLBACK: rollback/318_rollback_site_connections.sql (the binary reverted first).
SET LOCAL lock_timeout = '5s';

CREATE TABLE IF NOT EXISTS site_connections (
    id             UUID        PRIMARY KEY DEFAULT gen_random_uuid(),
    -- The vocabulary is append-only. One table for every platform app that links to a site.
    platform       TEXT        NOT NULL CHECK (platform IN ('wordpress')),
    site_id        UUID        NOT NULL REFERENCES sites (id) ON DELETE CASCADE,
    -- The Ciphera ID user who approved. NULL once that person is erased.
    approved_by    UUID,
    -- The host that connected, in the registered form, as the card showed it.
    host           TEXT        NOT NULL CHECK (length(host) BETWEEN 1 AND 253),
    -- sha256 of the status token. The token itself is never stored.
    token_hash     BYTEA       NOT NULL CHECK (octet_length(token_hash) = 32),
    plugin_version TEXT        CHECK (plugin_version ~ '^[0-9]{1,3}(\.[0-9]{1,3}){1,3}$'),
    created_at     TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    last_used_at   TIMESTAMPTZ,
    revoked_at     TIMESTAMPTZ,
    revoked_reason TEXT        CHECK (revoked_reason IN ('user', 'plugin', 'replaced', 'code_replay')),
    CONSTRAINT site_connections_revoked_has_reason CHECK ((revoked_at IS NULL) = (revoked_reason IS NULL))
);

CREATE UNIQUE INDEX IF NOT EXISTS idx_site_connections_token ON site_connections (token_hash);
CREATE INDEX IF NOT EXISTS idx_site_connections_site_live
    ON site_connections (site_id, created_at DESC) WHERE revoked_at IS NULL;
CREATE INDEX IF NOT EXISTS idx_site_connections_revoked ON site_connections (revoked_at) WHERE revoked_at IS NOT NULL;
