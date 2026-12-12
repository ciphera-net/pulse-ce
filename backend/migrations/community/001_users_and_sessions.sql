-- The Community Edition's own accounts (an internal note, §13).
--
-- Only a community-built cmd/migrate runs migrations/community/; Cloud's people live in Ciphera ID and its database
-- never gains these tables. The ids are the same uuids every user_id column in the shared schema already holds
-- (organization_members.user_id and the rest carry no foreign key, as everywhere in this schema).

CREATE TABLE IF NOT EXISTS users (
    id                UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    -- Stored as typed; unique without regard to case (users_email_lower_key), and looked up the same way.
    email             TEXT NOT NULL CHECK (email = btrim(email) AND email LIKE '%_@_%' AND length(email) <= 320),
    display_name      TEXT NOT NULL DEFAULT '' CHECK (length(display_name) <= 100),
    -- An Argon2id hash in PHC form ($argon2id$v=19$m=...,t=...,p=...$salt$hash), so the cost can rise later and
    -- the older hashes still check. NULL: no password (an account made for a company login, Phase 9).
    password_hash     TEXT,
    -- The server's admin: the first person (setup), or one made by `pulse-admin make-admin`.
    is_instance_admin BOOLEAN NOT NULL DEFAULT FALSE,
    avatar_seed       TEXT NOT NULL DEFAULT '',
    email_verified_at TIMESTAMPTZ,
    disabled_at       TIMESTAMPTZ,
    last_sign_in_at   TIMESTAMPTZ,
    created_at        TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at        TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

CREATE UNIQUE INDEX IF NOT EXISTS users_email_lower_key ON users (lower(email));

-- A session is one sign-in on one device: its id is the access tokens' `sid`, and it holds the refresh token's hash.
-- Each refresh replaces the token (refresh_hash) and keeps the one before (previous_refresh_hash) for a short grace,
-- so two tabs refreshing in the same second do not end each other; a token older than that, presented again, means
-- a copy is in other hands and ends the whole session.
CREATE TABLE IF NOT EXISTS user_sessions (
    id                    UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    user_id               UUID NOT NULL REFERENCES users (id) ON DELETE CASCADE,
    refresh_hash          BYTEA NOT NULL,
    previous_refresh_hash BYTEA,
    rotated_at            TIMESTAMPTZ,
    created_at            TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    last_used_at          TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    expires_at            TIMESTAMPTZ NOT NULL,
    revoked_at            TIMESTAMPTZ,
    -- Why it ended: signed_out, password_changed, reuse_detected, ended_by_user, disabled.
    revoked_reason        TEXT,
    -- A short description of the browser and system for the sessions list ("Firefox on macOS"); never the address.
    device                TEXT NOT NULL DEFAULT '' CHECK (length(device) <= 200)
);

CREATE UNIQUE INDEX IF NOT EXISTS user_sessions_refresh_hash_key ON user_sessions (refresh_hash);
CREATE INDEX IF NOT EXISTS user_sessions_previous_refresh_hash_idx ON user_sessions (previous_refresh_hash)
    WHERE previous_refresh_hash IS NOT NULL;
CREATE INDEX IF NOT EXISTS user_sessions_user_idx ON user_sessions (user_id) WHERE revoked_at IS NULL;
