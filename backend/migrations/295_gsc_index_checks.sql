-- * Google's index, page by page (the Search page's rebuild, 04-12-2026; an internal note
-- * plan.md, "The server design"): once a day, the sync asks Google's URL Inspection about the site's most visited pages
-- * (Pulse's own pageviews over the last 30 days) and keeps one row per page and day, so the page can show each page's
-- * last 30 days. A day with no row was not checked.
-- *
-- * state is the page's own reading of Google's answer: indexed, crawled (crawled, not indexed), discovered (found, not
-- * crawled yet), canonical (Google chose another page), noindex, notfound, unknown (unknown to Google), excluded (any
-- * other reason Google gives, its words in `coverage`), or error (the check itself failed, its message in `error`).
-- * rank is the page's place among the day's most visited (0 the most), for the page's order.
-- * coverage and verdict are Google's own fields as sent. Kept 120 days (the sync deletes older rows), the page shows 30.
-- *
-- * gsc_connections.gsc_index_checked_on: the UTC day of the connection's last completed check, so a day runs once.

-- The foreign key locks `sites` and the column locks `gsc_connections` briefly: bounded, as every migration since 214.
SET lock_timeout = '5s';

CREATE TABLE gsc_index_checks (
    site_id UUID NOT NULL REFERENCES sites(id) ON DELETE CASCADE,
    path TEXT NOT NULL,
    day DATE NOT NULL,
    url TEXT NOT NULL,
    rank SMALLINT NOT NULL DEFAULT 0,
    state TEXT NOT NULL,
    coverage TEXT NOT NULL DEFAULT '',
    verdict TEXT NOT NULL DEFAULT '',
    last_crawl TIMESTAMPTZ,
    google_canonical TEXT NOT NULL DEFAULT '',
    error TEXT NOT NULL DEFAULT '',
    checked_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    PRIMARY KEY (site_id, path, day)
);

CREATE INDEX idx_gsc_index_checks_site_day ON gsc_index_checks (site_id, day);

ALTER TABLE gsc_connections ADD COLUMN gsc_index_checked_on DATE;
