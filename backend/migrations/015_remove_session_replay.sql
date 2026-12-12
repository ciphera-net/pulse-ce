-- Remove session replay tables and columns
DROP TABLE IF EXISTS replay_chunks;
DROP TABLE IF EXISTS session_replays;

ALTER TABLE sites
DROP COLUMN IF EXISTS replay_mode,
DROP COLUMN IF EXISTS replay_sampling_rate,
DROP COLUMN IF EXISTS replay_retention_days,
DROP COLUMN IF EXISTS replay_mask_all_text,
DROP COLUMN IF EXISTS replay_mask_all_inputs;
