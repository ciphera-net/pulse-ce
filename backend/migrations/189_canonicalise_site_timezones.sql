-- 189: canonicalise site timezones this server cannot resolve (21-09-2026).
--
-- WHY THIS EXISTS. `sites.timezone` accepted any string Go's tzdata resolved, and Go
-- carries the IANA `backward` link names that this Postgres does not have. The write
-- paths now normalise (internal/database/timezone.go, CanonicalTimezone), but that does
-- nothing for rows already stored, and a stored value this server cannot resolve is not
-- cosmetic: thirty-eight queries bucket by `AT TIME ZONE <site tz>`, so the site's first
-- event turns a stored string into a query error.
--
-- 🔑 MEASURED BEFORE WRITING, 21-09-2026: exactly ONE row in production is affected —
-- one site stored as `Asia/Saigon` (canonical `Asia/Ho_Chi_Minh`). It has 0 rows
-- in `events` and 0 in `daily_stats`, which is the only reason a plain UPDATE is correct
-- here. THERE IS NO HISTORY TO RE-BUCKET.
--
-- 🔴 DO NOT GENERALISE THIS INTO A SWEEP THAT REWRITES ZONES ON SITES WITH DATA. Changing
-- a site's timezone re-buckets every daily row it already has and re-mints visitor
-- identities at the edit instant; the standing rule is recompute from raw instants, never
-- relabel. A future row in this state with traffic needs `cmd/recompute-daily-stats`, not
-- an UPDATE. The guard below enforces exactly that: it touches only zero-traffic rows.
--
-- ⚠️ The alias list is deliberately NOT repeated here. Postgres is asked directly what it
-- can resolve, so this migration cannot disagree with the server it runs against.

UPDATE sites s
   SET timezone = 'Asia/Ho_Chi_Minh',
       updated_at = NOW()
 WHERE s.timezone = 'Asia/Saigon'
   AND NOT EXISTS (SELECT 1 FROM pg_timezone_names p WHERE p.name = s.timezone)
   AND s.first_event_at IS NULL
   AND NOT EXISTS (SELECT 1 FROM daily_stats d WHERE d.site_id = s.id);

-- Report anything still unresolvable, so a second affected row cannot pass unnoticed.
DO $$
DECLARE remaining int; detail text;
BEGIN
  SELECT count(*), COALESCE(string_agg(domain || ' -> ' || timezone, ', '), '')
    INTO remaining, detail
    FROM sites s
   WHERE s.deleted_at IS NULL
     AND s.timezone IS NOT NULL AND s.timezone <> ''
     AND NOT EXISTS (SELECT 1 FROM pg_timezone_names p WHERE p.name = s.timezone);
  IF remaining > 0 THEN
    RAISE WARNING 'sites still on a timezone this server cannot resolve: % (%)', remaining, detail;
  ELSE
    RAISE NOTICE 'every live site is on a timezone this server can resolve';
  END IF;
END $$;
