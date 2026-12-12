-- 274_saved_filters.sql: the filter sets a team saves under a name on a site and puts back later.
--
-- saved_filters  one row per saved set. filters is the dashboard's `filters` query string as the client built it
--                (for example 'v2:country|is|NO,device|is|mobile'); the API checks it with the parser the stats
--                routes use before it is stored. The set belongs to the team through its site, like funnels and
--                goals, so no user id is kept. Names are unique per site ignoring case. A site holds at most 50
--                (the API enforces it; funnels do the same).
--
-- RESET AND DELETE: a saved set is configuration, not collected data, so a site's analytics reset keeps it; the
-- site cascade removes it.
--
-- LOCK: the new table takes a brief SHARE ROW EXCLUSIVE lock on sites for its foreign key, bounded below.
--
-- OWNER: the migrating role (pulse_owner in production); the runtime credential gets its privileges from
-- pulse_owner's default privileges on public tables. No grant of its own.
--
-- ROLLBACK: rollback/274_rollback_saved_filters.sql (the binary reverted first).

SET lock_timeout = '5s';

CREATE TABLE IF NOT EXISTS saved_filters (
    id         UUID        PRIMARY KEY DEFAULT gen_random_uuid(),
    site_id    UUID        NOT NULL REFERENCES sites (id) ON DELETE CASCADE,
    name       TEXT        NOT NULL CHECK (char_length(name) BETWEEN 1 AND 60),
    filters    TEXT        NOT NULL CHECK (char_length(filters) BETWEEN 1 AND 2000),
    created_at TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE UNIQUE INDEX IF NOT EXISTS saved_filters_site_name_key ON saved_filters (site_id, lower(name));
CREATE INDEX IF NOT EXISTS idx_saved_filters_site_created ON saved_filters (site_id, created_at DESC);

COMMENT ON TABLE saved_filters IS
    'A filter set a team saved under a name on a site (the dashboard''s filters query string). Team-owned through the site: no user id. At most 50 per site, names unique per site ignoring case.';
