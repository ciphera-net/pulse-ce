-- Cerberus: release the one real domain the learned reputation rule is blocking, and give
-- every learned verdict an expiry so none of them can outlive its evidence again.
--
-- WHAT THE RULE ACTUALLY DID, measured over its full lifetime on production:
--
--   1win-japan-promo.net        1 bot event of 1     also matches spam keyword "1win"
--   1xbet-mirror-site.ru        1 of 1               also matches "1xbet"
--   22bet-bonus-code.org        1 of 1               also matches "22bet"
--   best-poker-tournament.com   1 of 1               also matches "poker"
--   betway-promo-code.com       1 of 1               also matches "betway"
--   free-roulette-online.net    1 of 1               also matches "roulette"
--   jackpot-winners-2026.com    1 of 1               also matches "jackpot"
--   mega-casino-royal.com       1 of 1               also matches "casino"
--   slot-machine-tips.asia      1 of 1               also matches "slot"
--   l.threads.com               6 of 7               Threads' real link shim
--
-- The spam-keyword check is step 2 of Evaluate and the reputation check is step 3, so the nine
-- gambling domains were already caught one step earlier and the learned rule contributed nothing
-- for any of them. Its only independent output in five months of operation is the tenth row: a
-- legitimate social referrer, blocked globally, on seven events.
--
-- WHY IT COULD NOT RECOVER ON ITS OWN. The learner promotes at 3 events and 75% bot ratio, and
-- demotes at 50 events and under 50%. But the ingest path only calls TrackEvent when the decision
-- is NOT a quarantine, so the moment a domain is promoted its counter stops advancing. total_events
-- can never reach 50. The demote bar is unreachable by construction, which is why l.threads.com sat
-- at 7 events for two months. There was never a safety valve.
--
-- l.threads.com was ALSO added to the known-good allowlist on 2026-08-08 by someone who had measured
-- it and judged it real. That allowlist is consulted at step 5 — after the step-3 reputation check
-- that blocks it — so the entry has been dead code ever since. The accompanying code change makes a
-- hold dominate the referrer-host detectors, which is what that entry was always meant to do.

ALTER TABLE domain_reputation ADD COLUMN IF NOT EXISTS promoted_at TIMESTAMPTZ;
ALTER TABLE domain_reputation ADD COLUMN IF NOT EXISTS expires_at   TIMESTAMPTZ;

-- Release the false positive immediately. Deliberately scoped to this exact domain and to a
-- learned verdict: a seeded or legacy blocklist entry is a deliberate human decision and is not
-- this migration's business.
UPDATE domain_reputation
SET    action     = 'monitor',
       confidence = 'low',
       expires_at = NULL,
       updated_at = NOW()
WHERE  domain = 'l.threads.com'
  AND  source = 'learned'
  AND  action = 'quarantine';

-- Every surviving learned verdict gets a promotion timestamp and a 35-day expiry, so it has to be
-- re-earned from fresh traffic rather than standing forever. A domain that is still sending junk
-- re-promotes within a few events once promotion is re-enabled; one that was wrong simply lapses.
--
-- Seeded and legacy-blocklist rows are untouched: those are curated lists, not inferences, and an
-- expiry on them would silently erode a deliberate configuration.
--
-- Note on the two COALESCEs: every SET expression is evaluated against the row as it was BEFORE
-- the statement, so `promoted_at` on the expires_at line reads the old value (NULL on first run),
-- not the one being assigned above it. Both therefore resolve to the same instant, which is what
-- is wanted. Re-running the migration is idempotent for the same reason: promoted_at is already
-- set, so COALESCE keeps it and expires_at is recomputed from the same base.
UPDATE domain_reputation
SET    promoted_at = COALESCE(promoted_at, updated_at, NOW()),
       expires_at  = COALESCE(promoted_at, updated_at, NOW()) + INTERVAL '35 days',
       updated_at  = NOW()
WHERE  source = 'learned'
  AND  action = 'quarantine';

CREATE INDEX IF NOT EXISTS idx_reputation_expires_at
    ON domain_reputation (expires_at)
    WHERE expires_at IS NOT NULL;
