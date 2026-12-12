-- 316_site_install_looks.sql: what Pulse found when it last looked at a site before an install reminder (08-12-2026).
--
-- A background job (internal/jobs/install_look_job.go) looks at a site a few hours before each install reminder of
-- day 1, 14, 30 and 60 is due: it reads the homepage (and its www. twin) through the guarded client, reads the Pulse tag
-- in the HTML it got, and runs the install check's test browser on it. The send reads this row (one primary-key read)
-- and turns it into codes (internal/installlook): Dittofeed's call into the send has no timeout and no retry, so the
-- send never fetches anything itself. Design: an internal note
--
-- One row per site, replaced by every look. Every column is a code, a status, an instant or a cleaned hostname: the
-- page's own text is never kept. The row names the address it was made for (host); a site whose address changed since
-- reads as having no row, and the job writes a look only while the site still has the address it looked at.
--
--   host             the site's address the looks were made for (sites.domain at the time)
--   page_at, page    the latest read of the homepage and its outcome: opened (an HTTP answer), no_such_name (the
--                    address and its www. twin do not exist), no_answer (the name resolves to public addresses and
--                    nothing answered over https), not_public (it resolves to an address Pulse never reads), unclear
--                    (a resolver failure, a redirect loop or a refused redirect: nothing can be said)
--   page_status      the HTTP status of the answer (opened only)
--   page_challenge   the answer was a bot challenge (cf-mitigated: challenge)
--   final_host       where the visit ended when that is not the address or its www. twin, lower case
--   platform         the fingerprint's platform id (internal/detect), or NULL
--   page_tag         the Pulse tag in the HTML: none, site (it names the site, or no address), other (another address)
--   page_tag_domain  for other, the address the tag names (a cleaned hostname)
--   page_tag_key     a Pulse tag in the HTML carries the site's own key (sites.site_key)
--   failing_since    the first read of the current run of failed reads of the same kind (no_such_name, no_answer, or
--                    an opened page that answered 404, 410 or 5xx); NULL when the latest read is not a failure. Two
--                    failed reads some hours apart are what lets a reminder say the site did not open or answered with
--                    an error (R183, R227).
--   browser_at, browser, browser_status, browser_domain
--                    the latest test-browser check: works (a test visit reached Pulse), missing (no Pulse tag),
--                    other_domain (the tag names browser_domain), blocked_csp, not_opened (the browser got no answer),
--                    http_error (browser_status), unclear (anything else, or the check failed)
--
-- The job deletes the rows of sites that have their first event or are deleted, and rows older than 14 days.
--
-- LOCK: CREATE TABLE with a foreign key takes a lock on sites, bounded below.
--
-- ROLLBACK: rollback/316_rollback_site_install_looks.sql (the binary reverted first).

SET LOCAL lock_timeout = '5s';

CREATE TABLE IF NOT EXISTS site_install_looks (
    site_id          UUID PRIMARY KEY REFERENCES sites(id) ON DELETE CASCADE,
    host             TEXT NOT NULL CHECK (length(host) BETWEEN 1 AND 253),
    page_at          TIMESTAMPTZ NOT NULL,
    page             TEXT NOT NULL CHECK (page IN ('opened', 'no_such_name', 'no_answer', 'not_public', 'unclear')),
    page_status      SMALLINT CHECK (page_status BETWEEN 100 AND 599),
    page_challenge   BOOLEAN NOT NULL DEFAULT false,
    final_host       TEXT CHECK (length(final_host) BETWEEN 1 AND 253),
    platform         TEXT CHECK (platform ~ '^[a-z0-9]([a-z0-9-]{0,30}[a-z0-9])?$'),
    page_tag         TEXT NOT NULL DEFAULT 'none' CHECK (page_tag IN ('none', 'site', 'other')),
    page_tag_domain  TEXT CHECK (length(page_tag_domain) BETWEEN 1 AND 253),
    page_tag_key     BOOLEAN NOT NULL DEFAULT false,
    failing_since    TIMESTAMPTZ,
    browser_at       TIMESTAMPTZ,
    browser          TEXT CHECK (browser IN ('works', 'missing', 'other_domain', 'blocked_csp', 'not_opened', 'http_error', 'unclear')),
    browser_status   SMALLINT CHECK (browser_status BETWEEN 100 AND 599),
    browser_domain   TEXT CHECK (length(browser_domain) BETWEEN 1 AND 253),
    CHECK ((browser_at IS NULL) = (browser IS NULL)),
    -- * page_status IS NOT NULL is written out: a CHECK passes when its expression is NULL.
    CHECK (failing_since IS NULL OR page IN ('no_such_name', 'no_answer')
           OR (page = 'opened' AND page_status IS NOT NULL AND (page_status IN (404, 410) OR page_status BETWEEN 500 AND 599)))
);

COMMENT ON TABLE site_install_looks IS
    'What Pulse found when it last looked at a never-installed site before an install reminder (migration 316): codes, statuses, instants and cleaned hostnames, never the page''s own text. One row per site, replaced by every look; read by the install reminders of day 1, 14, 30 and 60 for teams with the setup-flow beta.';
