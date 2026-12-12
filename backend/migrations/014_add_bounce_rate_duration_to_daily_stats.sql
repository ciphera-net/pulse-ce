-- * Add bounce_rate and avg_duration to daily_stats
ALTER TABLE daily_stats
ADD COLUMN IF NOT EXISTS bounce_rate DOUBLE PRECISION DEFAULT 0,
ADD COLUMN IF NOT EXISTS avg_duration DOUBLE PRECISION DEFAULT 0;
