-- Cerberus: a verdict is a first-class, expiring, reversible object with a materialised scope.
--
-- WHAT THIS REPLACES. Today a conviction is a row that moved between two tables, plus a number in
-- `confidence_score` that decides whether anyone may ever appeal it. There is no record of WHY, no
-- expiry, no way to release everything one bad sweep took, and no way to remove one session from a
-- cohort verdict without arguing with the whole verdict. `domain_reputation` and
-- `fingerprint_reputation` each implement a private, incompatible half of this idea: fingerprints
-- expire and demote on engagement, domains have no TTL at all and demote at 50 events — a bar that
-- is unreachable for a blocked domain, because enforcement removes the traffic that would move the
-- counter. One of them has been holding a legitimate link shim globally blocked since 2026-07-11.
--
-- THREE PROPERTIES ARE ENFORCED BY THE SCHEMA, NOT BY REVIEW.
--
-- 1. `enforcement_covers_evidence` — a verdict may not act over a shorter window than it reasoned
--    over. That is not a hypothetical: `fpReputationSweepHours = 48` against
--    `fpReputationWindowHours = 336` is why the ONE rule that correctly identified the live actor
--    removed 2.0% of it, and `timezone_rotation` shipped with a 6-hour enforcement window against a
--    target population that was already out of reach at merge. As a CHECK, that shape is
--    unrepresentable rather than discouraged.
--
-- 2. `expires_at NOT NULL` — an immortal verdict cannot be written down. Demotion is expiry; the
--    counter-based demote is deleted because it cannot work.
--
-- 3. The scope is MATERIALISED, one row per convicted session, and enforcement is a JOIN against
--    it. "Delete every session of this hash" is therefore not expressible. That pattern took
--    roughly 24 real, engaged Facebook in-app visitors off a customer's site in a single pass on
--    2026-04-18, and a coarse fingerprint is a population rather than a device: one real key in
--    this corpus carries 1,036 distinct viewports.
--
-- Nothing writes to these tables yet. The tables come first so that the verdict lifecycle, the
-- rebuttal channel and the ledger are all in place BEFORE the first rule that needs them, rather
-- than being retrofitted around a rule that already convicted somebody.

CREATE TABLE IF NOT EXISTS cerberus_verdicts (
    id             UUID PRIMARY KEY,

    -- * What the verdict is ABOUT. Deliberately not always a session: a cohort verdict is about a
    -- * cohort, and pretending otherwise is what forced cohort rules to invent per-session
    -- * rebuttals that can never evaluate true.
    subject_kind   TEXT NOT NULL,   -- device_cohort | fingerprint | referrer_domain | ua_class | session
    subject_key    TEXT NOT NULL,

    -- * NULL means global. Global is deliberately harder to reach than per-site: see the
    -- * application-level rule that it needs the ruling satisfied on >= 2 sites AND at least one
    -- * declared/constructive item in the grounds. `domain_reputation` had no such rule and its
    -- * lifetime output is two global blocks of two legitimate domains.
    scope_site_id  UUID REFERENCES sites(id) ON DELETE CASCADE,

    state          TEXT NOT NULL,   -- candidate | enforcing | expired | revoked
    strength       TEXT NOT NULL,   -- finding | strong | conclusive

    -- * The evidence, as the rule stated it. Carries the matched TOKEN and CLASS, never a raw
    -- * user-agent string: two copies of a string with two different retention lifetimes is how a
    -- * retention promise silently breaks.
    grounds        JSONB NOT NULL DEFAULT '{}'::jsonb,

    evidence_from  TIMESTAMPTZ NOT NULL,
    evidence_to    TIMESTAMPTZ NOT NULL,
    enforce_from   TIMESTAMPTZ NOT NULL,
    enforce_to     TIMESTAMPTZ,

    promoted_at    TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    expires_at     TIMESTAMPTZ NOT NULL,
    revoked_at     TIMESTAMPTZ,
    revoked_reason TEXT,

    -- * Without these, "the quarantine rate moved because traffic changed" and "because we
    -- * deployed" are indistinguishable. That ambiguity made one audit finding unresolvable for a
    -- * month.
    engine_version   TEXT NOT NULL DEFAULT 'unknown',
    rulepack_version TEXT NOT NULL DEFAULT 'unknown',

    CONSTRAINT enforcement_covers_evidence CHECK (enforce_from <= evidence_from),
    CONSTRAINT expiry_after_promotion      CHECK (expires_at  >  promoted_at),
    CONSTRAINT evidence_window_ordered     CHECK (evidence_from <= evidence_to)
);

CREATE INDEX IF NOT EXISTS idx_cerberus_verdicts_subject
    ON cerberus_verdicts (subject_kind, subject_key);
CREATE INDEX IF NOT EXISTS idx_cerberus_verdicts_live
    ON cerberus_verdicts (state, expires_at)
    WHERE revoked_at IS NULL;

-- ---------------------------------------------------------------------------
-- The scope: exactly which sessions a verdict speaks to, and which have been rebutted
-- ---------------------------------------------------------------------------
--
-- `rebutted_at` is CHANNEL A of the two reversal channels. A rebuttal that evaluates true on one
-- session removes THAT SESSION from the verdict's scope; it never revokes the verdict. Channel B,
-- re-derivation, is the only thing that revokes one.
--
-- 🔑 INVARIANT R1: enforcement may never re-add a row that an accepted rebuttal removed under the
-- same verdict_id. This is not a rule anyone has to remember, because the enforcement join
-- CANNOT EXPRESS IT — it carries `rebutted_at IS NULL`, and the writer uses ON CONFLICT DO NOTHING
-- so re-scoping cannot clear the mark. Guarded by TestScopeReductionIsDurable.
CREATE TABLE IF NOT EXISTS cerberus_verdict_scope (
    verdict_id  UUID NOT NULL REFERENCES cerberus_verdicts(id) ON DELETE CASCADE,
    site_id     UUID NOT NULL REFERENCES sites(id) ON DELETE CASCADE,
    session_id  TEXT NOT NULL,
    added_at    TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    rebutted_at TIMESTAMPTZ,
    -- * WHO rebutted, so a client-asserted acquittal can be told apart from a server-observed one.
    -- * `POST /api/v1/metrics` accepts any event id, so "the client said it engaged" must never be
    -- * indistinguishable in the record from "we measured it".
    rebutted_by TEXT,
    PRIMARY KEY (verdict_id, site_id, session_id)
);

CREATE INDEX IF NOT EXISTS idx_cerberus_scope_session
    ON cerberus_verdict_scope (site_id, session_id)
    WHERE rebutted_at IS NULL;

-- ---------------------------------------------------------------------------
-- confidence_score stops being a gate
-- ---------------------------------------------------------------------------
--
-- It remains as a nullable, DISPLAY-ONLY legacy column. The CHECK is NOT VALID on purpose: 14
-- existing rows hold 1.2, 1.267 and 1.667, which are the visible residue of `Confidence =
-- Score/15.0` with no clamp. Validating the constraint would require rewriting them, and rewriting
-- them would erase the evidence that the bug happened. They are kept, and new rows cannot join
-- them.
ALTER TABLE quarantined_events DROP CONSTRAINT IF EXISTS confidence_score_is_a_probability;
ALTER TABLE quarantined_events
    ADD CONSTRAINT confidence_score_is_a_probability
    CHECK (confidence_score IS NULL OR (confidence_score >= 0 AND confidence_score <= 1)) NOT VALID;
