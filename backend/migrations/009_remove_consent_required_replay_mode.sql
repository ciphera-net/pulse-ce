-- Migration 009: Remove consent_required replay mode
-- Converts any sites using consent_required to anonymous_skeleton.
-- Pulse is privacy-first and does not require cookie banners.

UPDATE sites
SET replay_mode = 'anonymous_skeleton'
WHERE replay_mode = 'consent_required';
