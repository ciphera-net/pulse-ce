-- 324_uptime_status_pages.sql: a site's public status page (the Uptime module's phase 6; rounds 10 to 12, rulings
-- R25 to R30 and R41; the design in an internal note, "Phase 6's design").
--
-- One row a site, written by the setup popup: whether the page is published (off until the owner turns it on), the
-- checks it shows in the page's order (a deleted check drops out when the page is read), whether it shows planned work
-- and past incidents, and the badge's look (R26: figure, words or days). The page lives at pulse.ciphera.net/status/
-- <the site's domain> (R41).
--
-- domain and its state are the site's own domain for the page (R25: a subdomain the owner points at
-- domains.pulse.ciphera.net). They are written only once the connector that adds the hostname runs (the design's
-- release step 3); until then every row keeps 'none'.
SET lock_timeout = '5s';

CREATE TABLE IF NOT EXISTS uptime_status_pages (
    site_id           UUID PRIMARY KEY REFERENCES sites(id) ON DELETE CASCADE,
    published         BOOLEAN NOT NULL DEFAULT false,
    monitor_ids       UUID[] NOT NULL DEFAULT '{}' CHECK (cardinality(monitor_ids) <= 50),
    show_maintenance  BOOLEAN NOT NULL DEFAULT true,
    show_history      BOOLEAN NOT NULL DEFAULT true,
    badge_look        TEXT NOT NULL DEFAULT 'figure' CHECK (badge_look IN ('figure', 'words', 'days')),
    domain            TEXT UNIQUE CHECK (domain IS NULL OR (char_length(domain) BETWEEN 4 AND 253 AND domain = lower(domain))),
    domain_state      TEXT NOT NULL DEFAULT 'none' CHECK (domain_state IN ('none', 'waiting', 'live', 'failed')),
    domain_checked_at TIMESTAMPTZ,
    created_at        TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at        TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    CONSTRAINT uptime_status_pages_domain_state CHECK ((domain IS NULL) = (domain_state = 'none'))
);
