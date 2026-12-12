-- O2, finished: the cross-tenant device-configuration correlation stops existing.
--
-- Migration 129 deleted `distinct_sites`, the COUNT of how many customer sites a browser
-- configuration was seen at. It did not touch the thing underneath: the table is keyed on
-- `(fp_hash)` alone, with no `site_id` column, so every counter on the row — total_sessions,
-- engaged_sessions, bot_signal_sessions, scrolled_sessions, duration_sessions,
-- distinct_durations, mismatch_sessions — is a sum over EVERY CUSTOMER AT ONCE. Dropping the
-- count removed the label from the object, not the object.
--
-- This re-keys it `(fp_hash, site_id)`. After this migration no row in this database describes a
-- device configuration's behaviour across more than one customer, and the published policy
-- sentence "We do not engage in cross-site tracking" becomes true rather than aspirational.
--
-- ═══ IT IS NOT A PRIVACY-VERSUS-DETECTION TRADE. IT WINS ON BOTH, AND THAT IS MEASURED. ═══
--
-- The obvious fear is that pooling evidence across sites is what makes a slow-drip detector work,
-- so scoping it must weaken detection. Measured on the production corpus (read-only replica,
-- 10-08-2026, 21 weekly ticks over 140 days, the rule's own 14-day window):
--
--   the forged-engagement predicate fires on   4 (fingerprint, window) pairs cross-tenant
--                                              7 site-scoped
--
-- and every one of the seven is `Chrome|Linux|desktop|1919x992` — B1, the live adversary — with
-- ZERO scrolled sessions and ZERO Pakistani sessions in any of them. The three extra firings are
-- on `ciphera.net`, which the efficacy audit calls "arguably net-negative" and where the actor
-- holds 41% of accepted sessions since 2026-08-08.
--
-- The mechanism is worth understanding, because it is the opposite of the intuition. Pooling
-- MERGED the actor's two site presences into one row while ENFORCEMENT was already per-site (the
-- three enumerator functions each take a siteID). So one pooled row produced one sweep per window
-- instead of one per site, and the site with less of the actor's traffic went unswept. Scoping the
-- evidence to match the enforcement is what lets the verdict reach both.
--
-- That is invariant R1 on the tenant axis: ENFORCEMENT MAY NOT COVER MORE THAN THE EVIDENCE IT
-- RESTS ON, and it may not cover less either. A verdict earned from pooled evidence was being
-- applied to every site; now a verdict earned on one site applies to that site.
--
-- ⚠️ AND THE COST, STATED HONESTLY. Site-scoping raises the `total_sessions >= 8` bar out of reach
-- for 5 of 54 fingerprints (9.3%) in the live window. That bar gates the SILENCE path, which
-- additionally requires `bot_signal_sessions > 0` and which has fired ZERO times in production in
-- five months — the audit's own scorecard records it as "NEVER FIRED; needs detection_score >= 5,
-- which exists on 4 accepted events ever". The measurable cost is a 9.3% reduction in the reach of
-- a rule that has never reached anything.
--
-- ═══ TRUNCATE AT DEPLOY, AND WHY THAT IS THE CORRECT CUTOVER ═══
--
-- Every row is at most 14 days old (measured: oldest last_seen 2026-07-27, and
-- PurgeFingerprintReputation enforces 14 days), and the rollup rebuilds the whole footprint on its
-- next pass from `events`. There is no back-fill to write, no dual-write window, and no moment at
-- which a cross-tenant row and a site-scoped row coexist.
--
-- The alternative — splitting each existing row across the sites it covers — is not merely more
-- work. It would require re-deriving the cross-tenant correlation as part of the change that
-- removes it, which is self-defeating, and the numbers it produced would be an apportionment
-- nobody measured rather than a measurement. Prefer the truncate to anything cleverer.
--
-- The only thing lost is the single `action = 'quarantine'` row live today, whose verdict must be
-- re-earned from fresh traffic. That is exactly what a TTL-bounded verdict is supposed to do, and
-- the actor re-earns it within a few sessions at its observed rate.

SET lock_timeout = '5s';

-- * Truncate FIRST. The column is NOT NULL with no default, so adding it to a populated table
-- * would fail — and there is nothing here worth a backfill.
TRUNCATE TABLE fingerprint_reputation;

ALTER TABLE fingerprint_reputation ADD COLUMN IF NOT EXISTS site_id UUID NOT NULL;

ALTER TABLE fingerprint_reputation DROP CONSTRAINT IF EXISTS fingerprint_reputation_pkey;
ALTER TABLE fingerprint_reputation ADD PRIMARY KEY (fp_hash, site_id);

-- * The sweep reads (action, last_seen); the rollup upserts on the primary key. Keeping site_id
-- * leading on this index is deliberate: every consumer now filters by site first.
CREATE INDEX IF NOT EXISTS idx_fp_reputation_site_action
    ON fingerprint_reputation (site_id, action);

COMMENT ON COLUMN fingerprint_reputation.site_id IS
    'The customer site this footprint was measured on. The table is keyed (fp_hash, site_id) so that no row describes a device configuration across more than one customer; see migration 130.';

COMMENT ON TABLE fingerprint_reputation IS
    'Per-(configuration, site) behavioural footprint over a rolling 14-day window, purged 14 days after last_seen. NOT a visitor record: the hash is a coarse configuration shared by thousands of devices, and it is scoped to one customer site.';
