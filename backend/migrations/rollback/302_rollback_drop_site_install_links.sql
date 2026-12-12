-- Rollback for 302_drop_site_install_links.sql. Recreates the EMPTY site_install_links with the definition migration
-- 293 gave it, which equals production's (pg_dump --schema-only of the live table, 06-12-2026 23:2x UTC: columns,
-- defaults, the identity column, the five checks, the primary key, the unique token hash, both indexes and the foreign
-- key to sites). It held no rows when 302 dropped it, so recreating it empty restores everything it had. Its grants
-- come from the schema's default privileges, as they did for 293. Nothing in the code reads or writes it: bringing the
-- install links back is a revert of pulse-backend#1483 (and of pulse#1222 for the page), not this file.
--
-- USAGE (manual, never applied by cmd/migrate):
--   psql -d your_database -f migrations/rollback/302_rollback_drop_site_install_links.sql
SET lock_timeout = '5s';

BEGIN;

CREATE TABLE IF NOT EXISTS site_install_links (
    id         UUID        PRIMARY KEY DEFAULT gen_random_uuid(),
    seq        BIGINT      GENERATED ALWAYS AS IDENTITY,
    site_id    UUID        NOT NULL REFERENCES sites (id) ON DELETE CASCADE,
    token_hash TEXT        NOT NULL UNIQUE CHECK (char_length(token_hash) = 64),
    token_enc  BYTEA,
    created_at TIMESTAMPTZ NOT NULL,
    expires_at TIMESTAMPTZ NOT NULL,
    ended_at   TIMESTAMPTZ,
    ended_why  TEXT        CHECK (ended_why IN ('replaced', 'revoked')),
    CONSTRAINT site_install_links_life CHECK (expires_at > created_at),
    CONSTRAINT site_install_links_end CHECK ((ended_at IS NULL) = (ended_why IS NULL)),
    CONSTRAINT site_install_links_sealed CHECK ((ended_at IS NULL) = (token_enc IS NOT NULL))
);

CREATE UNIQUE INDEX IF NOT EXISTS uq_site_install_links_open
    ON site_install_links (site_id)
    WHERE ended_at IS NULL;

CREATE INDEX IF NOT EXISTS idx_site_install_links_site
    ON site_install_links (site_id, seq DESC);

COMMENT ON TABLE site_install_links IS
    'Private links to a site''s install page (/install/<token>). The token is stored as its SHA-256 (token_hash) and sealed (token_enc, NULL once the link has ended). At most one link a site that has not ended; an ended row is kept at least 30 days, so its page can say the link is no longer valid, and is deleted when the site''s next link is made after that. seq is the order the rows were made in. Nothing about who opens a link is stored.';

COMMIT;
