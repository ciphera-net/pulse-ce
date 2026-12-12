-- * Add exact scroll depth and visibility-aware duration to events
-- * scroll_depth: 0-100 integer, max scroll percentage reached during pageview
-- * visible_duration: seconds the tab was actually visible (Page Visibility API)
-- * Existing duration column (wall-clock time) is preserved unchanged

ALTER TABLE events ADD COLUMN scroll_depth SMALLINT;
ALTER TABLE events ADD COLUMN visible_duration DOUBLE PRECISION;
