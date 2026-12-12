-- 306_uptime_check_kinds.sql: what an uptime check asks, its own settings, and where it runs from (07-12-2026, the
-- Uptime module's phase 0; an internal note).
--
-- kind: the seven kinds the add check popup offers (round 6, R15): a page answers, a word on a page, an API's answer, a
-- port, a DNS record, a heartbeat the site's job sends, the domain's expiry. Every row written before this is a page
-- check, which is what the checker has always done, so the default keeps the 43 monitors in production as they are.
-- The checker runs only the kinds it knows (database.UptimeRunnableKinds); the others wait for their phase.
--
-- config: the kind's own settings (the word to find, the expected answer, the port, the record, the heartbeat's grace,
-- the domain's warning), validated by the API before it is written. A page check has none.
--
-- places: where the check runs from (gva Geneva, fra Frankfurt, iad Virginia). Every check runs from Geneva today, the
-- cluster's checker; a free team's checks stay there (ruling R33). The column holds what was chosen; the workers
-- for the other places arrive in phase 4, and until then a check is run from Geneva alone whatever it names.
--
-- The table holds a few dozen rows, so the defaults are written in place at once.
SET lock_timeout = '5s';

ALTER TABLE uptime_monitors
    ADD COLUMN IF NOT EXISTS kind TEXT NOT NULL DEFAULT 'page',
    ADD COLUMN IF NOT EXISTS config JSONB NOT NULL DEFAULT '{}'::jsonb,
    ADD COLUMN IF NOT EXISTS places TEXT[] NOT NULL DEFAULT '{gva}';

ALTER TABLE uptime_monitors DROP CONSTRAINT IF EXISTS uptime_monitors_kind_check;
ALTER TABLE uptime_monitors ADD CONSTRAINT uptime_monitors_kind_check
    CHECK (kind IN ('page', 'keyword', 'api', 'port', 'dns', 'heartbeat', 'expiry'));

ALTER TABLE uptime_monitors DROP CONSTRAINT IF EXISTS uptime_monitors_places_check;
ALTER TABLE uptime_monitors ADD CONSTRAINT uptime_monitors_places_check
    CHECK (cardinality(places) >= 1 AND places <@ ARRAY['gva', 'fra', 'iad']::TEXT[]);

ALTER TABLE uptime_monitors DROP CONSTRAINT IF EXISTS uptime_monitors_config_check;
ALTER TABLE uptime_monitors ADD CONSTRAINT uptime_monitors_config_check
    CHECK (jsonb_typeof(config) = 'object');
