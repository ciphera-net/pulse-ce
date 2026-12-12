-- 291_funnel_visits.sql — a funnel can count only some visits.
--
-- visits holds the conditions a visit must meet to count in the funnel (Funnels beta, 03-12-2026; the first use is the
-- visits from Google Ads: UTM source is google and UTM medium is cpc). It is a JSON array of the dashboard filter's own
-- shape, [{"dimension": "utm_source", "operator": "is", "values": ["google"]}, ...], every condition to hold; the
-- default '[]' (every existing funnel) counts every visit. The server applies the conditions to every count of the
-- funnel as a whole-visit filter of its own, on top of the page's filters, and the funnel_daily rollup counts each
-- funnel's days on its own conditions. A change to them is a change of the funnel's definition
-- (definition_changed_at), as a change to its steps is. A column added with a constant default rewrites no row;
-- lock_timeout makes a blocked ALTER fail rather than queue behind a long transaction.
--
-- ROLLBACK: rollback/291_rollback_funnel_visits.sql.

SET LOCAL lock_timeout = '5s';

ALTER TABLE funnels ADD COLUMN IF NOT EXISTS visits JSONB NOT NULL DEFAULT '[]'::jsonb;
