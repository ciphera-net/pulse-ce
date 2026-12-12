-- Bing Webmaster Tools: site-level daily clicks and impressions, as a second engine on the
-- existing Search tab.
--
-- WHY DAILY-ONLY, AND WHY THAT IS NOT A SHORTCUT. The Bing Webmaster API has two relevant
-- endpoints and they are not equally useful to us:
--
--   GetRankAndTrafficStats  refreshes DAILY, returns site-level Clicks + Impressions.
--   GetQueryStats           refreshes WEEKLY, returns per-query stats — and takes NO date range.
--                           Its method signature is GetQueryStats(siteUrl): every call returns
--                           whatever Bing currently holds.
--
-- The Search tab is built around a date picker. Daily rows honour it correctly. Query rows could
-- not: there is no date dimension to filter on, so a Bing query table would silently ignore the
-- one control the page exists to drive, which is the "no silent failures" rule in UX form. We
-- therefore ship the half that can answer the question the UI appears to ask, and label the Bing
-- view as site totals rather than rendering an empty query table next to Google's populated one.
--
-- Queries stay ADDITIVE if a customer ever asks: nothing here forecloses a bing_query table, and
-- the read layer is engine-keyed rather than Google-shaped.
--
-- MEASURED CONTEXT, so the scope is honest about its own value. Bing-syndicated traffic is 4.54%
-- of search sessions across the whole customer base (Bing 2.70, Yahoo 0.92, DuckDuckGo 0.79,
-- Ecosia 0.13), against Google at 95.32%. The premise that a privacy-focused audience over-indexes
-- on non-Google engines was tested against production data on 12-08-2026 and is false. This buys a
-- second line on an existing chart, not a new capability, and it was scoped to cost accordingly.
--
-- 🔑 THE DATE IS BING'S, NOT THE SITE'S, AND IT IS STORED VERBATIM.
--
-- The API returns dates in the WCF format `/Date(1316156400000-0700)/` — epoch milliseconds
-- followed by the UTC offset that was in effect. That offset is Pacific. Bing buckets a "day" in
-- ITS timezone, exactly as Google buckets gsc_daily in ITS timezone.
--
-- This is the daily_stats drift landmine in a new costume. That incident happened because rows
-- were bucketed by the site's timezone AT WRITE TIME and nothing recomputed them, so a per-site
-- timezone change silently re-bucketed history. The rule learned there applies unchanged:
--
--   * Store the vendor-supplied local date verbatim. Do NOT convert to site-local at write time.
--   * NEVER join bing_daily to gsc_daily on a bare `date` column. Google's day and Bing's day are
--     different intervals and can be off by up to 24 hours. Comparing them as if they were the
--     same date is wrong in a way that produces plausible numbers.
--   * Any site-local rendering happens at READ time, where it can be recomputed.
--
-- No CTR and no average position columns, because GetRankAndTrafficStats does not return them.
-- A derived CTR would be honest (clicks/impressions), but it is computed at read time rather than
-- frozen into a row — a stored ratio is a value that can silently disagree with its own operands.

-- Connection: one Bing account credential per site. Mirrors bunny_connections, which is the
-- static-API-key precedent, rather than gsc_connections, which carries OAuth token machinery this
-- integration does not need.
--
-- ⚠️ THE API KEY IS PER-USER, NOT PER-SITE, AND BROADER THAN IT LOOKS. Bing issues ONE key per
-- Webmaster Tools account and it grants access to EVERY property in that account — strictly wider
-- than GSC's per-property OAuth scope. Two consequences the UI must carry rather than hide: the
-- connect card has to state that scope plainly before the paste, and a 401 must surface as a
-- customer-visible reconnect prompt rather than a silent retry, because the usual cause is the
-- user regenerating the key for a different SEO tool and unknowingly breaking this one.
CREATE TABLE IF NOT EXISTS bing_connections (
    id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    site_id UUID NOT NULL UNIQUE REFERENCES sites(id) ON DELETE CASCADE,
    org_id UUID NOT NULL,
    -- * The exact siteUrl string the Bing account is verified under. NOT derivable from
    -- * sites.domain: Bing verifies an origin including scheme, and http:// vs https:// vs a www
    -- * prefix are DIFFERENT properties to it. Guessing it produces an empty result set that looks
    -- * identical to a site with no traffic, so the user selects it explicitly at connect time.
    site_url TEXT NOT NULL,
    encrypted_api_key BYTEA NOT NULL,
    status TEXT NOT NULL DEFAULT 'active' CHECK (status IN ('active', 'syncing', 'error')),
    error_message TEXT,
    last_synced_at TIMESTAMPTZ,
    created_at TIMESTAMPTZ DEFAULT NOW()
);

CREATE INDEX IF NOT EXISTS idx_bing_connections_site ON bing_connections(site_id);

-- Daily rows. Flat and UNPARTITIONED on purpose, following bunny_data rather than gsc_daily:
-- this is one row per site per day. At the current customer base that is single-digit rows a day,
-- and it would take over 270 years to reach the row count that made partitioning worthwhile for
-- events. Partitioning here would be cost with no benefit and a migration to unpick later.
CREATE TABLE IF NOT EXISTS bing_daily (
    id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    site_id UUID NOT NULL REFERENCES sites(id) ON DELETE CASCADE,
    -- * Bing's bucket, in Bing's timezone. See the header. Verbatim, never re-bucketed.
    date DATE NOT NULL,
    clicks INT NOT NULL DEFAULT 0,
    impressions INT NOT NULL DEFAULT 0,
    synced_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    CONSTRAINT idx_bing_daily_unique UNIQUE (site_id, date)
);

CREATE INDEX IF NOT EXISTS idx_bing_daily_site_date ON bing_daily(site_id, date DESC);

COMMENT ON COLUMN bing_daily.date IS
    'Bing''s own daily bucket, in Bing''s timezone (Pacific), stored verbatim from the WCF '
    '/Date(ms-offset)/ value. NOT the site''s local day. Never join to gsc_daily on this column.';

COMMENT ON COLUMN bing_connections.site_url IS
    'The exact verified siteUrl in Bing Webmaster Tools, including scheme. Not derivable from '
    'sites.domain — http/https/www are distinct properties to Bing.';
