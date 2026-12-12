-- 205_respect_dnt_gpc.sql — per-site Do Not Track / Global Privacy Control honouring (PULSE-164).
--
-- Two booleans, POSITIVE polarity, both default TRUE: the tracker honours DNT and GPC unless the
-- site owner explicitly turns one off. Default-true is the opposite polarity from
-- 169_visitor_views_enabled's default-false — that column OPT'S a site INTO a wider read
-- surface, so it had to start closed; these two OPT a site OUT of honouring a signal a visitor's
-- browser already sends, so the safe default is "respect it", not "ignore it until asked". Adding
-- this column must not silently start ignoring a signal any existing site was already honouring
-- implicitly (the tracker's pre-v1.6.0 behaviour was to always respect both).
--
-- respect_dnt: honour navigator.doNotTrack === '1' — the tracker sends no beacon at all.
-- respect_gpc: honour navigator.globalPrivacyControl === true — same effect, the other signal.
-- The two are independent: a site can ignore one and keep respecting the other (e.g. GPC carries
-- legal weight in some jurisdictions DNT does not).
--
-- NOT NULL + DEFAULT true is safe to add in place: Postgres 11+ stores the default in the
-- catalogue rather than rewriting the table, so this does not take a long ACCESS EXCLUSIVE lock
-- on sites (6 rows in production) or touch its much larger sibling, events.
--
-- Flipping either value writes an org_audit_log row (site_privacy_signals_changed,
-- internal/api/sites.go) — the same treatment 169_visitor_views_enabled and
-- identity_window_days get for the same reason: a setting whose owner believes something about
-- what a visitor's browser told them is exactly the kind of change that needs a record.

ALTER TABLE sites
	ADD COLUMN IF NOT EXISTS respect_dnt BOOLEAN NOT NULL DEFAULT true,
	ADD COLUMN IF NOT EXISTS respect_gpc BOOLEAN NOT NULL DEFAULT true;
