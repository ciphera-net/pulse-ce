-- * Add time-of-day and day control to report schedules
ALTER TABLE report_schedules ADD COLUMN IF NOT EXISTS send_hour INT NOT NULL DEFAULT 9;
ALTER TABLE report_schedules ADD COLUMN IF NOT EXISTS send_day INT;
ALTER TABLE report_schedules ADD COLUMN IF NOT EXISTS next_send_at TIMESTAMPTZ;

-- * Validate send_hour is 0-23
ALTER TABLE report_schedules ADD CONSTRAINT check_send_hour CHECK (send_hour >= 0 AND send_hour <= 23);

-- * Validate send_day based on usage:
-- * weekly: 0-6 (Monday=0, Sunday=6)
-- * monthly: 1-28
-- * daily: NULL
ALTER TABLE report_schedules ADD CONSTRAINT check_send_day CHECK (send_day IS NULL OR (send_day >= 0 AND send_day <= 28));

-- * Index for efficient scheduler queries
CREATE INDEX IF NOT EXISTS idx_report_schedules_next_send ON report_schedules(next_send_at) WHERE enabled = true;

-- * Backfill next_send_at for existing schedules (set to NOW so they send on next check)
UPDATE report_schedules SET next_send_at = NOW() WHERE next_send_at IS NULL;
