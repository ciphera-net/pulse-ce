-- Backfill NULL referrer rows with display labels
-- Only update rows for sites that have collect_referrers enabled
-- (NULL referrers on collect_referrers=false sites are intentional)

UPDATE events e
SET referrer = 'Direct'
FROM sites s
WHERE e.site_id = s.id
  AND s.collect_referrers = TRUE
  AND e.referrer IS NULL
  AND e.path = '/';

UPDATE events e
SET referrer = 'Shared Link'
FROM sites s
WHERE e.site_id = s.id
  AND s.collect_referrers = TRUE
  AND e.referrer IS NULL
  AND e.path != '/';
