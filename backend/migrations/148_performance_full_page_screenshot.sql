-- 148_performance_full_page_screenshot.sql
--
-- Adds the FULL-PAGE screenshot to performance_checks, alongside the existing
-- viewport screenshot and filmstrip.
--
-- WHY. The dashboard's scroll-depth card (overhaul Phase 3 follow-up,
-- pick "D6h2" 19-08-2026) renders the customer's real page as four stacked
-- depth sheets. Lighthouse 13 already produces the artifact — the LHR's
-- top-level `fullPageScreenshot` (webp data URI + dimensions) — so the runner
-- is untouched; the backend simply stops discarding it at parse time.
--
-- SIZE. A full-page capture is ~150-400 KB of base64 webp. It joins the
-- existing blob diet: ClearOlderPerformanceImagery NULLs it on every check
-- except the newest ok one per (site, strategy), same as screenshot/filmstrip.
--
-- ROLLBACK. Columns are additive and nullable; dropping them loses only
-- derived imagery that the next check recreates.

ALTER TABLE performance_checks
	ADD COLUMN IF NOT EXISTS full_page_screenshot TEXT,
	ADD COLUMN IF NOT EXISTS full_page_width INTEGER,
	ADD COLUMN IF NOT EXISTS full_page_height INTEGER;
