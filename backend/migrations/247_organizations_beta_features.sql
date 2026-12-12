-- 247_organizations_beta_features.sql — a team can switch beta features on (Settings → Team → Beta).
--
-- Ruling 02-11-2026: every new Pulse feature ships behind an Unleash beta flag, on from day one for the
-- Ciphera team and for every team that switched beta features on. This column is that switch. pulse-backend
-- keeps the set of such teams in memory (internal/features.OptIns, refreshed every 15 s) and sends
-- betaFeatures=true with their evaluations, which each beta flag's opt-in strategy matches
-- (betaFeatures IN [true]). Design: an internal note
--
-- Default off: no team sees a beta it did not ask for. A constant default makes this a catalogue-only change,
-- but ADD COLUMN still takes an ACCESS EXCLUSIVE lock for that moment, so it waits at most 5 s for one.
SET lock_timeout = '5s';
ALTER TABLE organizations ADD COLUMN IF NOT EXISTS beta_features_enabled boolean NOT NULL DEFAULT false;
