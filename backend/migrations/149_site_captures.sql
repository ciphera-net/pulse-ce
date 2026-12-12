-- 149_site_captures.sql
--
-- A first-class home for the site's full-page capture, decoupled from the
-- Performance instrument (decision 19-08-2026: scroll depth has
-- nothing to do with the performance page, and it takes a new picture
-- every day).
--
-- WHY. The scroll-depth card (D6h2) draws the customer's real page. Storing
-- that artifact only on performance_checks made core analytics imagery
-- depend on an optional instrument's toggle: a site with Performance
-- disabled could never show its page. site_captures is owned by the
-- analytics side; a daily capture sweep fills it for EVERY active site, and
-- a successful performance check merely refreshes it opportunistically
-- (same artifact — why discard it).
--
-- SHAPE. One CURRENT row per (site, strategy), replaced in place — the blob
-- diet is the primary key. The row separates two concerns:
--   * ARTIFACT state: status / screenshot / width / height / error /
--     captured_at — the newest usable image (or, if there has never been
--     one, the honest error). A failed attempt NEVER clobbers a good image:
--     the card keeps showing the last capture rather than dropping to rails
--     because one render failed.
--   * ATTEMPT state: last_attempt_at / last_error — what happened most
--     recently, which is what scheduling reads.
--
-- SCHEDULING. Deliberately NO schedule column. Due-ness is computed
-- level-triggered from attempt state (fresh successful attempt → not due;
-- recent failed attempt → backoff; nothing recent → due), so the sweep
-- self-heals and there is no counter to drift.
--
-- SIZE. ~150-400 KB webp data URI per row, at most 2 rows per site
-- (desktop + mobile), replaced in place. Bounded by construction.
--
-- ROLLBACK. rollback/149_site_captures.sql drops the table; the loss is
-- derived imagery that the next sweep recreates.

CREATE TABLE IF NOT EXISTS site_captures (
	site_id UUID NOT NULL REFERENCES sites(id) ON DELETE CASCADE,
	strategy TEXT NOT NULL CHECK (strategy IN ('desktop', 'mobile')),
	status TEXT NOT NULL CHECK (status IN ('ok', 'error')),
	screenshot TEXT,
	width INTEGER,
	height INTEGER,
	error TEXT,
	source TEXT NOT NULL CHECK (source IN ('sweep', 'performance_check')),
	captured_at TIMESTAMPTZ NOT NULL DEFAULT now(),
	last_attempt_at TIMESTAMPTZ NOT NULL DEFAULT now(),
	last_error TEXT,
	PRIMARY KEY (site_id, strategy),
	-- An ok row must carry an image; an error row must not claim one.
	CONSTRAINT site_captures_ok_has_image CHECK (
		(status = 'ok' AND screenshot IS NOT NULL AND width IS NOT NULL AND height IS NOT NULL)
		OR (status = 'error' AND screenshot IS NULL)
	)
);
