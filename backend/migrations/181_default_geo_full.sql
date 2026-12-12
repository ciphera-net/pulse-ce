-- Geographic collection for a NEW site becomes "full" (country + region + city).
--
-- 🔴 THIS REVERSES A DELIBERATE PRIVACY-FIRST DECISION. It was not a bug, and it was
-- not taken once — 070_default_geo_country.sql set the default to 'country' to align
-- with privacy copy that said "country-level location", and 088_privacy_first_defaults
-- set it again as part of a phase-2 privacy hardening pass. Both explicitly left
-- existing sites alone. Decision, 10-09-2026: new sites get full geographic
-- detail, and the two customer sites that inherited 'country' from the old default are
-- moved with them.
--
-- The published copy that asserted the old default moves in the SAME release
-- (ciphera-website: app/privacy/page.tsx "New Pulse sites default to country only", and
-- app/products/pulse/page.tsx "IP addresses are used only for country-level
-- geolocation"). A privacy claim must not outlive the change that falsified it.
--
-- ⚠️ NOTHING HERE CHANGES WHAT IS COLLECTED TODAY BY ITSELF. The operative value for a
-- new site is a LITERAL in database.CreateSite's INSERT, not this column default —
-- the INSERT names 'country' explicitly and never falls through to the default. That
-- literal changes in the same commit. This statement keeps the schema's own answer
-- agreeing with the code's, so a future insert path that DOES rely on the default
-- cannot quietly reintroduce the old behaviour.

ALTER TABLE sites ALTER COLUMN collect_geo_data SET DEFAULT 'full';

-- Move the sites that inherited 'country' from the old default.
--
-- Verified before writing this (10-09-2026, production): org_audit_log holds ZERO
-- entries mentioning geo, so no site owner has ever chosen this value deliberately —
-- every current value came from a default. That is what makes a blanket UPDATE safe
-- rather than an override of somebody's stated preference. Measured scope on the day:
-- two sites.
UPDATE sites SET collect_geo_data = 'full', updated_at = NOW()
 WHERE collect_geo_data = 'country';

-- Reconcile the two layers that disagreed about NULL.
--
-- The column was nullable while the frontend coerced a null/empty value to 'full' in
-- five places (`site.collect_geo_data || 'full'`) — a coercion that was unreachable
-- through the normal path and, had it ever fired, would have resolved an ABSENT
-- privacy setting to the MOST permissive one. Now it cannot exist: the column has a
-- value or the write fails.
UPDATE sites SET collect_geo_data = 'full' WHERE collect_geo_data IS NULL OR collect_geo_data = '';
ALTER TABLE sites ALTER COLUMN collect_geo_data SET NOT NULL;
