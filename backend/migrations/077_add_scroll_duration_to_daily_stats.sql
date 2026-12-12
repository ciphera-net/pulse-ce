-- Add scroll depth and visible duration to daily_stats for percentile computation
ALTER TABLE daily_stats
ADD COLUMN IF NOT EXISTS avg_scroll_depth DOUBLE PRECISION DEFAULT 0,
ADD COLUMN IF NOT EXISTS avg_visible_duration DOUBLE PRECISION DEFAULT 0;
