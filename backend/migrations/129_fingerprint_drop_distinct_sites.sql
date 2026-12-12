-- O2 part 1: delete the cross-tenant device-correlation counter.
--
-- 🔴 THIS IS THE ONE LIVE DEFECT LEFT IN THE SYSTEM, AND ITS DETECTION VALUE IS PROVABLY ZERO.
--
-- `fingerprint_reputation.distinct_sites` counts how many different customer sites one browser
-- configuration was seen at. Measured on the replica 10-08-2026: 1,456 rows, of which 41 track a
-- device configuration across two or more UNRELATED customer sites (32 at two, 3 at three, 6 at
-- four). The published privacy policy says "We do not engage in cross-site tracking."
--
-- And nothing reads it. `grep -rn distinct_sites internal` returns six hits: the COUNT in the
-- rollup's SELECT, the INSERT column list, the SELECT list, the ON CONFLICT assignment, one code
-- comment, and the zeroing in TTL expiry. **No WHERE clause, no predicate, no metric, no API
-- response.** The code comment says so out loud: "distinct_sites is recorded for context but is not
-- a bar."
--
-- So this is a cross-tenant correlation maintained for no purpose whatsoever, which fails GDPR
-- Art 5(1)(c) data minimisation on its own — independently of whether the fingerprint itself is
-- lawful — and removing it deletes the entire cross-tenant CAPABILITY at a detection cost that is
-- provably zero rather than argued to be small.
--
-- It ships alone and first for exactly that reason: it is the one change here that needs no
-- judgement call. Everything else about the fingerprint (epoch keying, count-only owners, the
-- site-scoping of the enumerators) is migration 130 and involves trade-offs.
--
-- ⚠️ WHAT THIS DOES NOT DO. It does not make Pulse unable to COMPUTE the correlation:
-- `fingerprintHashSQL` derives the hash from stored `events` columns, so the same distribution is
-- recomputable from `events` alone (measured: 1,415/32/3/6 from the table against the same shape
-- from events). What it removes is the MATERIALISED object — the thing that exists, is retained, and
-- could be compelled or breached into disclosure. The legitimate-interests assessment must say that
-- plainly rather than claiming a capability reduction it does not deliver.

SET lock_timeout = '5s';

ALTER TABLE fingerprint_reputation DROP COLUMN IF EXISTS distinct_sites;
