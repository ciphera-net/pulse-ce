-- Migration 008: Add session replay support
-- Adds replay settings to sites and creates tables for storing replay data

-- Add session replay settings to sites table
ALTER TABLE sites
ADD COLUMN IF NOT EXISTS replay_mode TEXT DEFAULT 'disabled',
ADD COLUMN IF NOT EXISTS replay_sampling_rate INTEGER DEFAULT 100,
ADD COLUMN IF NOT EXISTS replay_retention_days INTEGER DEFAULT 30,
ADD COLUMN IF NOT EXISTS replay_mask_all_text BOOLEAN DEFAULT false,
ADD COLUMN IF NOT EXISTS replay_mask_all_inputs BOOLEAN DEFAULT true;

-- Session replays table - stores replay metadata and compressed data
CREATE TABLE IF NOT EXISTS session_replays (
    id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    site_id UUID NOT NULL REFERENCES sites(id) ON DELETE CASCADE,
    session_id TEXT NOT NULL,
    started_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    ended_at TIMESTAMPTZ,
    duration_ms INTEGER DEFAULT 0,
    events_count INTEGER DEFAULT 0,
    -- Compressed rrweb events stored as binary (gzip compressed)
    replay_data BYTEA,
    -- Metadata for filtering/searching without decompressing
    device_type TEXT,
    browser TEXT,
    os TEXT,
    country TEXT,
    entry_page TEXT,
    -- Privacy tracking
    consent_given BOOLEAN DEFAULT false,
    is_skeleton_mode BOOLEAN DEFAULT false,
    -- Timestamps
    created_at TIMESTAMPTZ DEFAULT NOW(),
    expires_at TIMESTAMPTZ NOT NULL
);

-- Indexes for session_replays
CREATE INDEX IF NOT EXISTS idx_session_replays_site_id ON session_replays(site_id);
CREATE INDEX IF NOT EXISTS idx_session_replays_session_id ON session_replays(session_id);
CREATE INDEX IF NOT EXISTS idx_session_replays_started_at ON session_replays(started_at);
CREATE INDEX IF NOT EXISTS idx_session_replays_expires_at ON session_replays(expires_at);
CREATE INDEX IF NOT EXISTS idx_session_replays_site_started ON session_replays(site_id, started_at DESC);

-- Replay chunks table - stores individual event chunks for streaming large replays
CREATE TABLE IF NOT EXISTS replay_chunks (
    id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    replay_id UUID NOT NULL REFERENCES session_replays(id) ON DELETE CASCADE,
    chunk_index INTEGER NOT NULL,
    chunk_data BYTEA NOT NULL,
    events_in_chunk INTEGER DEFAULT 0,
    created_at TIMESTAMPTZ DEFAULT NOW()
);

-- Indexes for replay_chunks
CREATE INDEX IF NOT EXISTS idx_replay_chunks_replay_id ON replay_chunks(replay_id);
CREATE INDEX IF NOT EXISTS idx_replay_chunks_order ON replay_chunks(replay_id, chunk_index);
