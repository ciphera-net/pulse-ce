-- Add raw_referrer to store original document.referrer for Cerberus delayed evaluation.
-- The existing referrer column stores display labels (Direct, Shared Link, etc.).
-- Nullable: old events stay NULL, delayed evaluator falls back to referrer.

ALTER TABLE events ADD COLUMN IF NOT EXISTS raw_referrer TEXT;
ALTER TABLE quarantined_events ADD COLUMN IF NOT EXISTS raw_referrer TEXT;
