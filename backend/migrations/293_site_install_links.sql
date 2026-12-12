-- 293_site_install_links.sql: the private link to a site's install page (design
-- an internal note, section 3.1).
--
-- A site's team can hand out one link, https://pulse.ciphera.net/install/<token>, to whoever puts the tracking
-- script on the site. The page behind it shows that site's tag, its platform's steps and whether it is installed,
-- without an account. A row here is one such link.
--
-- token_hash / token_enc: the token (32 random bytes, base64url, as a report link's) is never stored in the clear.
-- token_hash is its SHA-256 hex, the anonymous route's lookup key. token_enc is the same token under AES-256-GCM
-- (internal/encryption with ENCRYPTION_KEY, as report_snapshots.token_enc), so a member who may edit the site can
-- be shown the link again without a new one being made, which would end the one already sent. It is NULLed the
-- moment the link ends: an ended link has no link to recover.
--
-- 🔑 ONE OPEN LINK A SITE, and every ended one stays as a row. A link ends when it is switched off ('revoked') or
-- when a new one takes its place ('replaced'); the partial unique index below lets a site have at most one link
-- that has not ended, whatever two requests do at the same moment. (The writers themselves go one at a time for a
-- site, under an advisory lock of the site's own, database.lockSiteInstallLinksTx; the index is the table's rule
-- for any writer that did not take it.) The ended rows stay because the page answers a
-- link that once worked differently from one nobody ever had (410 "ask for a new link", not 404), and that takes
-- the ended token's hash. A hash of 256 random bits says nothing about its token. The writer deletes a site's
-- rows that ended more than 30 days ago whenever it makes that site a new link (database.MintSiteInstallLink), so
-- the table stays small without a job of its own. A site that makes no further link keeps its ended rows.
--
-- seq: the order the rows were made in, from the table's own counter. Which row is "the site's link" (the open
-- one, else the one made last) is read from it and never from a time: a row's times come from the clock of the
-- server that wrote it, and two servers' clocks need not agree. An identity column, so the runtime credential
-- needs no grant on a sequence of its own.
--
-- expires_at: a link lives 30 days from the moment it is made. An expired link is still the site's open row, with
-- its sealed token, until a new one is made or it is switched off; the reader applies the expiry.
--
-- 🔑 No person is in it. Opening a link writes nothing here, and nothing anywhere that names the link or its site:
-- no visitor, no viewer, no count of openings. (As for every request of the API, the request log gets a line, with
-- the token taken out, and the limit per address counts under a hash of the address.) Who made or switched off a
-- link is in the team's own audit log (site_install_link_created, site_install_link_revoked), not in a table that
-- serves a page without an account.
--
-- No team column either, on purpose: the team is the site's (sites.organization_id), read with the site at every
-- request, so the two can never disagree.
--
-- site_id REFERENCES sites ON DELETE CASCADE, as site_script_sightings (290): the rows go with the site.
--
-- LOCK: one new table. Its REFERENCES sites takes a brief SHARE ROW EXCLUSIVE lock on sites, bounded by the
-- lock_timeout below (as 290).
--
-- OWNER: the migrating role (pulse_owner in production); pulse-backend's runtime credential gets SELECT, INSERT,
-- UPDATE and DELETE from pulse_owner's default privileges on public tables, as for 290's table. No grant of its own.
--
-- ROLLBACK: rollback/293_rollback_site_install_links.sql (the binary reverted first).
SET LOCAL lock_timeout = '5s';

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
    -- Ended and its reason come and go together.
    CONSTRAINT site_install_links_end CHECK ((ended_at IS NULL) = (ended_why IS NULL)),
    -- An open link keeps its sealed token, an ended one keeps none.
    CONSTRAINT site_install_links_sealed CHECK ((ended_at IS NULL) = (token_enc IS NOT NULL))
);

-- At most one link a site that has not ended. The writer's reads go through it too (the site's open link).
CREATE UNIQUE INDEX IF NOT EXISTS uq_site_install_links_open
    ON site_install_links (site_id)
    WHERE ended_at IS NULL;

-- Every reading of a site's rows that the index above cannot serve: the link made last (the state "off"), the
-- writer's delete of long-ended rows, and the rows that go with a deleted site (the foreign key's own delete).
CREATE INDEX IF NOT EXISTS idx_site_install_links_site
    ON site_install_links (site_id, seq DESC);

DO $$
BEGIN
    IF obj_description('public.site_install_links'::regclass, 'pg_class') IS NULL THEN
        COMMENT ON TABLE site_install_links IS
            'Private links to a site''s install page (/install/<token>). The token is stored as its SHA-256 (token_hash) and sealed (token_enc, NULL once the link has ended). At most one link a site that has not ended; an ended row is kept at least 30 days, so its page can say the link is no longer valid, and is deleted when the site''s next link is made after that. seq is the order the rows were made in. Nothing about who opens a link is stored.';
    END IF;
END
$$;
