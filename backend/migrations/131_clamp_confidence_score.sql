-- Clamp the 14 impossible confidence scores, and VALIDATE the constraint that was grandfathering
-- them.
--
-- 🔴 FOUND IN PRODUCTION, BY A COMMAND THAT COULD NOT RUN. The `ua_class` backfill — runbook step 6,
-- and the prerequisite for the raw-UA scrub — died after 68 rows with:
--
--   pq: new row for relation "quarantined_events_y2026m04" violates check constraint
--       "confidence_score_is_a_probability"
--
-- Migration 123 added that CHECK as NOT VALID, deliberately, so that existing rows carrying an
-- impossible score were grandfathered rather than blocking the migration. What nobody worked out is
-- that **a NOT VALID constraint is still enforced on every INSERT and on every UPDATE.** It exempts
-- rows only for as long as nobody touches them. The moment any process rewrites one — a backfill, a
-- restore, a metrics beacon — the new row version is checked and the write fails.
--
-- So the bug was not merely preserved for the record, as the design intended. It was a landmine
-- under every future write to fourteen specific rows, and the first thing to step on it was the
-- command the deploy runbook says to run first.
--
-- THE VALUES, measured on production 10-08-2026 and matching the audit exactly:
--
--   1.2                  x2
--   1.2666666666666666   x1
--   1.6666666666666667   x11
--
-- They are `Score / 15.0`, unclamped: a heuristic event scoring 18 or 25 produced a "confidence"
-- above one. There is no interpretation under which those are probabilities, and no consumer can do
-- anything with them — the reconciliation gate that used to read this column has already been
-- replaced by the evidence CLASS, precisely because `confidence_score >= 1.0` was an arithmetic
-- accident rather than a judgement.
--
-- Clamping to 1.0 is therefore not a loss of information; it is the normalisation that should have
-- happened at write time. The original values are recorded above, in the audit's §8.4, and in the
-- implementation record, so nothing about the bug becomes unknowable.
--
-- And then VALIDATE, which is the half that stops this recurring. A NOT VALID constraint is a
-- promise about the future with an unexamined past attached; validating it makes the invariant true
-- of the whole table, so the next process to rewrite one of these rows succeeds instead of failing
-- somewhere nobody is watching.

SET lock_timeout = '5s';

UPDATE quarantined_events SET confidence_score = 1.0 WHERE confidence_score > 1.0;

-- * VALIDATE takes only a SHARE UPDATE EXCLUSIVE lock and does not block reads or writes. It scans
-- * the table once; at ~14k rows that is immediate.
ALTER TABLE quarantined_events VALIDATE CONSTRAINT confidence_score_is_a_probability;
