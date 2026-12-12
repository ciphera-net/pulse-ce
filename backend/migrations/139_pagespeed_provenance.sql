-- PageSpeed instrument rebuild — provenance, failure rows, and multi-run
-- semantics (decisions D2 and D4, 14-08-2026).
--
-- WHY each column exists, because none of them is guessable from the name:
--
--   lighthouse_version  The PSI response has always carried lighthouseVersion
--                       and the struct had no field for it, so five months of
--                       scores silently span Lighthouse majors. NULL means
--                       "unknown", which is the honest value for every row
--                       written before this migration — not a guess at 13.4.1.
--
--   source              'psi' for everything already stored, 'lighthouse' for
--                       rows produced by the self-hosted runner. The default is
--                       therefore CORRECT for existing rows, not a placeholder.
--
--   runs / runs_detail  A check is now the MEDIAN of 3 runs (D4): single-run
--                       PSI numbers moved ±20 points on an unchanged page, so
--                       the trend chart was plotting noise. runs = how many of
--                       the 3 succeeded; runs_detail = per-run {perf, lcp_ms}
--                       so the spread is inspectable after the fact. NULL runs
--                       means "unknown", i.e. a pre-rebuild single-run row.
--
--   status / error      A failed check used to write NO row at all, so the page
--                       could not distinguish "we did not look" from "we looked
--                       and it broke" and silently re-displayed stale numbers.
--                       An error row records the failure with NULL scores.
--
-- DEFAULTS ARE DELIBERATELY KEPT, and are the reason this is safe to deploy.
-- Migrations run in the NEW pod's initContainer while the OLD pod is still
-- serving (RollingUpdate, maxUnavailable 0). The deployed InsertPageSpeedCheck
-- names an explicit column list containing neither source nor status, so a
-- NOT NULL column without a default would 500 every insert the old pod attempts
-- during the rollout window. Migration 140 drops both defaults — after which a
-- forgotten source or status fails loudly instead of silently claiming 'psi'/'ok'
-- — in the same release that drops pagespeed_config.url. Expand, then contract.

SET lock_timeout = '5s';

ALTER TABLE pagespeed_checks
    ADD COLUMN IF NOT EXISTS lighthouse_version TEXT,
    ADD COLUMN IF NOT EXISTS source TEXT NOT NULL DEFAULT 'psi',
    ADD COLUMN IF NOT EXISTS runs SMALLINT,
    ADD COLUMN IF NOT EXISTS runs_detail JSONB,
    ADD COLUMN IF NOT EXISTS status TEXT NOT NULL DEFAULT 'ok',
    ADD COLUMN IF NOT EXISTS error TEXT;

-- Vocabulary constraints. Every existing row satisfies both by construction
-- (the defaults above), so these are added VALID rather than NOT VALID — a
-- NOT VALID constraint is still enforced on UPDATE, which makes grandfathered
-- rows a landmine rather than an exemption.
ALTER TABLE pagespeed_checks
    ADD CONSTRAINT pagespeed_checks_status_check CHECK (status IN ('ok', 'error')),
    ADD CONSTRAINT pagespeed_checks_source_check CHECK (source IN ('psi', 'lighthouse'));

-- An error row carries a cause and an ok row does not. Stated as an equivalence
-- so neither direction can drift: a failure without a message is unrenderable,
-- and a success carrying an error string is a lie the page would have to guess
-- about.
ALTER TABLE pagespeed_checks
    ADD CONSTRAINT pagespeed_checks_error_message_check
    CHECK ((status = 'error') = (error IS NOT NULL));

-- An error row stores NOTHING measured. This is the F7 bug class (missing
-- values written as 0, indistinguishable from a real 0) made structurally
-- impossible for the case where NOTHING was measured at all.
--
-- ⚠️ ADD ANY NEW SCORE OR METRIC COLUMN TO THIS LIST. The list IS the contract;
-- a column omitted here is one a future insert can quietly populate on a row
-- that represents a check that never produced a number.
ALTER TABLE pagespeed_checks
    ADD CONSTRAINT pagespeed_checks_error_has_no_data_check
    CHECK (
        status <> 'error'
        OR (
            performance_score IS NULL
            AND accessibility_score IS NULL
            AND best_practices_score IS NULL
            AND seo_score IS NULL
            AND lcp_ms IS NULL
            AND cls IS NULL
            AND tbt_ms IS NULL
            AND fcp_ms IS NULL
            AND si_ms IS NULL
            AND tti_ms IS NULL
            AND audits IS NULL
            AND screenshot IS NULL
            AND filmstrip IS NULL
        )
    );

-- Shape guards. runs is a count, runs_detail is a per-run array; a scalar or an
-- object in that column would be read as an array by the API layer and produce
-- an empty spread rather than an error.
ALTER TABLE pagespeed_checks
    ADD CONSTRAINT pagespeed_checks_runs_check CHECK (runs IS NULL OR runs >= 0),
    ADD CONSTRAINT pagespeed_checks_runs_detail_check
    CHECK (runs_detail IS NULL OR jsonb_typeof(runs_detail) = 'array');
