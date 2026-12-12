-- 289_site_key.sql: every site gets a key its tracking script can carry (ruled 02-12-2026, R11; design
-- an internal note).
--
-- Until now ingest knew a site by its address alone: the event's claimed domain, or its www twin. A tag that names
-- another address than the site's (auto-detected on a subdomain, set by a plugin from the platform's own address,
-- pasted before the site's address was corrected) lost every visit, and nothing could say which site the visit was
-- meant for. site_key is a second name for the site: the tag carries it beside the address (data-site-key="..."),
-- and it stays the same when the address changes.
--
-- 🔑 It is NOT a secret. It stands in the page source of the site it belongs to, like the address beside it, and it
-- grants nothing: ingest still admits a visit by the page's own address (api.CreateEventHandler). So it never
-- rotates, and nothing may treat it as proof of anything.
--
-- 🔑 The DEFAULT writes the key, on purpose. Every way a site row is made (database.CreateSite, the demo site's
-- provisioning, the test helpers, anything added later) gets a key with no code of its own, and this ADD COLUMN gives
-- each EXISTING row its own value: a volatile default is evaluated per row when the column is added (proven on
-- Postgres 16.14 against 5,000 existing rows, 03-12-2026: 5,000 distinct keys). 16 characters of 0-9a-f are 64 random
-- bits. A collision is an INSERT that fails on sites_site_key_key, never two sites with one key.
--
-- 🔴 LOCK. A volatile default REWRITES the table under an ACCESS EXCLUSIVE lock, where 269's nullable column did not.
-- `sites` holds one row per site (52 rows, 1.8 MB on 03-12-2026), so the rewrite takes milliseconds. Behind a long
-- reader the lock would queue every request that touches a site, so lock_timeout bounds the wait as 230 and 269 do:
-- after 5 s the migration gives up, its transaction rolls back with nothing changed, and the deploy fails visibly to
-- be retried.
--
-- The binary of the commit before this one runs unchanged against the new column (it selects named columns, and its
-- INSERTs take the default), so pods of both builds serve during the rollout.
--
-- ROLLBACK: rollback/289_rollback_site_key.sql (the binary reverted first: every whole-site read selects the column).
SET LOCAL lock_timeout = '5s';

ALTER TABLE sites ADD COLUMN IF NOT EXISTS site_key text NOT NULL
    DEFAULT substr(md5(gen_random_uuid()::text), 1, 16)
    CONSTRAINT sites_site_key_format CHECK (site_key ~ '^[0-9a-f]{16}$');

DO $$
BEGIN
    IF NOT EXISTS (
        SELECT 1 FROM pg_constraint WHERE conname = 'sites_site_key_key' AND conrelid = 'public.sites'::regclass
    ) THEN
        ALTER TABLE sites ADD CONSTRAINT sites_site_key_key UNIQUE (site_key);
    END IF;
END
$$;

COMMENT ON COLUMN sites.site_key IS
    'The site''s key for ingest: 16 characters of 0-9a-f, written by this column''s DEFAULT. The tracking script''s tag carries it beside the address (data-site-key). Not a secret and proof of nothing: it stands in the site''s page source.';
