-- 290_site_script_sightings.sql: where a site's tracking script ran when its visit was refused (design
-- an internal note, section 3.5).
--
-- Ingest refuses a visit whose page is outside the site's own address tree, and until now that left nothing a site's
-- team could be shown: a tag pasted on the wrong domain, on a staging host or on a developer's own computer all looked
-- like a tag that was never installed. A row here is one host a site's tag was seen on while its visits were refused:
-- the host of the page (from the request's Origin, else its Referer), when it was first and last seen, and how many
-- refused events named it. The install status reads it (GET /sites/:id/install-status, seen_on).
--
-- 🔑 A row is a HINT, never a fact. The host is whatever a request says: anybody can post an event that names a site
-- and any Origin. Nothing may act on a row without checking the address itself first.
--
-- 🔑 No visitor is in it: a hostname, two instants and a count. No address of a visitor, no page path, no browser.
--
-- BOUNDED by its writer (internal/sitesightings): a valid hostname of at most 253 characters, at most 8 hosts a site
-- (the most recently seen stay), and rows not seen for 30 days are deleted by the same package.
--
-- kind is 'local' for a page on the person's own machine or network (localhost, a loopback or private address, a
-- name ending in .localhost, .local or .test) and 'other' for everything else.
--
-- site_id REFERENCES sites ON DELETE CASCADE, as site_ingest_drops (166), which is written the same way: the rows go
-- with the site. The writer skips a site that no longer exists, so one deleted site cannot fail a whole batch.
--
-- LOCK: one new table. Its REFERENCES sites takes a brief SHARE ROW EXCLUSIVE lock on sites, bounded by the
-- lock_timeout below (as 271).
--
-- OWNER: the migrating role (pulse_owner in production); pulse-backend's runtime credential gets SELECT, INSERT,
-- UPDATE and DELETE from pulse_owner's default privileges on public tables, as for 283's table. No grant of its own.
--
-- ROLLBACK: rollback/290_rollback_site_script_sightings.sql (the binary reverted first).
SET LOCAL lock_timeout = '5s';

CREATE TABLE IF NOT EXISTS site_script_sightings (
    site_id       UUID        NOT NULL REFERENCES sites (id) ON DELETE CASCADE,
    host          TEXT        NOT NULL CHECK (char_length(host) BETWEEN 1 AND 253),
    kind          TEXT        NOT NULL CHECK (kind IN ('other', 'local')),
    first_seen_at TIMESTAMPTZ NOT NULL,
    last_seen_at  TIMESTAMPTZ NOT NULL,
    events        BIGINT      NOT NULL CHECK (events > 0),
    PRIMARY KEY (site_id, host),
    CONSTRAINT site_script_sightings_seen_order CHECK (last_seen_at >= first_seen_at)
);

-- The 30-day purge reads by last_seen_at.
CREATE INDEX IF NOT EXISTS idx_site_script_sightings_last_seen ON site_script_sightings (last_seen_at);

DO $$
BEGIN
    IF obj_description('public.site_script_sightings'::regclass, 'pg_class') IS NULL THEN
        COMMENT ON TABLE site_script_sightings IS
            'Hosts a site''s tracking script was seen on while ingest refused its visits (the page is outside the site''s address tree): host, first and last seen, refused events. A hint for the install status, never a fact: the host is whatever a request said. At most 8 hosts a site, kept 30 days; no visitor data.';
    END IF;
END
$$;
