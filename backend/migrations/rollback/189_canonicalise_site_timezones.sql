-- Rollback 189. Restores the unresolvable link name on the single zero-traffic row it
-- corrected. Deliberately as narrow as the forward migration: it will not touch a site
-- that has since received traffic, because putting an unresolvable zone back on a site
-- with data would break every bucketed query for it. The row is named by its address,
-- never matched by its zone alone: run with psql -v site_domain=<the address> -f.
UPDATE sites s
   SET timezone = 'Asia/Saigon',
       updated_at = NOW()
 WHERE s.timezone = 'Asia/Ho_Chi_Minh'
   AND s.domain = :'site_domain'
   AND s.first_event_at IS NULL
   AND NOT EXISTS (SELECT 1 FROM daily_stats d WHERE d.site_id = s.id);
