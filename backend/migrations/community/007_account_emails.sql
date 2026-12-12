-- What the Community Edition's account emails need (an internal note, §13
-- "Phase 3 build", §16 and D16). Only a community-built cmd/migrate runs this folder.

-- The browsers that have signed in to each account, as Ciphera ID keeps them (its device identity of 16-10-2026): a
-- browser carries a random id in an HttpOnly cookie, and only HMAC(key, user_id:id) is stored here. The new sign-in
-- email goes out when a browser signs in to an account for the first time.
CREATE TABLE IF NOT EXISTS user_devices (
    user_id       UUID NOT NULL REFERENCES users (id) ON DELETE CASCADE,
    key_hash      BYTEA NOT NULL,
    display_hint  TEXT NOT NULL DEFAULT '' CHECK (length(display_hint) <= 200),
    first_seen_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    last_seen_at  TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    PRIMARY KEY (user_id, key_hash)
);

-- A password reset link: single use, 30 minutes, the token stored as its SHA-256 hash. A new request replaces the
-- account's earlier one.
CREATE TABLE IF NOT EXISTS password_resets (
    user_id    UUID PRIMARY KEY REFERENCES users (id) ON DELETE CASCADE,
    token_hash BYTEA NOT NULL UNIQUE,
    expires_at TIMESTAMPTZ NOT NULL,
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

-- A pending email change (D16, Ciphera ID's two stages): the new address waits here until the link sent to it is
-- used. One live request per account; single use, 30 minutes, the token stored as its SHA-256 hash.
CREATE TABLE IF NOT EXISTS email_changes (
    user_id    UUID PRIMARY KEY REFERENCES users (id) ON DELETE CASCADE,
    new_email  TEXT NOT NULL CHECK (new_email = btrim(new_email) AND new_email LIKE '%_@_%' AND length(new_email) <= 320),
    token_hash BYTEA NOT NULL UNIQUE,
    expires_at TIMESTAMPTZ NOT NULL,
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
);
