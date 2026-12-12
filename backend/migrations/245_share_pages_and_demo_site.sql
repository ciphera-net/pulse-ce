-- 245_share_pages_and_demo_site.sql — which pages a site's public share link shows, and the one demo site
-- (an internal note §3.1; rulings D6, D9, D10 in
-- an internal note §2).
--
-- share_pages: the pages a public site's share link serves, by name (dashboard, pages, journeys, funnels,
-- performance, uptime, search, cdn). DEFAULT '{dashboard}' is the point of the default: every existing share
-- link keeps serving exactly what its owner published, the dashboard, until that owner ticks more (D10).
-- The API's public share gate (internal/api/public_share.go) refuses a page that is not listed.
--
-- is_demo: the one site the public demo shows. A demo site is served on the public surface at full fidelity
-- (filters, any range, every interval: exactly as a member sees it), which is safe ONLY because its data is
-- synthetic (D6). 🔴 Never set it on a site with real visitors. At most one row may carry it (the partial
-- unique index).
--
-- LOCK: ADD COLUMN with a constant default changes only the catalog (PostgreSQL 11+), but takes ACCESS
-- EXCLUSIVE on sites for that instant, and sites is read on every request; lock_timeout bounds the wait. The
-- partial unique index scans sites once (hundreds of rows) under SHARE, bounded the same way.
--
-- ROLLBACK: rollback/245_rollback_share_pages_and_demo_site.sql drops both columns and the index, only with the
-- API image reverted (siteColumns selects the columns).

SET lock_timeout = '5s';

ALTER TABLE sites
  ADD COLUMN IF NOT EXISTS share_pages TEXT[] NOT NULL DEFAULT '{dashboard}',
  ADD COLUMN IF NOT EXISTS is_demo BOOLEAN NOT NULL DEFAULT false;

CREATE UNIQUE INDEX IF NOT EXISTS sites_one_demo_site ON sites ((is_demo)) WHERE is_demo;

COMMENT ON COLUMN sites.share_pages IS 'Pages the public share link serves (D10); default the dashboard only';
COMMENT ON COLUMN sites.is_demo IS 'The one public demo site, served at full fidelity; synthetic data only (D6)';
