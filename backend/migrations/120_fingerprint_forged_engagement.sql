-- Cerberus: detect FORGED engagement, because engagement is a dial the operator turns.
--
-- Every Cerberus detector spares a session that shows engagement — the delayed evaluator, the
-- safety sweep, the velocity check, fingerprint reputation and the reconciliation restore all
-- gate on it. That makes a single client-controlled field the universal bypass, and it has been
-- exploited in production for four and a half months.
--
-- Measured on the prod primary 2026-08-09, full 150-day retention:
--
--   Chrome/Linux/desktop/en-US/America/New_York/1919x992, referrer "google.com"
--     399 sessions across ciphera.net and one other site, 2026-03-31 -> 2026-08-07
--     351 of them reporting a duration, drawn from just TEN distinct values
--     (288 of them exactly `10`), duration always equal to visible_duration,
--     ZERO scroll events across 420 events, 17 countries and 82 cities on one
--     fixed browser timezone.
--
-- Real cohorts on the same site over the same period look nothing like that: Facebook and
-- Instagram in-app traffic produces 98-121 distinct durations across 253-447 sessions and
-- scrolls in the large majority of them.
--
-- WHY THESE FOUR COLUMNS AND NOT A "SYNTHETIC SHAPE" FLAG. The 09-08 audit proposed matching
-- `duration = visible_duration AND scroll_depth IS NULL AND duration % 5 = 0`. That rule was
-- measured and REJECTED: the generator's value set is {4,5,10,15,20,25,30,35,40,65}, so the
-- nine sessions emitting `4` escape the modulus while being byte-identical in every other
-- respect — including the two sessions of the 08-09 wave that the same audit counted as
-- "engaged". Pinning a detector to an observed constant hands the attacker a one-character
-- evasion. What cannot be evaded while still faking engagement is the CARDINALITY: a generator
-- draws from a small fixed set, so distinct_durations/duration_sessions falls toward zero as
-- volume grows, while human dwell times keep producing new values. Measured separation is 10x
-- (0.028 for the bot, 0.271-0.636 for real in-app cohorts).
--
-- All four counters are recorded so the promotion rule is auditable from the table alone,
-- rather than being a number no operator can reconstruct.

ALTER TABLE fingerprint_reputation
    -- Sessions that reported a scroll_depth. Real readers scroll; a forger that has never
    -- emitted a single scroll across a whole 14-day window is making a strong statement.
    ADD COLUMN IF NOT EXISTS scrolled_sessions INT NOT NULL DEFAULT 0,
    -- Sessions that reported any duration at all. This is the denominator for the variety
    -- ratio, and it is deliberately NOT total_sessions: a fingerprint that is merely quiet
    -- must never be convicted by this path (that is what bot_signal_sessions is for).
    ADD COLUMN IF NOT EXISTS duration_sessions INT NOT NULL DEFAULT 0,
    -- How many DISTINCT duration values the fingerprint has ever emitted.
    ADD COLUMN IF NOT EXISTS distinct_durations INT NOT NULL DEFAULT 0,
    -- Sessions where duration disagreed with visible_duration at least once. A real page can
    -- be open longer than it is visible (background tab, scrolled away), so a disagreement is
    -- evidence of genuine measurement. The observed forger mirrors the two fields exactly.
    ADD COLUMN IF NOT EXISTS mismatch_sessions INT NOT NULL DEFAULT 0;

COMMENT ON COLUMN fingerprint_reputation.scrolled_sessions IS
    'Sessions reporting scroll_depth. Zero across a window is a precondition for the forged-engagement verdict.';
COMMENT ON COLUMN fingerprint_reputation.duration_sessions IS
    'Sessions reporting any duration. Denominator of the duration-variety ratio.';
COMMENT ON COLUMN fingerprint_reputation.distinct_durations IS
    'Distinct duration values emitted. A low ratio against duration_sessions means the values come from a generator, not a person.';
COMMENT ON COLUMN fingerprint_reputation.mismatch_sessions IS
    'Sessions where duration <> visible_duration at least once. Evidence of genuine measurement; the observed forger mirrors them exactly.';
