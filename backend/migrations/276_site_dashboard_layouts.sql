-- 276_site_dashboard_layouts.sql: how a team arranges a site's dashboard (PUL-88, behind the dashboard-widgets beta).
--
-- site_dashboard_layouts  one row per site that has been arranged; no row means the standard dashboard. layout is the
--                         ordered list of widgets as the API validated it: [{"id":"chart","size":"xl"}, ...], each
--                         entry an id, a size and, for some widgets, a view or a funnel. One layout per site, shared
--                         by the whole team and shown on the site's share link (ruling W19, 24-11-2026), so no
--                         user id is kept; the audit log names who changed it.
--
-- RESET AND DELETE: a layout is configuration, not collected data, so a site's analytics reset keeps it; the site
-- cascade removes it.
--
-- LOCK: the new table takes a brief SHARE ROW EXCLUSIVE lock on sites for its foreign key, bounded below.
--
-- OWNER: the migrating role (pulse_owner in production); the runtime credential gets its privileges from
-- pulse_owner's default privileges on public tables. No grant of its own.
--
-- ROLLBACK: rollback/276_rollback_site_dashboard_layouts.sql (the binary reverted first).

SET lock_timeout = '5s';

CREATE TABLE IF NOT EXISTS site_dashboard_layouts (
    site_id    UUID        PRIMARY KEY REFERENCES sites (id) ON DELETE CASCADE,
    layout     JSONB       NOT NULL CHECK (jsonb_typeof(layout) = 'array' AND octet_length(layout::text) <= 8192),
    updated_at TIMESTAMPTZ NOT NULL DEFAULT now()
);

COMMENT ON TABLE site_dashboard_layouts IS
    'How a team arranged a site''s dashboard: an ordered list of widgets (id, size, optional view or funnel). One per site, shared by the team and its share link; no row means the standard dashboard.';
