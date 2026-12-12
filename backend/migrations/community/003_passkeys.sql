-- Passkeys (WebAuthn) for the Community Edition's accounts (an internal note,
-- §13). A passkey signs a person in by itself: its authenticator proves who they are (user verification is
-- required), so it stands in for the password and the two-step code together.

-- credential is the WebAuthn library's record of the passkey (its public key, flags, signature counter, transports
-- and attestation), kept whole so a later version of the library can read every field it wrote. credential_id is
-- the authenticator's handle for it, unique across the server.
CREATE TABLE IF NOT EXISTS user_passkeys (
    id            UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    user_id       UUID NOT NULL REFERENCES users (id) ON DELETE CASCADE,
    credential_id BYTEA NOT NULL UNIQUE,
    credential    JSONB NOT NULL,
    name          TEXT NOT NULL,
    created_at    TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    last_used_at  TIMESTAMPTZ
);

CREATE INDEX IF NOT EXISTS user_passkeys_user_idx ON user_passkeys (user_id);
