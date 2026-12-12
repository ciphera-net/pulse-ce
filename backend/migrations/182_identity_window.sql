-- A per-site visitor-identity window (decision 10-09-2026, menu confirmed
-- 11-09-2026: Session only · 24 hours · 7 days · 30 days).
--
-- 🔴 A REAL COLUMN, NOT script_features. The retired controls this replaces lived
-- in that JSONB blob, and that is precisely why a four-week search for them found
-- nothing: information_schema cannot see inside a blob. A column also gets a CHECK
-- constraint, which a blob cannot have.
--
-- Values:
--   -1  session only  — no visitor_id is written at all
--    0  calendar month — TODAY'S BEHAVIOUR, and the default, so this migration
--                        re-mints nobody. A rolling 30-day bucket is measurably
--                        close to it (avg 13-19 days vs 14-23) but is NOT the same
--                        key, so defaulting to 30 would change every identity in
--                        the estate on deploy.
--    1 / 7 / 30  rolling site-local bucket of that many days
ALTER TABLE sites
  ADD COLUMN IF NOT EXISTS identity_window_days SMALLINT NOT NULL DEFAULT 0;

ALTER TABLE sites
  DROP CONSTRAINT IF EXISTS sites_identity_window_days_check;
ALTER TABLE sites
  ADD CONSTRAINT sites_identity_window_days_check
  CHECK (identity_window_days IN (-1, 0, 1, 7, 30));

COMMENT ON COLUMN sites.identity_window_days IS
  'How long a returning reader keeps one visitor_id. -1 session only (no visitor_id written), 0 site-local calendar month (default, pre-11-09-2026 behaviour), else a rolling site-local bucket of N days. Changing it re-mints every FUTURE identity and cannot be backfilled: the IP it derives from is destroyed by IPWiperMiddleware.';

-- 🔴 Clear the two orphaned keys from the controls this replaces. They were read
-- by the tracker until 30-03-2026 and removed from the UI on 24-08-2026, but the
-- values stayed in the blob — so the estate has been carrying two settings that
-- look like they configure identity, one of which has done nothing for five
-- months. One site still carries "Reset after: 30 days", set 06-08.
UPDATE sites
   SET script_features = script_features - 'storage' - 'ttl'
 WHERE script_features ?| ARRAY['storage', 'ttl'];
