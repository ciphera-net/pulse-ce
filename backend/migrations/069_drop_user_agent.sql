-- Drop the raw user_agent column from events.
-- Device type, browser, and OS are already stored as separate parsed columns.
-- Storing the raw UA string serves no analytical purpose and contradicts
-- the privacy policy which states "the User-Agent string is not stored."

ALTER TABLE events DROP COLUMN IF EXISTS user_agent;
