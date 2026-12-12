-- * Add effective_status to uptime_checks so daily stats and UI reflect retry-confirmed status
-- * status = raw HTTP result; effective_status = what was shown on the monitor (after retry logic)
ALTER TABLE uptime_checks ADD COLUMN IF NOT EXISTS effective_status TEXT;

-- * Backfill: existing rows had no retry logic, so effective_status = status
UPDATE uptime_checks SET effective_status = status WHERE effective_status IS NULL;

-- * Enforce non-null going forward; application always sets effective_status on insert
ALTER TABLE uptime_checks ALTER COLUMN effective_status SET NOT NULL;
